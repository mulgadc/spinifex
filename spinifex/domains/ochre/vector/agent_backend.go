package vector

import (
	"context"
	"errors"
	"fmt"
	"uuid"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// KnowledgeBaseAgent runs the four knowledge base operations on a customer's RDS
// instance through its guest agent. *rdsinstance.Service implements it.
type KnowledgeBaseAgent interface {
	WriteKnowledgeBaseChunks(ctx context.Context, accountID, dbInstanceIdentifier string, req rdsinstance.KnowledgeBaseWriteRequest) (int, error)
	RemoveKnowledgeBaseSource(ctx context.Context, accountID, dbInstanceIdentifier string, req rdsinstance.KnowledgeBaseRemoveRequest) (int, bool, error)
	QueryKnowledgeBase(ctx context.Context, accountID, dbInstanceIdentifier string, req rdsinstance.KnowledgeBaseQueryRequest) ([]rdsinstance.KnowledgeBaseQueryResult, error)
}

var _ KnowledgeBaseAgent = (*rdsinstance.Service)(nil)

// agentBackend stores an index's vectors in the customer's own table. The index
// record names the table and the execution role; the customer prepares the
// table, so the backend never creates or drops one.
type agentBackend struct {
	agent     KnowledgeBaseAgent
	registry  *Registry
	region    string
	authorize Authorizer
}

var _ VectorBackend = (*agentBackend)(nil)

// NewAgentBackend returns the backend that runs on the customer's RDS instance.
// Every operation first checks the execution role's policy through authorize;
// a nil authorize denies them all.
func NewAgentBackend(agent KnowledgeBaseAgent, registry *Registry, region string, authorize Authorizer) VectorBackend {
	return &agentBackend{agent: agent, registry: registry, region: region, authorize: authorize}
}

// storeTarget is what one operation needs to reach the customer's table.
type storeTarget struct {
	instance string
	roleArn  string
	request  rdsinstance.KnowledgeBaseSchemaRequest
}

// authorizeData checks the role's policy for one data action on the instance.
func (b *agentBackend) authorizeData(ctx context.Context, accountID string, t storeTarget, action string) error {
	return AuthorizeStoreAccess(ctx, b.authorize, accountID, t.roleArn, b.region, t.instance, action)
}

// target resolves the schema request every operation starts from. An index with
// no store or no role is refused before anything is sent.
func (b *agentBackend) target(ctx context.Context, accountID, indexID string) (storeTarget, error) {
	if b.agent == nil || b.registry == nil {
		return storeTarget{}, errors.New("ochrevector: the customer store backend is not configured")
	}
	rec, err := b.registry.Get(ctx, accountID, indexID)
	if err != nil {
		return storeTarget{}, fmt.Errorf("ochrevector: read index %s: %w", indexID, err)
	}
	if rec == nil {
		return storeTarget{}, ErrIndexNotFound
	}
	if rec.Store == nil || rec.RoleArn == "" {
		return storeTarget{}, fmt.Errorf("ochrevector: index %s has no customer store", indexID)
	}
	store := rec.Store
	request := rdsinstance.KnowledgeBaseSchemaRequest{
		RoleName: rdsinstance.KnowledgeBaseRoleName(rec.RoleArn), Database: store.Database, Schema: store.Schema, Table: store.Table,
		PrimaryKeyField: store.PrimaryKeyField, VectorField: store.VectorField, TextField: store.TextField, MetadataField: store.MetadataField,
		Dimension: rec.Dimension,
	}
	if err := request.Validate(); err != nil {
		return storeTarget{}, awserrors.Errorf(awserrors.ErrorValidationException, "ochrevector: index %s: %v", indexID, err)
	}
	return storeTarget{instance: store.Instance, roleArn: rec.RoleArn, request: request}, nil
}

// Init and EnsureAccount have nothing to set up: the customer owns the database.
func (b *agentBackend) Init(context.Context) error { return nil }

func (b *agentBackend) EnsureAccount(context.Context, string) error { return nil }

// CreateIndex checks only that the index names a store; the table was checked
// when the knowledge base was created.
func (b *agentBackend) CreateIndex(ctx context.Context, accountID string, spec IndexSpec) error {
	_, err := b.target(ctx, accountID, spec.ID)
	return err
}

// IndexExists reports whether the index names a store and a role.
func (b *agentBackend) IndexExists(ctx context.Context, accountID, indexID string) (bool, error) {
	rec, err := b.registry.Get(ctx, accountID, indexID)
	if err != nil {
		return false, err
	}
	return rec != nil && rec.Store != nil && rec.RoleArn != "", nil
}

// DropIndex never touches the customer's table.
func (b *agentBackend) DropIndex(context.Context, string, string) error { return nil }

// ReplaceDocument writes the object's rows in batches that each fit one agent
// request. The first batch removes the object's earlier rows; a failed batch
// returns its error, so the caller retries the whole object.
func (b *agentBackend) ReplaceDocument(ctx context.Context, accountID, indexID, dataSourceID, sourceKey string, rows []VectorRow) error {
	t, err := b.target(ctx, accountID, indexID)
	if err != nil {
		return err
	}
	if err := b.authorizeData(ctx, accountID, t, ActionBatchExecuteStatement); err != nil {
		return err
	}
	write := rdsinstance.KnowledgeBaseWriteRequest{
		KnowledgeBaseSchemaRequest: t.request, DataSourceID: dataSourceID, ObjectKey: sourceKey, Replace: true,
		Rows: make([]rdsinstance.KnowledgeBaseRow, len(rows)),
	}
	for i, row := range rows {
		write.Rows[i] = rdsinstance.KnowledgeBaseRow{PK: uuid.NewV4().String(), Text: row.Chunk, Vector: row.Embedding, Metadata: row.Metadata}
	}
	batches, err := rdsinstance.SplitKnowledgeBaseWrite(write)
	if err != nil {
		return awserrors.Errorf(awserrors.ErrorValidationException, "ochrevector: %v", err)
	}
	for _, batch := range batches {
		if _, err := b.agent.WriteKnowledgeBaseChunks(ctx, accountID, t.instance, batch); err != nil {
			return mapAgentError(err)
		}
	}
	return nil
}

// RemoveDataSource removes up to batch rows of one data source and reports what
// the agent reported.
func (b *agentBackend) RemoveDataSource(ctx context.Context, accountID, indexID, dataSourceID string, batch int) (int, bool, error) {
	t, err := b.target(ctx, accountID, indexID)
	if err != nil {
		return 0, false, err
	}
	if err := b.authorizeData(ctx, accountID, t, ActionExecuteStatement); err != nil {
		return 0, false, err
	}
	removed, more, err := b.agent.RemoveKnowledgeBaseSource(ctx, accountID, t.instance, rdsinstance.KnowledgeBaseRemoveRequest{
		KnowledgeBaseSchemaRequest: t.request, DataSourceID: dataSourceID, BatchLimit: batch,
	})
	if err != nil {
		return 0, false, mapAgentError(err)
	}
	return removed, more, nil
}

// Query runs the similarity search as the execution role's database role.
func (b *agentBackend) Query(ctx context.Context, accountID, indexID string, queryVector []float32, k int, filter *Filter) ([]QueryResult, error) {
	t, err := b.target(ctx, accountID, indexID)
	if err != nil {
		return nil, err
	}
	if err := b.authorizeData(ctx, accountID, t, ActionExecuteStatement); err != nil {
		return nil, err
	}
	if k <= 0 {
		k = defaultQueryK
	}
	k = min(k, maxQueryK, rdsinstance.MaxKBQueryResults)

	mapped := toKnowledgeBaseFilter(filter)
	if err := mapped.Validate(); err != nil {
		return nil, awserrors.Errorf(awserrors.ErrorValidationException, "ochrevector: invalid metadata filter: %v", err)
	}
	found, err := b.agent.QueryKnowledgeBase(ctx, accountID, t.instance, rdsinstance.KnowledgeBaseQueryRequest{
		KnowledgeBaseSchemaRequest: t.request, Vector: queryVector, NumberOfResults: k, Filter: mapped,
	})
	if err != nil {
		return nil, mapAgentError(err)
	}
	results := make([]QueryResult, len(found))
	for i, hit := range found {
		results[i] = QueryResult{Chunk: hit.Chunk, Metadata: hit.Metadata, SourceKey: hit.SourceKey, Score: float32(hit.Score)}
	}
	return results, nil
}

func toKnowledgeBaseFilter(f *Filter) *rdsinstance.KnowledgeBaseFilter {
	if f == nil {
		return nil
	}
	mapped := &rdsinstance.KnowledgeBaseFilter{Op: string(f.Op), Key: f.Key, Value: f.Value}
	if list, ok := f.Value.([]string); ok {
		values := make([]any, len(list))
		for i, v := range list {
			values[i] = v
		}
		mapped.Value = values
	}
	for _, child := range f.Children {
		mapped.Children = append(mapped.Children, toKnowledgeBaseFilter(child))
	}
	return mapped
}

// What the customer can fix in their database or instance after the knowledge
// base exists.
var customerFixable = []error{
	rdsinstance.ErrKnowledgeBaseContractUnsupported, rdsinstance.ErrKBRoleMissing, rdsinstance.ErrKBRoleRefused,
	rdsinstance.ErrKBDatabaseMissing, rdsinstance.ErrKBTableMissing, rdsinstance.ErrKBColumnMissing,
	rdsinstance.ErrKBDimensionMismatch, rdsinstance.ErrKBTypeMismatch, rdsinstance.ErrKBReplyTooLarge,
}

// ErrStoreInstanceGone reports that the customer's RDS instance no longer exists.
var ErrStoreInstanceGone = errors.New("ochrevector: the RDS DB instance does not exist in your account")

// mapAgentError turns a refusal the customer can fix into a ValidationException
// with the agent's detail. Any other error, such as a timeout, passes unchanged.
func mapAgentError(err error) error {
	if awserrors.IsErrorCode(err, awserrors.ErrorDBInstanceNotFound) {
		return awserrors.Errorf(awserrors.ErrorValidationException, "%w", ErrStoreInstanceGone)
	}
	for _, reason := range customerFixable {
		if errors.Is(err, reason) {
			return awserrors.Errorf(awserrors.ErrorValidationException, "ochrevector: the knowledge base store cannot serve this request: %v", err)
		}
	}
	return err
}
