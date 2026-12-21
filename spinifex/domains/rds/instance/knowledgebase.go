package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// CommandKBCheckSchema asks the agent to check a customer's table against a
// knowledge base's field mapping. The agent runs it as the database role named
// after the knowledge base's execution role, and no SQL text crosses the channel.
const CommandKBCheckSchema = "kb-check-schema"

// CommandKBWriteChunks writes the chunks of one object of a data source, as the
// execution role's database role, in one transaction.
const CommandKBWriteChunks = "kb-write-chunks"

// CommandKBRemoveSource deletes one batch of a data source's rows.
const CommandKBRemoveSource = "kb-remove-source"

// CommandKBQuery runs a read-only similarity search.
const CommandKBQuery = "kb-query"

// The metadata keys the agent stamps on every row it writes. They are how a later
// removal finds the rows of one data source, and of one object within it. The
// object key is stored under the name ingest already gives the source key.
const (
	KBMetadataDataSourceID = "x-amz-bedrock-kb-data-source-id"
	KBMetadataSourceKey    = "sourceKey"
)

// Parameter names of the schema check.
const (
	CommandParamKBRole          = "KBRole"
	CommandParamKBDatabase      = "KBDatabase"
	CommandParamKBSchema        = "KBSchema"
	CommandParamKBTable         = "KBTable"
	CommandParamKBPrimaryKey    = "KBPrimaryKeyField"
	CommandParamKBVectorField   = "KBVectorField"
	CommandParamKBTextField     = "KBTextField"
	CommandParamKBMetadataField = "KBMetadataField"
	CommandParamKBDimension     = "KBDimension"
	CommandParamKBDataSourceID  = "KBDataSourceID"
	CommandParamKBObjectKey     = "KBObjectKey"
	CommandParamKBReplace       = "KBReplace"
	CommandParamKBRows          = "KBRows"
	CommandParamKBBatchLimit    = "KBBatchLimit"
	CommandParamKBQueryVector   = "KBQueryVector"
	CommandParamKBResults       = "KBResults"
	CommandParamKBFilter        = "KBFilter"
)

// The stable reasons an agent gives for refusing a knowledge base operation. The
// reply message is the code, optionally followed by ": " and a detail that names
// a field or type the customer can act on.
const (
	KBReasonRoleMissing       = "role-missing"
	KBReasonRoleRefused       = "role-refused"
	KBReasonDatabaseMissing   = "database-missing"
	KBReasonTableMissing      = "table-missing"
	KBReasonColumnMissing     = "column-missing"
	KBReasonDimensionMismatch = "dimension-mismatch"
	KBReasonTypeMismatch      = "type-mismatch"
	KBReasonReplyTooLarge     = "reply-too-large"
)

// What a caller can map without parsing a message.
var (
	ErrKBRoleMissing       = errors.New("rds: the knowledge base database role does not exist")
	ErrKBRoleRefused       = errors.New("rds: the knowledge base database role is not allowed")
	ErrKBDatabaseMissing   = errors.New("rds: the knowledge base database does not exist")
	ErrKBTableMissing      = errors.New("rds: the knowledge base table is missing or not visible to the role")
	ErrKBColumnMissing     = errors.New("rds: a mapped knowledge base column is missing")
	ErrKBDimensionMismatch = errors.New("rds: the vector column dimension does not match the embedding model")
	ErrKBTypeMismatch      = errors.New("rds: a mapped knowledge base column has the wrong type")
	ErrKBReplyTooLarge     = errors.New("rds: the knowledge base query result is too large for one reply")
)

var kbReasonErrors = map[string]error{
	KBReasonRoleMissing:       ErrKBRoleMissing,
	KBReasonRoleRefused:       ErrKBRoleRefused,
	KBReasonDatabaseMissing:   ErrKBDatabaseMissing,
	KBReasonTableMissing:      ErrKBTableMissing,
	KBReasonColumnMissing:     ErrKBColumnMissing,
	KBReasonDimensionMismatch: ErrKBDimensionMismatch,
	KBReasonTypeMismatch:      ErrKBTypeMismatch,
	KBReasonReplyTooLarge:     ErrKBReplyTooLarge,
}

// KnowledgeBaseReasonError is the error an agent handler returns to refuse with a
// stable code.
type KnowledgeBaseReasonError struct {
	Code   string
	Detail string
}

func (r *KnowledgeBaseReasonError) Error() string {
	if r.Detail == "" {
		return r.Code
	}
	return r.Code + ": " + r.Detail
}

// KnowledgeBaseRoleName is the database role a knowledge base runs as: the last
// path segment of its execution role ARN.
func KnowledgeBaseRoleName(roleArn string) string {
	return roleArn[strings.LastIndex(roleArn, "/")+1:]
}

// KnowledgeBaseSchemaRequest names one customer table and how a knowledge base
// maps onto it. Schema defaults to public.
type KnowledgeBaseSchemaRequest struct {
	RoleName        string
	Database        string
	Schema          string
	Table           string
	PrimaryKeyField string
	VectorField     string
	TextField       string
	MetadataField   string
	Dimension       int
}

// MaxKBIdentifierBytes is the engine's identifier limit. A longer name would be
// truncated by the engine and could match a different object.
const MaxKBIdentifierBytes = 63

// Validate rejects a request the agent could not run faithfully.
func (r KnowledgeBaseSchemaRequest) Validate() error {
	for name, value := range map[string]string{
		"role": r.RoleName, "database": r.Database, "table": r.Table, "primary key field": r.PrimaryKeyField,
		"vector field": r.VectorField, "text field": r.TextField, "metadata field": r.MetadataField,
	} {
		if err := validateKBName(name, value); err != nil {
			return err
		}
	}
	if r.Schema != "" {
		if err := validateKBName("schema", r.Schema); err != nil {
			return err
		}
	}
	fields := []string{r.PrimaryKeyField, r.VectorField, r.TextField, r.MetadataField}
	for i := range fields {
		for j := i + 1; j < len(fields); j++ {
			if fields[i] == fields[j] {
				return fmt.Errorf("rds: knowledge base field %q is mapped twice", fields[i])
			}
		}
	}
	if r.Dimension < 1 || r.Dimension > 16000 {
		return fmt.Errorf("rds: knowledge base dimension %d is outside 1..16000", r.Dimension)
	}
	return nil
}

func validateKBName(what, value string) error {
	switch {
	case value == "":
		return fmt.Errorf("rds: knowledge base %s is empty", what)
	case len(value) > MaxKBIdentifierBytes:
		return fmt.Errorf("rds: knowledge base %s is longer than %d bytes", what, MaxKBIdentifierBytes)
	case strings.ContainsRune(value, 0):
		return fmt.Errorf("rds: knowledge base %s contains a NUL byte", what)
	}
	return nil
}

// Parameters is the command form. Every field is a value the agent binds; none
// is SQL.
func (r KnowledgeBaseSchemaRequest) Parameters() []Parameter {
	schema := r.Schema
	if schema == "" {
		schema = "public"
	}
	return []Parameter{
		{Name: CommandParamKBRole, Value: r.RoleName},
		{Name: CommandParamKBDatabase, Value: r.Database},
		{Name: CommandParamKBSchema, Value: schema},
		{Name: CommandParamKBTable, Value: r.Table},
		{Name: CommandParamKBPrimaryKey, Value: r.PrimaryKeyField},
		{Name: CommandParamKBVectorField, Value: r.VectorField},
		{Name: CommandParamKBTextField, Value: r.TextField},
		{Name: CommandParamKBMetadataField, Value: r.MetadataField},
		{Name: CommandParamKBDimension, Value: strconv.Itoa(r.Dimension)},
	}
}

// KnowledgeBaseSchemaRequestFrom reads the command form back on the agent and
// validates it.
func KnowledgeBaseSchemaRequestFrom(params map[string]string) (KnowledgeBaseSchemaRequest, error) {
	dimension, err := strconv.Atoi(params[CommandParamKBDimension])
	if err != nil {
		return KnowledgeBaseSchemaRequest{}, fmt.Errorf("rds: knowledge base dimension %q is not a number", params[CommandParamKBDimension])
	}
	req := KnowledgeBaseSchemaRequest{
		RoleName:        params[CommandParamKBRole],
		Database:        params[CommandParamKBDatabase],
		Schema:          params[CommandParamKBSchema],
		Table:           params[CommandParamKBTable],
		PrimaryKeyField: params[CommandParamKBPrimaryKey],
		VectorField:     params[CommandParamKBVectorField],
		TextField:       params[CommandParamKBTextField],
		MetadataField:   params[CommandParamKBMetadataField],
		Dimension:       dimension,
	}
	if req.Schema == "" {
		req.Schema = "public"
	}
	return req, req.Validate()
}

// CheckKnowledgeBaseSchema has the instance's agent check the customer's table as
// the database role named after the execution role. A refusal comes back as one
// of the ErrKB sentinels, wrapped with the agent's detail.
func (s *Service) CheckKnowledgeBaseSchema(ctx context.Context, accountID, dbInstanceIdentifier string, req KnowledgeBaseSchemaRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	_, err := s.issueVectorCommand(ctx, accountID, dbInstanceIdentifier, CommandKBCheckSchema, req.Parameters())
	return mapKnowledgeBaseReason(err)
}

func mapKnowledgeBaseReason(err error) error {
	var failed *CommandFailedError
	if !errors.As(err, &failed) {
		return err
	}
	code, detail, _ := strings.Cut(failed.Message, ": ")
	sentinel, ok := kbReasonErrors[code]
	if !ok {
		return err
	}
	if detail == "" {
		return sentinel
	}
	return fmt.Errorf("%w: %s", sentinel, detail)
}

// KnowledgeBaseRow is one chunk to store. The agent maps the fields onto the
// customer's columns; Metadata is a JSON object the agent adds its own keys to.
type KnowledgeBaseRow struct {
	PK       string         `json:"pk"`
	Text     string         `json:"text"`
	Vector   []float32      `json:"vector"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// KnowledgeBaseWriteRequest writes Rows for one object of one data source. With
// Replace set, the rows already stored for that data source and object go first,
// in the same transaction.
type KnowledgeBaseWriteRequest struct {
	KnowledgeBaseSchemaRequest

	DataSourceID string
	ObjectKey    string
	Replace      bool
	Rows         []KnowledgeBaseRow
}

// MaxKBWriteRows bounds one request's rows, so a request of tiny rows cannot
// make the agent hold an unbounded list.
const MaxKBWriteRows = 5000

func (r KnowledgeBaseWriteRequest) Validate() error {
	if err := r.KnowledgeBaseSchemaRequest.Validate(); err != nil {
		return err
	}
	if r.DataSourceID == "" || r.ObjectKey == "" {
		return errors.New("rds: a knowledge base write needs a data source and an object key")
	}
	if len(r.Rows) == 0 && !r.Replace {
		return errors.New("rds: a knowledge base write has no rows and does not replace")
	}
	if len(r.Rows) > MaxKBWriteRows {
		return fmt.Errorf("rds: a knowledge base write holds %d rows, limit %d", len(r.Rows), MaxKBWriteRows)
	}
	for _, row := range r.Rows {
		if row.PK == "" {
			return errors.New("rds: a knowledge base row has no key")
		}
		if len(row.Vector) != r.Dimension {
			return fmt.Errorf("rds: knowledge base row %q has %d dimensions, want %d", row.PK, len(row.Vector), r.Dimension)
		}
		for _, v := range row.Vector {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				return fmt.Errorf("rds: knowledge base row %q has a non-finite vector value", row.PK)
			}
		}
	}
	return nil
}

func (r KnowledgeBaseWriteRequest) Parameters() ([]Parameter, error) {
	rows := r.Rows
	if rows == nil {
		rows = []KnowledgeBaseRow{}
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return nil, fmt.Errorf("rds: encode knowledge base rows: %w", err)
	}
	return append(r.KnowledgeBaseSchemaRequest.Parameters(),
		Parameter{Name: CommandParamKBDataSourceID, Value: r.DataSourceID},
		Parameter{Name: CommandParamKBObjectKey, Value: r.ObjectKey},
		Parameter{Name: CommandParamKBReplace, Value: strconv.FormatBool(r.Replace)},
		Parameter{Name: CommandParamKBRows, Value: string(encoded)},
	), nil
}

// KnowledgeBaseWriteRequestFrom reads the command form back on the agent and
// validates it.
func KnowledgeBaseWriteRequestFrom(params map[string]string) (KnowledgeBaseWriteRequest, error) {
	schema, err := KnowledgeBaseSchemaRequestFrom(params)
	if err != nil {
		return KnowledgeBaseWriteRequest{}, err
	}
	replace, err := strconv.ParseBool(params[CommandParamKBReplace])
	if err != nil {
		return KnowledgeBaseWriteRequest{}, fmt.Errorf("rds: knowledge base replace %q is not a boolean", params[CommandParamKBReplace])
	}
	req := KnowledgeBaseWriteRequest{
		KnowledgeBaseSchemaRequest: schema,
		DataSourceID:               params[CommandParamKBDataSourceID],
		ObjectKey:                  params[CommandParamKBObjectKey],
		Replace:                    replace,
	}
	if err := json.Unmarshal([]byte(params[CommandParamKBRows]), &req.Rows); err != nil {
		return KnowledgeBaseWriteRequest{}, fmt.Errorf("rds: decode knowledge base rows: %w", err)
	}
	return req, req.Validate()
}

// WriteKnowledgeBaseChunks has the agent store one request's rows and returns how
// many it stored. The request must fit one command; SplitKnowledgeBaseWrite
// cuts a longer one. Refusals map to the ErrKB sentinels as for the schema check.
func (s *Service) WriteKnowledgeBaseChunks(ctx context.Context, accountID, dbInstanceIdentifier string, req KnowledgeBaseWriteRequest) (int, error) {
	if err := req.Validate(); err != nil {
		return 0, err
	}
	params, err := req.Parameters()
	if err != nil {
		return 0, err
	}
	reply, err := s.issueVectorCommand(ctx, accountID, dbInstanceIdentifier, CommandKBWriteChunks, params)
	if err != nil {
		return 0, mapKnowledgeBaseReason(err)
	}
	written, convErr := strconv.Atoi(strings.TrimSpace(reply.Message))
	if convErr != nil {
		return 0, fmt.Errorf("rds: the agent reported an unreadable row count %q", reply.Message)
	}
	if written != len(req.Rows) {
		return written, fmt.Errorf("rds: the agent stored %d of %d rows", written, len(req.Rows))
	}
	return written, nil
}

// SplitKnowledgeBaseWrite cuts a write into requests whose encoded command stays
// under MaxVectorRequestBytes, in row order. Only the first keeps Replace: the
// later ones add to what it wrote, so the rows of the object are not removed
// twice. Each request is its own transaction, so a failure part-way leaves the
// object partly written until the caller retries the whole object.
func SplitKnowledgeBaseWrite(req KnowledgeBaseWriteRequest) ([]KnowledgeBaseWriteRequest, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	empty := req
	empty.Rows = nil
	params, err := empty.Parameters()
	if err != nil {
		return nil, err
	}
	base, err := encodedCommandSize(params)
	if err != nil {
		return nil, err
	}
	// Slack for the envelope fields that vary: the replace flag, the budget digits.
	room := MaxVectorRequestBytes - base - 64
	if len(req.Rows) == 0 {
		return []KnowledgeBaseWriteRequest{req}, nil
	}

	var out []KnowledgeBaseWriteRequest
	current := req
	current.Rows = nil
	used := 0
	flush := func() {
		if len(current.Rows) > 0 {
			out = append(out, current)
		}
		current = req
		current.Replace = false
		current.Rows = nil
		used = 0
	}
	for _, row := range req.Rows {
		size, err := encodedRowSize(row)
		if err != nil {
			return nil, err
		}
		if size > room {
			return nil, fmt.Errorf("%w: row %q needs %d bytes, room for %d", ErrVectorRequestTooLarge, row.PK, size, room)
		}
		if used+size > room || len(current.Rows) >= MaxKBWriteRows {
			flush()
		}
		current.Rows = append(current.Rows, row)
		used += size
	}
	flush()
	return out, nil
}

// The size the command takes on the bus with these parameters and no rows, with
// the envelope fields at their widest.
func encodedCommandSize(params []Parameter) (int, error) {
	now := time.Now().UTC()
	data, err := json.Marshal(Command{
		CommandID: "00000000-0000-0000-0000-000000000000", Type: CommandKBWriteChunks, Parameters: params,
		IssuedAt: &now, RemainingBudgetMs: vectorCommandTimeout.Milliseconds(), Lane: CommandLaneVector,
	})
	if err != nil {
		return 0, err
	}
	return len(data), nil
}

// A row's share of the command: its JSON sits inside a string parameter, so its
// quotes and backslashes are escaped again, plus the comma between rows.
func encodedRowSize(row KnowledgeBaseRow) (int, error) {
	inner, err := json.Marshal(row)
	if err != nil {
		return 0, fmt.Errorf("rds: encode knowledge base row %q: %w", row.PK, err)
	}
	outer, err := json.Marshal(string(inner))
	if err != nil {
		return 0, err
	}
	return len(outer) - 2 + 1, nil
}

// The rows one remove command may delete. A source of any size is removed by
// repeating the command until it reports nothing more, so no command scales with
// the source.
const (
	DefaultKBRemoveBatch = 1000
	MaxKBRemoveBatch     = 10000
)

// KnowledgeBaseRemoveRequest removes up to BatchLimit rows of one data source.
// Zero BatchLimit means DefaultKBRemoveBatch.
type KnowledgeBaseRemoveRequest struct {
	KnowledgeBaseSchemaRequest

	DataSourceID string
	BatchLimit   int
}

// EffectiveBatchLimit is the limit the agent applies.
func (r KnowledgeBaseRemoveRequest) EffectiveBatchLimit() int {
	if r.BatchLimit == 0 {
		return DefaultKBRemoveBatch
	}
	return r.BatchLimit
}

func (r KnowledgeBaseRemoveRequest) Validate() error {
	if err := r.KnowledgeBaseSchemaRequest.Validate(); err != nil {
		return err
	}
	if r.DataSourceID == "" {
		return errors.New("rds: a knowledge base removal needs a data source")
	}
	if r.BatchLimit < 0 || r.BatchLimit > MaxKBRemoveBatch {
		return fmt.Errorf("rds: knowledge base removal batch limit %d is outside 0..%d", r.BatchLimit, MaxKBRemoveBatch)
	}
	return nil
}

func (r KnowledgeBaseRemoveRequest) Parameters() []Parameter {
	return append(r.KnowledgeBaseSchemaRequest.Parameters(),
		Parameter{Name: CommandParamKBDataSourceID, Value: r.DataSourceID},
		Parameter{Name: CommandParamKBBatchLimit, Value: strconv.Itoa(r.EffectiveBatchLimit())},
	)
}

// KnowledgeBaseRemoveRequestFrom reads the command form back on the agent and
// validates it.
func KnowledgeBaseRemoveRequestFrom(params map[string]string) (KnowledgeBaseRemoveRequest, error) {
	schema, err := KnowledgeBaseSchemaRequestFrom(params)
	if err != nil {
		return KnowledgeBaseRemoveRequest{}, err
	}
	limit, err := strconv.Atoi(params[CommandParamKBBatchLimit])
	if err != nil {
		return KnowledgeBaseRemoveRequest{}, fmt.Errorf("rds: knowledge base batch limit %q is not a number", params[CommandParamKBBatchLimit])
	}
	req := KnowledgeBaseRemoveRequest{
		KnowledgeBaseSchemaRequest: schema,
		DataSourceID:               params[CommandParamKBDataSourceID],
		BatchLimit:                 limit,
	}
	return req, req.Validate()
}

// KnowledgeBaseRemoveResult is the agent's reply to one remove command. More says
// rows of the data source remain.
type KnowledgeBaseRemoveResult struct {
	Removed int  `json:"removed"`
	More    bool `json:"more"`
}

// RemoveKnowledgeBaseSource has the agent delete one batch of a data source's rows
// and returns how many it deleted and whether more remain. The caller repeats
// until more is false. Refusals map to the ErrKB sentinels as for the schema check.
func (s *Service) RemoveKnowledgeBaseSource(ctx context.Context, accountID, dbInstanceIdentifier string, req KnowledgeBaseRemoveRequest) (int, bool, error) {
	if err := req.Validate(); err != nil {
		return 0, false, err
	}
	reply, err := s.issueVectorCommand(ctx, accountID, dbInstanceIdentifier, CommandKBRemoveSource, req.Parameters())
	if err != nil {
		return 0, false, mapKnowledgeBaseReason(err)
	}
	var result KnowledgeBaseRemoveResult
	if err := json.Unmarshal([]byte(reply.Message), &result); err != nil || result.Removed < 0 {
		return 0, false, fmt.Errorf("rds: the agent reported an unreadable removal result %q", reply.Message)
	}
	return result.Removed, result.More, nil
}

// MaxKBQueryResults is the most rows one query returns, as for Bedrock.
const MaxKBQueryResults = 100

// KnowledgeBaseQueryRequest asks for the rows nearest to Vector by cosine
// distance.
type KnowledgeBaseQueryRequest struct {
	KnowledgeBaseSchemaRequest

	Vector          []float32
	NumberOfResults int
	Filter          *KnowledgeBaseFilter
}

func (r KnowledgeBaseQueryRequest) Validate() error {
	if err := r.KnowledgeBaseSchemaRequest.Validate(); err != nil {
		return err
	}
	if r.NumberOfResults < 1 || r.NumberOfResults > MaxKBQueryResults {
		return fmt.Errorf("rds: knowledge base query asks for %d results, allowed 1..%d", r.NumberOfResults, MaxKBQueryResults)
	}
	if err := r.Filter.Validate(); err != nil {
		return err
	}
	if len(r.Vector) != r.Dimension {
		return fmt.Errorf("rds: knowledge base query vector has %d dimensions, want %d", len(r.Vector), r.Dimension)
	}
	for _, v := range r.Vector {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return errors.New("rds: knowledge base query vector has a non-finite value")
		}
	}
	return nil
}

func (r KnowledgeBaseQueryRequest) Parameters() ([]Parameter, error) {
	encoded, err := json.Marshal(r.Vector)
	if err != nil {
		return nil, fmt.Errorf("rds: encode knowledge base query vector: %w", err)
	}
	params := append(r.KnowledgeBaseSchemaRequest.Parameters(),
		Parameter{Name: CommandParamKBQueryVector, Value: string(encoded)},
		Parameter{Name: CommandParamKBResults, Value: strconv.Itoa(r.NumberOfResults)},
	)
	if r.Filter != nil {
		filter, err := json.Marshal(r.Filter)
		if err != nil {
			return nil, fmt.Errorf("rds: encode knowledge base filter: %w", err)
		}
		params = append(params, Parameter{Name: CommandParamKBFilter, Value: string(filter)})
	}
	return params, nil
}

// KnowledgeBaseQueryRequestFrom reads the command form back on the agent and
// validates it.
func KnowledgeBaseQueryRequestFrom(params map[string]string) (KnowledgeBaseQueryRequest, error) {
	schema, err := KnowledgeBaseSchemaRequestFrom(params)
	if err != nil {
		return KnowledgeBaseQueryRequest{}, err
	}
	count, err := strconv.Atoi(params[CommandParamKBResults])
	if err != nil {
		return KnowledgeBaseQueryRequest{}, fmt.Errorf("rds: knowledge base result count %q is not a number", params[CommandParamKBResults])
	}
	req := KnowledgeBaseQueryRequest{KnowledgeBaseSchemaRequest: schema, NumberOfResults: count}
	if err := json.Unmarshal([]byte(params[CommandParamKBQueryVector]), &req.Vector); err != nil {
		return KnowledgeBaseQueryRequest{}, fmt.Errorf("rds: decode knowledge base query vector: %w", err)
	}
	if raw := params[CommandParamKBFilter]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &req.Filter); err != nil {
			return KnowledgeBaseQueryRequest{}, fmt.Errorf("rds: decode knowledge base filter: %w", err)
		}
	}
	return req, req.Validate()
}

// KnowledgeBaseQueryResult is one matching row. Score is 1 minus the cosine
// distance, and SourceKey comes from the row's metadata.
type KnowledgeBaseQueryResult struct {
	Chunk     string         `json:"chunk"`
	Metadata  map[string]any `json:"metadata"`
	SourceKey string         `json:"sourceKey"`
	Score     float64        `json:"score"`
}

// QueryKnowledgeBase has the agent run the similarity search as the execution
// role's database role and returns the rows, nearest first. A result that would
// not fit one reply fails with ErrKBReplyTooLarge and is never cut short.
func (s *Service) QueryKnowledgeBase(ctx context.Context, accountID, dbInstanceIdentifier string, req KnowledgeBaseQueryRequest) ([]KnowledgeBaseQueryResult, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	params, err := req.Parameters()
	if err != nil {
		return nil, err
	}
	reply, err := s.issueVectorCommand(ctx, accountID, dbInstanceIdentifier, CommandKBQuery, params)
	if err != nil {
		return nil, mapKnowledgeBaseReason(err)
	}
	var results []KnowledgeBaseQueryResult
	if err := json.Unmarshal([]byte(reply.Message), &results); err != nil {
		return nil, fmt.Errorf("rds: the agent reported an unreadable query result: %w", err)
	}
	if len(results) > req.NumberOfResults {
		return nil, fmt.Errorf("rds: the agent returned %d rows for a request of %d", len(results), req.NumberOfResults)
	}
	return results, nil
}
