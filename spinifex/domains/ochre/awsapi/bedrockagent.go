package awsapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/rest"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/bedrockagent"
	"github.com/mulgadc/spinifex/spinifex/domains/ochre"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/envelope"
	"github.com/nats-io/nats.go"
)

// bedrockAgentRoute maps one HTTP method + chi path pattern to an AWS action and handler.
type bedrockAgentRoute = rest.Route[bedrockAgentRouteHandler]

// bedrockAgentRouteHandler invokes a per-action bedrock-agent (control-plane)
// gateway function. params holds the path params, PathUnescape'd.
// kb/ds are d.KB / d.DataSources; vector is
// d.Vector, the NATSVectorService forwarding client to .9's
// daemon-side VectorService.
type bedrockAgentRouteHandler func(ctx context.Context, accountID, region string, params []string, body []byte, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, vector ochrevector.VectorService) (any, error)

// bedrockAgentRoutes is the dispatch table. Real AWS HTTP paths/methods
// (verified against the vendored aws-sdk-go bedrockagent request
// definitions), not invented ones — including the trailing slashes, which
// chi matches exactly.
var bedrockAgentRoutes = []bedrockAgentRoute{
	{Method: "PUT", Pattern: "/knowledgebases/", Action: "CreateKnowledgeBase",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, kb *ochrevector.KBStore, _ *ochrevector.DataSourceStore, vector ochrevector.VectorService) (any, error) {
			input := new(bedrockagent.CreateKnowledgeBaseInput)
			if len(b) > 0 {
				if err := json.Unmarshal(b, input); err != nil {
					return nil, errors.New(awserrors.ErrorValidationException)
				}
			}
			return CreateKnowledgeBase(ctx, acct, region, kb, vector, knowledgeBaseStoreFrom(ctx), storeAuthorizerFrom(ctx), input)
		}},
	{Method: "POST", Pattern: "/knowledgebases/", Action: "ListKnowledgeBases",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, kb *ochrevector.KBStore, _ *ochrevector.DataSourceStore, _ ochrevector.VectorService) (any, error) {
			input := new(bedrockagent.ListKnowledgeBasesInput)
			if err := decodeBedrockAgentBody(b, input); err != nil {
				return nil, err
			}
			return ListKnowledgeBases(ctx, acct, kb, input)
		}},
	{Method: "GET", Pattern: "/knowledgebases/{knowledgeBaseId}", Action: "GetKnowledgeBase",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, kb *ochrevector.KBStore, _ *ochrevector.DataSourceStore, _ ochrevector.VectorService) (any, error) {
			return GetKnowledgeBase(ctx, acct, region, kb, &bedrockagent.GetKnowledgeBaseInput{KnowledgeBaseId: aws.String(p[0])})
		}},
	{Method: "DELETE", Pattern: "/knowledgebases/{knowledgeBaseId}", Action: "DeleteKnowledgeBase",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, vector ochrevector.VectorService) (any, error) {
			return DeleteKnowledgeBase(ctx, acct, kb, ds, &bedrockagent.DeleteKnowledgeBaseInput{KnowledgeBaseId: aws.String(p[0])})
		}},
	{Method: "PUT", Pattern: "/knowledgebases/{knowledgeBaseId}/datasources/", Action: "CreateDataSource",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, _ ochrevector.VectorService) (any, error) {
			input := new(bedrockagent.CreateDataSourceInput)
			if len(b) > 0 {
				if err := json.Unmarshal(b, input); err != nil {
					return nil, errors.New(awserrors.ErrorValidationException)
				}
			}
			input.KnowledgeBaseId = aws.String(p[0])
			return CreateDataSource(ctx, acct, region, kb, ds, input)
		}},
	{Method: "POST", Pattern: "/knowledgebases/{knowledgeBaseId}/datasources/", Action: "ListDataSources",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, _ ochrevector.VectorService) (any, error) {
			input := new(bedrockagent.ListDataSourcesInput)
			if err := decodeBedrockAgentBody(b, input); err != nil {
				return nil, err
			}
			input.KnowledgeBaseId = aws.String(p[0])
			return ListDataSources(ctx, acct, kb, ds, input)
		}},
	{Method: "GET", Pattern: "/knowledgebases/{knowledgeBaseId}/datasources/{dataSourceId}", Action: "GetDataSource",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, _ *ochrevector.KBStore, ds *ochrevector.DataSourceStore, _ ochrevector.VectorService) (any, error) {
			return GetDataSource(ctx, acct, region, ds, &bedrockagent.GetDataSourceInput{KnowledgeBaseId: aws.String(p[0]), DataSourceId: aws.String(p[1])})
		}},
	{Method: "DELETE", Pattern: "/knowledgebases/{knowledgeBaseId}/datasources/{dataSourceId}", Action: "DeleteDataSource",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, _ *ochrevector.KBStore, ds *ochrevector.DataSourceStore, _ ochrevector.VectorService) (any, error) {
			return DeleteDataSource(ctx, acct, ds, &bedrockagent.DeleteDataSourceInput{KnowledgeBaseId: aws.String(p[0]), DataSourceId: aws.String(p[1])})
		}},
	{Method: "PUT", Pattern: "/knowledgebases/{knowledgeBaseId}/datasources/{dataSourceId}/ingestionjobs/", Action: "StartIngestionJob",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, vector ochrevector.VectorService) (any, error) {
			return StartIngestionJob(ctx, acct, kb, ds, vector, &bedrockagent.StartIngestionJobInput{KnowledgeBaseId: aws.String(p[0]), DataSourceId: aws.String(p[1])})
		}},
	{Method: "POST", Pattern: "/knowledgebases/{knowledgeBaseId}/datasources/{dataSourceId}/ingestionjobs/", Action: "ListIngestionJobs",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, vector ochrevector.VectorService) (any, error) {
			input := new(bedrockagent.ListIngestionJobsInput)
			if err := decodeBedrockAgentBody(b, input); err != nil {
				return nil, err
			}
			input.KnowledgeBaseId, input.DataSourceId = aws.String(p[0]), aws.String(p[1])
			return ListIngestionJobs(ctx, acct, kb, ds, vector, input)
		}},
	{Method: "GET", Pattern: "/knowledgebases/{knowledgeBaseId}/datasources/{dataSourceId}/ingestionjobs/{ingestionJobId}", Action: "GetIngestionJob",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, vector ochrevector.VectorService) (any, error) {
			return GetIngestionJob(ctx, acct, kb, ds, vector, &bedrockagent.GetIngestionJobInput{KnowledgeBaseId: aws.String(p[0]), DataSourceId: aws.String(p[1]), IngestionJobId: aws.String(p[2])})
		}},
	{Method: "PUT", Pattern: "/knowledgebases/{knowledgeBaseId}/datasources/{dataSourceId}/ingestionjobs/{ingestionJobId}/stop", Action: "StopIngestionJob",
		Handler: func(ctx context.Context, acct, region string, p []string, b []byte, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, vector ochrevector.VectorService) (any, error) {
			return StopIngestionJob(ctx, acct, kb, ds, vector, &StopIngestionJobInput{KnowledgeBaseId: aws.String(p[0]), DataSourceId: aws.String(p[1]), IngestionJobId: aws.String(p[2])})
		}},
}

// bedrockAgentRouter matches an escaped request path against bedrockAgentRoutes.
var bedrockAgentRouter = rest.NewRouter("bedrock-agent", bedrockAgentRoutes)

// BedrockAgent_Request dispatches bedrock-agent (control-plane) REST-JSON
// requests: resolves method+path to an action, reads the body, calls the
// handler, and serialises the output as JSON, mirroring Bedrock_Request.
func (d Deps) bedrockAgent(w http.ResponseWriter, inv dispatch.Invocation) error {
	r := inv.Request
	action, params, handler, ok := bedrockAgentRouter.Lookup(r.Method, r.URL.EscapedPath())
	if !ok {
		slog.DebugContext(r.Context(), "bedrock-agent: no route for request", "method", r.Method, "path", r.URL.Path)
		return errors.New(awserrors.ErrorInvalidAction)
	}
	// Every path parameter here is a knowledge base, data source or job ID.
	for _, id := range params {
		if !ochrevector.ValidResourceID(id) {
			return errors.New(awserrors.ErrorValidationException)
		}
	}

	// Hoisted above the policy check because the resolver builds ARNs from it.
	accountID := inv.AccountID
	if accountID == "" {
		slog.ErrorContext(r.Context(), "BedrockAgent_Request: no account ID in auth context")
		// InternalError, not ServerInternal: the policy gate used to reach this
		// case first and that is the code the caller has always seen.
		return errors.New(awserrors.ErrorInternalError)
	}

	// Every bedrock-agent action names its knowledge base in the path.
	resources, err := ResourceARNs("bedrock-agent", action, inv.Region, accountID, params, nil)
	if err != nil {
		return err
	}
	if err := inv.Authorize("bedrock-agent", action, resources, nil); err != nil {
		return err
	}

	if d.Vector == nil || d.KB == nil || d.DataSources == nil {
		return errors.New(awserrors.ErrorServerInternal)
	}

	body, err := dispatch.ReadBoundedBody(r)
	if err != nil {
		slog.ErrorContext(r.Context(), "BedrockAgent_Request: failed to read body", "err", err)
		return err
	}

	if action == "CreateKnowledgeBase" {
		if err := d.checkKnowledgeBaseRole(inv, body); err != nil {
			return err
		}
	}

	output, err := handler(withKnowledgeBaseStore(r.Context(), d.CustomerStore, d.StoreAuthorizer), accountID, inv.Region, params, body, d.KB, d.DataSources, d.Vector)
	if err != nil {
		return err
	}

	envelope.WriteJSONResult(w, output)
	return nil
}

// nonEmptyStringPtr returns nil for an empty string, so an optional field
// AWS omits when unset stays omitted here too, mirroring
// ochre.nonEmptyStringPtr (unexported there, so not reusable).
func nonEmptyStringPtr(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}

// embeddingModelIDFromARN extracts the bare foundation-model id from an
// embeddingModelArn ("arn:aws:bedrock:region::foundation-model/id" ->
// "id"), the identifier .9's CreateIndexRequest.EmbeddingModel and its
// embedder key on. An arn that is not shaped that way is used verbatim, so a
// caller-supplied plain model id still works.
func embeddingModelIDFromARN(arn string) string {
	const marker = "foundation-model/"
	if _, after, ok := strings.CutLast(arn, marker); ok {
		return after
	}
	return arn
}

// bucketNameFromS3ARN extracts the bucket name from an S3 bucket ARN
// ("arn:aws:s3:::bucket-name" -> "bucket-name"). A value that is not shaped
// like an ARN is used verbatim, so a bare bucket name still works.
func bucketNameFromS3ARN(arn string) string {
	const prefix = "arn:aws:s3:::"
	if after, ok := strings.CutPrefix(arn, prefix); ok {
		return after
	}
	return arn
}

// formatS3BucketARN is bucketNameFromS3ARN's inverse, used to render
// SourceSpec.Bucket back into the AWS bucketArn shape on read.
func formatS3BucketARN(bucket string) string {
	return "arn:aws:s3:::" + bucket
}

// kbStatusToAWS translates .9's internal index lifecycle state (registry.go)
// to AWS's KnowledgeBaseStatus wire values. CreateKnowledgeBase is
// synchronous end-to-end (Service.CreateIndex blocks until READY or rolls
// back on error, like CreateGuardrail's own no-async-transition contract),
// so only StateReady is ever actually persisted here in Pass 1.
func kbStatusToAWS(status string) string {
	switch status {
	case ochrevector.StateReady:
		return bedrockagent.KnowledgeBaseStatusActive
	case ochrevector.StateCreating:
		return bedrockagent.KnowledgeBaseStatusCreating
	case ochrevector.StateDeleting:
		return bedrockagent.KnowledgeBaseStatusDeleting
	default:
		return bedrockagent.KnowledgeBaseStatusFailed
	}
}

// dataSourceStatusToAWS is kbStatusToAWS's sibling for DataSourceStatus.
func dataSourceStatusToAWS(status string) string {
	switch status {
	case ochrevector.StateDeleting:
		return bedrockagent.DataSourceStatusDeleting
	default:
		return bedrockagent.DataSourceStatusAvailable
	}
}

// ingestionJobStatusStopped is StopIngestionJob's terminal wire status. The
// vendored aws-sdk-go v1.55.8 predates AWS's StopIngestionJob operation and
// declares no IngestionJobStatus constant for it; IngestionJob.Status is a
// plain *string, so emitting this value is safe even though the SDK itself
// does not name it.
const ingestionJobStatusStopped = "STOPPED"

// jobStateToAWS translates .9's JobRecord.State to AWS's IngestionJobStatus
// wire values.
func jobStateToAWS(state string) string {
	switch state {
	case ochrevector.JobStatePending:
		return bedrockagent.IngestionJobStatusStarting
	case ochrevector.JobStateRunning:
		return bedrockagent.IngestionJobStatusInProgress
	case ochrevector.JobStateReady:
		return bedrockagent.IngestionJobStatusComplete
	case ochrevector.JobStateStopped:
		return ingestionJobStatusStopped
	default:
		return bedrockagent.IngestionJobStatusFailed
	}
}

// errKBNotFound reports a knowledge-base-specific ResourceNotFoundException.
func errKBNotFound(id string) error {
	return awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "knowledge base %q not found", id)
}

// errDataSourceNotFound reports a data-source-specific ResourceNotFoundException.
func errDataSourceNotFound(id string) error {
	return awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "data source %q not found", id)
}

// errIngestionJobNotFound reports an ingestion-job-specific ResourceNotFoundException.
func errIngestionJobNotFound(id string) error {
	return awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "ingestion job %q not found", id)
}

// translateVectorErr maps .9's ochrevector domain errors onto AWS error
// codes; any other error (a transport failure, an unwrapped internal error)
// passes through unchanged so ErrorHandler's ResolveErrorDetail sanitizes it
// to ServerInternal rather than mis-reporting it as a client error.
func translateVectorErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ochrevector.ErrIndexNotFound), errors.Is(err, ochrevector.ErrJobNotFound):
		return errors.New(awserrors.ErrorResourceNotFoundException)
	case errors.Is(err, ochrevector.ErrIndexExists):
		return errors.New(awserrors.ErrorConflictException)
	case errors.Is(err, nats.ErrNoResponders), errors.Is(err, nats.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return errors.New(awserrors.ErrorServiceUnavailableException)
	default:
		return err
	}
}

// kbRecordToOutput builds the AWS KnowledgeBase shape from rec. The stored
// StorageConfigJSON blob is decoded back into the typed AWS struct so
// Get/List echo exactly what CreateKnowledgeBase accepted (D5: accepted and
// stubbed, never acted on).
func kbRecordToOutput(region, accountID string, rec ochrevector.KBRecord) (*bedrockagent.KnowledgeBase, error) {
	storageConfig := new(bedrockagent.StorageConfiguration)
	if len(rec.StorageConfigJSON) > 0 {
		if err := json.Unmarshal(rec.StorageConfigJSON, storageConfig); err != nil {
			return nil, fmt.Errorf("bedrock-agent: decode stored storage configuration for %s: %w", rec.ID, err)
		}
	}
	embeddingModelArn := rec.EmbeddingModelArn
	if embeddingModelArn == "" {
		embeddingModelArn = rec.EmbeddingModel
	}
	return &bedrockagent.KnowledgeBase{
		CreatedAt:        aws.Time(rec.CreatedAt),
		Description:      nonEmptyStringPtr(rec.Description),
		KnowledgeBaseArn: aws.String(ochre.FormatKnowledgeBaseARN(region, accountID, rec.ID)),
		KnowledgeBaseConfiguration: &bedrockagent.KnowledgeBaseConfiguration{
			Type: aws.String(bedrockagent.KnowledgeBaseTypeVector),
			VectorKnowledgeBaseConfiguration: &bedrockagent.VectorKnowledgeBaseConfiguration{
				EmbeddingModelArn: aws.String(embeddingModelArn),
				EmbeddingModelConfiguration: &bedrockagent.EmbeddingModelConfiguration{
					BedrockEmbeddingModelConfiguration: &bedrockagent.BedrockEmbeddingModelConfiguration{
						Dimensions: aws.Int64(int64(rec.Dimension)),
					},
				},
			},
		},
		KnowledgeBaseId:      aws.String(rec.ID),
		Name:                 aws.String(rec.Name),
		RoleArn:              aws.String(rec.RoleArn),
		Status:               aws.String(kbStatusToAWS(rec.Status)),
		StorageConfiguration: storageConfig,
		UpdatedAt:            aws.Time(rec.UpdatedAt),
	}, nil
}

// CreateKnowledgeBase maps CreateKnowledgeBaseInput onto
// VectorService.CreateIndex (D1: one KB binds exactly one index,
// embeddingModelArn -> EmbeddingModel+Dimension) and persists a KBRecord.
// roleArn is stored verbatim for round-trip echo but never honored (D5).
// storageConfiguration must name an RDS instance of the caller's account. A KBStore.Create collision (id
// reuse) rolls the just-created index back, so no orphan index survives a
// failed claim.
func CreateKnowledgeBase(ctx context.Context, accountID, region string, kb *ochrevector.KBStore, vector ochrevector.VectorService, store KnowledgeBaseStore, authorize ochrevector.Authorizer, input *bedrockagent.CreateKnowledgeBaseInput) (*bedrockagent.CreateKnowledgeBaseOutput, error) {
	if input == nil || aws.StringValue(input.Name) == "" || aws.StringValue(input.RoleArn) == "" ||
		input.StorageConfiguration == nil || input.KnowledgeBaseConfiguration == nil {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	kbConfig := input.KnowledgeBaseConfiguration
	if aws.StringValue(kbConfig.Type) != bedrockagent.KnowledgeBaseTypeVector || kbConfig.VectorKnowledgeBaseConfiguration == nil {
		return nil, awserrors.Errorf(awserrors.ErrorValidationException, "bedrock-agent: only VECTOR knowledge bases are supported")
	}
	vecConfig := kbConfig.VectorKnowledgeBaseConfiguration
	embeddingModelArn := aws.StringValue(vecConfig.EmbeddingModelArn)
	if embeddingModelArn == "" {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	embeddingModel := embeddingModelIDFromARN(embeddingModelArn)
	target, err := parseStorageConfiguration(region, accountID, input.StorageConfiguration)
	if err != nil {
		return nil, err
	}

	dimension := 0
	if vecConfig.EmbeddingModelConfiguration != nil && vecConfig.EmbeddingModelConfiguration.BedrockEmbeddingModelConfiguration != nil {
		dimension = int(aws.Int64Value(vecConfig.EmbeddingModelConfiguration.BedrockEmbeddingModelConfiguration.Dimensions))
	}
	if dimension <= 0 {
		return nil, awserrors.Errorf(awserrors.ErrorValidationException,
			"bedrock-agent: embeddingModelConfiguration.bedrockEmbeddingModelConfiguration.dimensions is required")
	}

	if err := checkCustomerStore(ctx, accountID, region, store, authorize, aws.StringValue(input.RoleArn), target, dimension); err != nil {
		return nil, err
	}

	id := uuid.NewV4().String()
	indexResp, err := vector.CreateIndex(ctx, &ochrevector.CreateIndexRequest{
		IndexID:        id,
		Name:           aws.StringValue(input.Name),
		Dimension:      dimension,
		EmbeddingModel: embeddingModel,
		RoleArn:        aws.StringValue(input.RoleArn),
		Store: &ochrevector.StoreTarget{
			Instance: target.instance, Database: target.database, Schema: target.schema, Table: target.table,
			PrimaryKeyField: target.primaryKey, VectorField: target.vector, TextField: target.text, MetadataField: target.metadata,
		},
	}, accountID)
	if err != nil {
		return nil, translateVectorErr(err)
	}

	storageJSON, err := json.Marshal(input.StorageConfiguration)
	if err != nil {
		return nil, fmt.Errorf("bedrock-agent: encode storage configuration: %w", err)
	}

	now := time.Now().UTC()
	rec := ochrevector.KBRecord{
		ID:                id,
		Name:              aws.StringValue(input.Name),
		Description:       aws.StringValue(input.Description),
		Status:            ochrevector.StateReady,
		EmbeddingModel:    embeddingModel,
		EmbeddingModelArn: embeddingModelArn,
		Dimension:         dimension,
		IndexID:           indexResp.Index.ID,
		RoleArn:           aws.StringValue(input.RoleArn),
		StorageConfigJSON: storageJSON,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := kb.Create(ctx, accountID, rec); err != nil {
		// The KB claim failed, but the index it would have bound to already
		// exists: kb.Create's error is still the operation result returned
		// below, so a rollback failure here must not be swallowed -- log it
		// at Error with the orphaned index id so it stays observable even
		// though the caller never sees it.
		if _, delErr := vector.DeleteIndex(ctx, &ochrevector.DeleteIndexRequest{IndexID: id}, accountID); delErr != nil {
			slog.ErrorContext(ctx, "bedrock-agent: rollback delete index after knowledge base claim failure left an orphaned index", "index", id, "err", delErr)
		}
		if errors.Is(err, ochrevector.ErrKBExists) {
			return nil, errors.New(awserrors.ErrorConflictException)
		}
		return nil, err
	}

	out, err := kbRecordToOutput(region, accountID, rec)
	if err != nil {
		return nil, err
	}
	return &bedrockagent.CreateKnowledgeBaseOutput{KnowledgeBase: out}, nil
}

// GetKnowledgeBase looks up id in kb, returning ResourceNotFoundException for
// a foreign account or an unknown id alike so a caller cannot distinguish
// "not yours" from "does not exist".
func GetKnowledgeBase(ctx context.Context, accountID, region string, kb *ochrevector.KBStore, input *bedrockagent.GetKnowledgeBaseInput) (*bedrockagent.GetKnowledgeBaseOutput, error) {
	if input == nil || aws.StringValue(input.KnowledgeBaseId) == "" {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	id := aws.StringValue(input.KnowledgeBaseId)
	rec, err := kb.Get(ctx, accountID, id)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, errKBNotFound(id)
	}
	out, err := kbRecordToOutput(region, accountID, *rec)
	if err != nil {
		return nil, err
	}
	return &bedrockagent.GetKnowledgeBaseOutput{KnowledgeBase: out}, nil
}

// ListKnowledgeBases returns one page of the caller account's own knowledge
// bases, sorted by creation time with id as a deterministic tie-breaker.
func ListKnowledgeBases(ctx context.Context, accountID string, kb *ochrevector.KBStore, input *bedrockagent.ListKnowledgeBasesInput) (*bedrockagent.ListKnowledgeBasesOutput, error) {
	if input == nil {
		input = new(bedrockagent.ListKnowledgeBasesInput)
	}
	req, err := parseBedrockAgentPage("ListKnowledgeBases", input.MaxResults, input.NextToken)
	if err != nil {
		return nil, err
	}
	recs, err := kb.List(ctx, accountID)
	if err != nil {
		return nil, err
	}
	recs, next := paging.Page(recs, func(r ochrevector.KBRecord) string {
		return createdKey(r.CreatedAt, r.ID)
	}, req)
	summaries := make([]*bedrockagent.KnowledgeBaseSummary, 0, len(recs))
	for _, rec := range recs {
		summaries = append(summaries, &bedrockagent.KnowledgeBaseSummary{
			Description:     nonEmptyStringPtr(rec.Description),
			KnowledgeBaseId: aws.String(rec.ID),
			Name:            aws.String(rec.Name),
			Status:          aws.String(kbStatusToAWS(rec.Status)),
			UpdatedAt:       aws.Time(rec.UpdatedAt),
		})
	}
	return &bedrockagent.ListKnowledgeBasesOutput{KnowledgeBaseSummaries: summaries, NextToken: nonEmptyStringPtr(next)}, nil
}

// DeleteKnowledgeBase drops id's bound index, cascades to every data source
// under it (D-arch: the gateway owns bedrock-agent resource metadata, so the
// cascade lives here rather than in a daemon-side operator), then removes the
// KB record itself. Not idempotent on a foreign/unknown id (reports
// ResourceNotFoundException), unlike ochre.DeleteGuardrail's
// idempotent-delete contract, because AWS's own DeleteKnowledgeBase does the
// same.
func DeleteKnowledgeBase(ctx context.Context, accountID string, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, input *bedrockagent.DeleteKnowledgeBaseInput) (*bedrockagent.DeleteKnowledgeBaseOutput, error) {
	if input == nil || aws.StringValue(input.KnowledgeBaseId) == "" {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	id := aws.StringValue(input.KnowledgeBaseId)
	rec, err := kb.Get(ctx, accountID, id)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, errKBNotFound(id)
	}

	// Only the intent is recorded here. The reaper removes each source's rows by
	// its own deletion policy, then the index and this record, so the request
	// does not wait for work that grows with the rows.
	sources, err := ds.ListByKnowledgeBase(ctx, accountID, id)
	if err != nil {
		return nil, err
	}
	for _, src := range sources {
		if err := ds.MarkDeleting(ctx, accountID, src.ID); err != nil {
			return nil, fmt.Errorf("bedrock-agent: delete cascaded data source %s: %w", src.ID, err)
		}
	}
	if err := kb.MarkDeleting(ctx, accountID, id); err != nil {
		return nil, err
	}
	return &bedrockagent.DeleteKnowledgeBaseOutput{
		KnowledgeBaseId: aws.String(id),
		Status:          aws.String(bedrockagent.KnowledgeBaseStatusDeleting),
	}, nil
}

// dataSourceRecordToOutput builds the AWS DataSource shape from rec. Only S3
// data sources are supported (CreateDataSource rejects any other type), so
// this always renders an S3Configuration.
func dataSourceRecordToOutput(rec ochrevector.DataSourceRecord) *bedrockagent.DataSource {
	var inclusionPrefixes []*string
	if rec.Source.Prefix != "" {
		inclusionPrefixes = []*string{aws.String(rec.Source.Prefix)}
	}
	return &bedrockagent.DataSource{
		CreatedAt: aws.Time(rec.CreatedAt),
		DataSourceConfiguration: &bedrockagent.DataSourceConfiguration{
			Type: aws.String(bedrockagent.DataSourceTypeS3),
			S3Configuration: &bedrockagent.S3DataSourceConfiguration{
				BucketArn:         aws.String(formatS3BucketARN(rec.Source.Bucket)),
				InclusionPrefixes: inclusionPrefixes,
			},
		},
		DataDeletionPolicy: aws.String(rec.EffectiveDataDeletionPolicy()),
		DataSourceId:       aws.String(rec.ID),
		Description:        nonEmptyStringPtr(rec.Description),
		KnowledgeBaseId:    aws.String(rec.KnowledgeBaseID),
		Name:               aws.String(rec.Name),
		Status:             aws.String(dataSourceStatusToAWS(rec.Status)),
		UpdatedAt:          aws.Time(rec.UpdatedAt),
	}
}

// CreateDataSource maps CreateDataSourceInput's S3 + chunking config onto a
// SourceSpec and persists a DataSourceRecord under kbID. Only S3 data
// sources are supported (WEB/CONFLUENCE/SALESFORCE/SHAREPOINT are not
// stubbed -- there is no engine behind them to accept-and-ignore against, so
// they are rejected rather than silently accepted and never ingested).
// ChunkSize/ChunkOverlap are left zero when fixedSizeChunkingConfiguration is
// omitted, so .9's own ingest path applies DefaultChunkSize/
// DefaultChunkOverlap (D3). Data-source-level Metadata is left empty: AWS's
// CreateDataSourceInput carries no arbitrary metadata map to source it from
// (real per-document metadata comes from S3 .metadata.json sidecar files at
// ingest time, out of scope for Pass 1).
func CreateDataSource(ctx context.Context, accountID, region string, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, input *bedrockagent.CreateDataSourceInput) (*bedrockagent.CreateDataSourceOutput, error) {
	if input == nil || aws.StringValue(input.KnowledgeBaseId) == "" || aws.StringValue(input.Name) == "" || input.DataSourceConfiguration == nil {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	kbID := aws.StringValue(input.KnowledgeBaseId)
	kbRec, err := kb.Get(ctx, accountID, kbID)
	if err != nil {
		return nil, err
	}
	if kbRec == nil {
		return nil, errKBNotFound(kbID)
	}
	if kbRec.Status == ochrevector.StateDeleting {
		return nil, errors.New(awserrors.ErrorConflictException)
	}
	policy := aws.StringValue(input.DataDeletionPolicy)
	switch policy {
	case "":
		policy = ochrevector.DataDeletionPolicyDelete
	case ochrevector.DataDeletionPolicyDelete, ochrevector.DataDeletionPolicyRetain:
	default:
		return nil, awserrors.Errorf(awserrors.ErrorValidationException, "bedrock-agent: dataDeletionPolicy must be DELETE or RETAIN")
	}

	dsConfig := input.DataSourceConfiguration
	if aws.StringValue(dsConfig.Type) != bedrockagent.DataSourceTypeS3 || dsConfig.S3Configuration == nil {
		return nil, awserrors.Errorf(awserrors.ErrorValidationException, "bedrock-agent: only S3 data sources are supported")
	}
	s3Config := dsConfig.S3Configuration
	bucketArn := aws.StringValue(s3Config.BucketArn)
	if bucketArn == "" {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	prefix := ""
	if len(s3Config.InclusionPrefixes) > 0 {
		prefix = aws.StringValue(s3Config.InclusionPrefixes[0])
	}

	var chunkSize, chunkOverlap int
	if input.VectorIngestionConfiguration != nil && input.VectorIngestionConfiguration.ChunkingConfiguration != nil {
		cc := input.VectorIngestionConfiguration.ChunkingConfiguration
		if aws.StringValue(cc.ChunkingStrategy) == bedrockagent.ChunkingStrategyFixedSize && cc.FixedSizeChunkingConfiguration != nil {
			maxTokens := aws.Int64Value(cc.FixedSizeChunkingConfiguration.MaxTokens)
			overlapPct := aws.Int64Value(cc.FixedSizeChunkingConfiguration.OverlapPercentage)
			chunkSize = int(maxTokens)
			// D3: ChunkOverlap = round(maxTokens * overlapPercentage/100).
			chunkOverlap = int(math.Round(float64(maxTokens) * float64(overlapPct) / 100))
		}
	}

	id := uuid.NewV4().String()
	now := time.Now().UTC()
	rec := ochrevector.DataSourceRecord{
		ID:                 id,
		KnowledgeBaseID:    kbID,
		Name:               aws.StringValue(input.Name),
		Description:        aws.StringValue(input.Description),
		Status:             ochrevector.StateReady,
		DataDeletionPolicy: policy,
		Source: ochrevector.SourceSpec{
			Bucket:         bucketNameFromS3ARN(bucketArn),
			Prefix:         prefix,
			ChunkSize:      chunkSize,
			ChunkOverlap:   chunkOverlap,
			EmbeddingModel: kbRec.EmbeddingModel,
			Dimension:      kbRec.Dimension,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := ds.Create(ctx, accountID, rec); err != nil {
		if errors.Is(err, ochrevector.ErrDataSourceExists) {
			return nil, errors.New(awserrors.ErrorConflictException)
		}
		return nil, err
	}
	return &bedrockagent.CreateDataSourceOutput{DataSource: dataSourceRecordToOutput(rec)}, nil
}

// GetDataSource looks up dataSourceId scoped to knowledgeBaseId: a data
// source that exists but belongs to a different knowledge base reports
// ResourceNotFoundException, the same as one that does not exist at all.
func GetDataSource(ctx context.Context, accountID, region string, ds *ochrevector.DataSourceStore, input *bedrockagent.GetDataSourceInput) (*bedrockagent.GetDataSourceOutput, error) {
	if input == nil || aws.StringValue(input.KnowledgeBaseId) == "" || aws.StringValue(input.DataSourceId) == "" {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	id := aws.StringValue(input.DataSourceId)
	rec, err := ds.Get(ctx, accountID, id)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.KnowledgeBaseID != aws.StringValue(input.KnowledgeBaseId) {
		return nil, errDataSourceNotFound(id)
	}
	return &bedrockagent.GetDataSourceOutput{DataSource: dataSourceRecordToOutput(*rec)}, nil
}

// ListDataSources returns one page of knowledgeBaseId's data sources, sorted
// by creation time with id as a deterministic tie-breaker.
func ListDataSources(ctx context.Context, accountID string, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, input *bedrockagent.ListDataSourcesInput) (*bedrockagent.ListDataSourcesOutput, error) {
	if input == nil || aws.StringValue(input.KnowledgeBaseId) == "" {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	req, err := parseBedrockAgentPage("ListDataSources", input.MaxResults, input.NextToken)
	if err != nil {
		return nil, err
	}
	kbID := aws.StringValue(input.KnowledgeBaseId)
	kbRec, err := kb.Get(ctx, accountID, kbID)
	if err != nil {
		return nil, err
	}
	if kbRec == nil {
		return nil, errKBNotFound(kbID)
	}

	recs, err := ds.ListByKnowledgeBase(ctx, accountID, kbID)
	if err != nil {
		return nil, err
	}
	recs, next := paging.Page(recs, func(r ochrevector.DataSourceRecord) string {
		return createdKey(r.CreatedAt, r.ID)
	}, req)
	summaries := make([]*bedrockagent.DataSourceSummary, 0, len(recs))
	for _, rec := range recs {
		summaries = append(summaries, &bedrockagent.DataSourceSummary{
			DataSourceId:    aws.String(rec.ID),
			Description:     nonEmptyStringPtr(rec.Description),
			KnowledgeBaseId: aws.String(rec.KnowledgeBaseID),
			Name:            aws.String(rec.Name),
			Status:          aws.String(dataSourceStatusToAWS(rec.Status)),
			UpdatedAt:       aws.Time(rec.UpdatedAt),
		})
	}
	return &bedrockagent.ListDataSourcesOutput{DataSourceSummaries: summaries, NextToken: nonEmptyStringPtr(next)}, nil
}

// DeleteDataSource removes dataSourceId scoped to knowledgeBaseId. Not
// idempotent on a foreign/unknown id (reports ResourceNotFoundException), the
// same contract as DeleteKnowledgeBase and real AWS's own DeleteDataSource.
func DeleteDataSource(ctx context.Context, accountID string, ds *ochrevector.DataSourceStore, input *bedrockagent.DeleteDataSourceInput) (*bedrockagent.DeleteDataSourceOutput, error) {
	if input == nil || aws.StringValue(input.KnowledgeBaseId) == "" || aws.StringValue(input.DataSourceId) == "" {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	id := aws.StringValue(input.DataSourceId)
	rec, err := ds.Get(ctx, accountID, id)
	if err != nil {
		return nil, err
	}
	if rec == nil || rec.KnowledgeBaseID != aws.StringValue(input.KnowledgeBaseId) {
		return nil, errDataSourceNotFound(id)
	}
	// Only the intent is recorded here; the reaper removes the rows by the data
	// source's deletion policy and then the record.
	if err := ds.MarkDeleting(ctx, accountID, id); err != nil {
		return nil, err
	}
	return &bedrockagent.DeleteDataSourceOutput{
		DataSourceId:    aws.String(id),
		KnowledgeBaseId: input.KnowledgeBaseId,
		Status:          aws.String(bedrockagent.DataSourceStatusDeleting),
	}, nil
}

// jobRecordToOutput builds the AWS IngestionJob shape from job, scoped to the
// addressed kbID/dsID (the caller's own resolved ids, not necessarily rebuilt
// from job.IndexID/job.DataSourceID, since AWS's IngestionJob always renders
// under the path it was requested through).
func jobRecordToOutput(kbID, dsID string, job ochrevector.JobRecord) *bedrockagent.IngestionJob {
	var failureReasons []*string
	for _, fd := range job.FailedDocuments {
		failureReasons = append(failureReasons, aws.String(fmt.Sprintf("%s: %s", fd.SourceKey, fd.Reason)))
	}
	if job.Error != "" {
		failureReasons = append(failureReasons, aws.String(job.Error))
	}
	return &bedrockagent.IngestionJob{
		DataSourceId:    aws.String(dsID),
		FailureReasons:  failureReasons,
		IngestionJobId:  aws.String(job.ID),
		KnowledgeBaseId: aws.String(kbID),
		StartedAt:       aws.Time(job.CreatedAt),
		Statistics: &bedrockagent.IngestionJobStatistics{
			NumberOfDocumentsFailed:          aws.Int64(int64(len(job.FailedDocuments))),
			NumberOfDocumentsScanned:         aws.Int64(int64(job.DocumentsTotal)),
			NumberOfNewDocumentsIndexed:      aws.Int64(int64(job.DocumentsDone)),
			NumberOfModifiedDocumentsIndexed: aws.Int64(0),
			NumberOfDocumentsDeleted:         aws.Int64(0),
		},
		Status:    aws.String(jobStateToAWS(job.State)),
		UpdatedAt: aws.Time(job.UpdatedAt),
	}
}

// StartIngestionJob builds an IngestRequest from dataSourceId's stored
// SourceSpec, targets knowledgeBaseId's bound index, and calls
// VectorService.Ingest. dsRec.ID is stamped onto the request as DataSourceID,
// so the resulting job carries an exact link back to the data source that
// started it.
func StartIngestionJob(ctx context.Context, accountID string, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, vector ochrevector.VectorService, input *bedrockagent.StartIngestionJobInput) (*bedrockagent.StartIngestionJobOutput, error) {
	if input == nil || aws.StringValue(input.KnowledgeBaseId) == "" || aws.StringValue(input.DataSourceId) == "" {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	kbID := aws.StringValue(input.KnowledgeBaseId)
	dsID := aws.StringValue(input.DataSourceId)

	kbRec, err := kb.Get(ctx, accountID, kbID)
	if err != nil {
		return nil, err
	}
	if kbRec == nil {
		return nil, errKBNotFound(kbID)
	}

	dsRec, err := ds.Get(ctx, accountID, dsID)
	if err != nil {
		return nil, err
	}
	if dsRec == nil || dsRec.KnowledgeBaseID != kbID {
		return nil, errDataSourceNotFound(dsID)
	}
	if dsRec.Status == ochrevector.StateDeleting || kbRec.Status == ochrevector.StateDeleting {
		return nil, errors.New(awserrors.ErrorConflictException)
	}

	resp, err := vector.Ingest(ctx, &ochrevector.IngestRequest{IndexID: kbRec.IndexID, Source: dsRec.Source, DataSourceID: dsRec.ID}, accountID)
	if err != nil {
		return nil, translateVectorErr(err)
	}

	return &bedrockagent.StartIngestionJobOutput{IngestionJob: jobRecordToOutput(kbID, dsID, resp.Job)}, nil
}

// GetIngestionJob resolves jobId via VectorService.DescribeJob, then verifies
// it belongs to both the addressed knowledge base (its IndexID matches the
// KB's bound index) and the addressed data source (its DataSourceID matches
// dataSourceId exactly) before returning it, so a foreign/mismatched
// knowledgeBaseId or dataSourceId in the path cannot be used to read another
// KB/data source's job by guessing its id. A job with an empty DataSourceID
// (started directly against ochre.vector.ingest, with no bedrock-agent data
// source involved) never matches any dataSourceId here.
func GetIngestionJob(ctx context.Context, accountID string, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, vector ochrevector.VectorService, input *bedrockagent.GetIngestionJobInput) (*bedrockagent.GetIngestionJobOutput, error) {
	if input == nil || aws.StringValue(input.KnowledgeBaseId) == "" || aws.StringValue(input.DataSourceId) == "" || aws.StringValue(input.IngestionJobId) == "" {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	kbID := aws.StringValue(input.KnowledgeBaseId)
	dsID := aws.StringValue(input.DataSourceId)
	jobID := aws.StringValue(input.IngestionJobId)

	kbRec, err := kb.Get(ctx, accountID, kbID)
	if err != nil {
		return nil, err
	}
	if kbRec == nil {
		return nil, errKBNotFound(kbID)
	}

	dsRec, err := ds.Get(ctx, accountID, dsID)
	if err != nil {
		return nil, err
	}
	if dsRec == nil || dsRec.KnowledgeBaseID != kbID {
		return nil, errDataSourceNotFound(dsID)
	}

	resp, err := vector.DescribeJob(ctx, &ochrevector.DescribeJobRequest{JobID: jobID}, accountID)
	if err != nil {
		return nil, translateVectorErr(err)
	}
	if resp.Job.IndexID != kbRec.IndexID || resp.Job.DataSourceID != dsID {
		return nil, errIngestionJobNotFound(jobID)
	}

	return &bedrockagent.GetIngestionJobOutput{IngestionJob: jobRecordToOutput(kbID, dsID, resp.Job)}, nil
}

// StopIngestionJobInput mirrors GetIngestionJobInput (KnowledgeBaseId, DataSourceId,
// IngestionJobId). It is defined locally because the vendored aws-sdk-go v1.55.8 predates AWS's
// StopIngestionJob operation and carries no types for it.
type StopIngestionJobInput struct {
	DataSourceId    *string `json:"dataSourceId"`
	IngestionJobId  *string `json:"ingestionJobId"`
	KnowledgeBaseId *string `json:"knowledgeBaseId"`
}

// StopIngestionJobOutput mirrors GetIngestionJobOutput, returning the stopped IngestionJob
// summary; like StopIngestionJobInput it has no aws-sdk-go v1 counterpart.
type StopIngestionJobOutput struct {
	IngestionJob *bedrockagent.IngestionJob `json:"ingestionJob"`
}

// StopIngestionJob resolves jobId the same ownership-scoped way
// GetIngestionJob does (both the addressed knowledge base and data source
// must match) before cancelling it via VectorService.StopJob, so a
// foreign/mismatched knowledgeBaseId or dataSourceId in the path cannot be
// used to stop another KB/data source's job by guessing its id.
func StopIngestionJob(ctx context.Context, accountID string, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, vector ochrevector.VectorService, input *StopIngestionJobInput) (*StopIngestionJobOutput, error) {
	if input == nil || aws.StringValue(input.KnowledgeBaseId) == "" || aws.StringValue(input.DataSourceId) == "" || aws.StringValue(input.IngestionJobId) == "" {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	kbID := aws.StringValue(input.KnowledgeBaseId)
	dsID := aws.StringValue(input.DataSourceId)
	jobID := aws.StringValue(input.IngestionJobId)

	kbRec, err := kb.Get(ctx, accountID, kbID)
	if err != nil {
		return nil, err
	}
	if kbRec == nil {
		return nil, errKBNotFound(kbID)
	}

	dsRec, err := ds.Get(ctx, accountID, dsID)
	if err != nil {
		return nil, err
	}
	if dsRec == nil || dsRec.KnowledgeBaseID != kbID {
		return nil, errDataSourceNotFound(dsID)
	}

	// DescribeJob first, purely for the same ownership check GetIngestionJob
	// enforces: StopJob alone has no knowledge base/data source to compare
	// against, so a foreign job id must be rejected before anything is
	// cancelled.
	describeResp, err := vector.DescribeJob(ctx, &ochrevector.DescribeJobRequest{JobID: jobID}, accountID)
	if err != nil {
		return nil, translateVectorErr(err)
	}
	if describeResp.Job.IndexID != kbRec.IndexID || describeResp.Job.DataSourceID != dsID {
		return nil, errIngestionJobNotFound(jobID)
	}

	resp, err := vector.StopJob(ctx, &ochrevector.StopJobRequest{JobID: jobID}, accountID)
	if err != nil {
		return nil, translateVectorErr(err)
	}

	return &StopIngestionJobOutput{IngestionJob: jobRecordToOutput(kbID, dsID, resp.Job)}, nil
}

// ListIngestionJobs returns one page of dataSourceId's jobs. The vector
// service lists only the jobs of the bound index and data source; the status
// filter and sortBy apply before the page is cut.
func ListIngestionJobs(ctx context.Context, accountID string, kb *ochrevector.KBStore, ds *ochrevector.DataSourceStore, vector ochrevector.VectorService, input *bedrockagent.ListIngestionJobsInput) (*bedrockagent.ListIngestionJobsOutput, error) {
	if input == nil || aws.StringValue(input.KnowledgeBaseId) == "" || aws.StringValue(input.DataSourceId) == "" {
		return nil, errors.New(awserrors.ErrorValidationException)
	}
	req, err := parseBedrockAgentPage("ListIngestionJobs", input.MaxResults, input.NextToken)
	if err != nil {
		return nil, err
	}
	statuses, filtered, err := ingestionJobStatusFilter(input.Filters)
	if err != nil {
		return nil, err
	}
	key, err := ingestionJobSortKey(input.SortBy)
	if err != nil {
		return nil, err
	}
	kbID := aws.StringValue(input.KnowledgeBaseId)
	dsID := aws.StringValue(input.DataSourceId)

	kbRec, err := kb.Get(ctx, accountID, kbID)
	if err != nil {
		return nil, err
	}
	if kbRec == nil {
		return nil, errKBNotFound(kbID)
	}

	dsRec, err := ds.Get(ctx, accountID, dsID)
	if err != nil {
		return nil, err
	}
	if dsRec == nil || dsRec.KnowledgeBaseID != kbID {
		return nil, errDataSourceNotFound(dsID)
	}

	resp, err := vector.ListJobs(ctx, &ochrevector.ListJobsRequest{IndexID: kbRec.IndexID, DataSourceID: dsID}, accountID)
	if err != nil {
		return nil, translateVectorErr(err)
	}

	// The scope check stays here too, so a daemon that ignores the scope fields leaks nothing.
	jobs := slices.DeleteFunc(resp.Jobs, func(job ochrevector.JobRecord) bool {
		return job.IndexID != kbRec.IndexID || job.DataSourceID != dsID ||
			(filtered && !slices.Contains(statuses, jobStateToAWS(job.State)))
	})
	jobs, next := paging.Page(jobs, key, req)

	summaries := make([]*bedrockagent.IngestionJobSummary, 0, len(jobs))
	for _, job := range jobs {
		out := jobRecordToOutput(kbID, dsID, job)
		summaries = append(summaries, &bedrockagent.IngestionJobSummary{
			DataSourceId:    out.DataSourceId,
			IngestionJobId:  out.IngestionJobId,
			KnowledgeBaseId: out.KnowledgeBaseId,
			StartedAt:       out.StartedAt,
			Statistics:      out.Statistics,
			Status:          out.Status,
			UpdatedAt:       out.UpdatedAt,
		})
	}
	return &bedrockagent.ListIngestionJobsOutput{IngestionJobSummaries: summaries, NextToken: nonEmptyStringPtr(next)}, nil
}

// customerStore is the validated RDS store of a knowledge base.
type customerStore struct {
	instance                           string
	database, schema, table            string
	primaryKey, vector, text, metadata string
}

// parseStorageConfiguration accepts only an RDS store that names a DB
// instance in the caller's account and region, with the table and field names a
// PostgreSQL identifier can hold. It reads the request alone and runs before
// any index or record is created.
func parseStorageConfiguration(region, accountID string, storage *bedrockagent.StorageConfiguration) (*customerStore, error) {
	if storageType := aws.StringValue(storage.Type); storageType != bedrockagent.KnowledgeBaseStorageTypeRds {
		return nil, awserrors.Errorf(awserrors.ErrorValidationException,
			"bedrock-agent: storageConfiguration.type %q is not supported; a knowledge base stores its vectors in an RDS PostgreSQL instance of your account (type RDS)", storageType)
	}
	rds := storage.RdsConfiguration
	if rds == nil {
		return nil, awserrors.Errorf(awserrors.ErrorValidationException, "bedrock-agent: storageConfiguration.rdsConfiguration is required for type RDS")
	}
	if aws.StringValue(rds.CredentialsSecretArn) != "" {
		return nil, awserrors.Errorf(awserrors.ErrorValidationException,
			"bedrock-agent: rdsConfiguration.credentialsSecretArn is not supported because Spinifex has no Secrets Manager yet; omit it")
	}

	resourceArn := aws.StringValue(rds.ResourceArn)
	arn, err := rdsinstance.ParseARN(resourceArn, region, accountID)
	switch {
	case strings.Contains(resourceArn, ":cluster:"):
		return nil, awserrors.Errorf(awserrors.ErrorValidationException,
			"bedrock-agent: rdsConfiguration.resourceArn names a cluster; Spinifex supports RDS PostgreSQL DB instances only, not Aurora clusters")
	case err != nil:
		return nil, awserrors.Errorf(awserrors.ErrorValidationException,
			"bedrock-agent: rdsConfiguration.resourceArn must be an RDS DB instance ARN of your account and region (arn:aws:rds:%s:%s:db:<identifier>): %v", region, accountID, err)
	case arn.Kind != rdsinstance.ResourceKindDBInstance:
		return nil, awserrors.Errorf(awserrors.ErrorValidationException,
			"bedrock-agent: rdsConfiguration.resourceArn must name a DB instance, not a %q resource; Aurora clusters are not supported", arn.Kind)
	}

	if err := validateStorageIdentifier("rdsConfiguration.databaseName", aws.StringValue(rds.DatabaseName)); err != nil {
		return nil, err
	}
	// AWS writes the table as schema.table.
	schema, table, qualified := strings.Cut(aws.StringValue(rds.TableName), ".")
	if !qualified {
		schema, table = "public", schema
	}
	if err := validateStorageIdentifier("rdsConfiguration.tableName schema", schema); err != nil {
		return nil, err
	}
	if err := validateStorageIdentifier("rdsConfiguration.tableName", table); err != nil {
		return nil, err
	}
	mapping := rds.FieldMapping
	if mapping == nil {
		return nil, awserrors.Errorf(awserrors.ErrorValidationException, "bedrock-agent: rdsConfiguration.fieldMapping is required")
	}
	fields := []struct{ name, value string }{
		{"fieldMapping.primaryKeyField", aws.StringValue(mapping.PrimaryKeyField)},
		{"fieldMapping.vectorField", aws.StringValue(mapping.VectorField)},
		{"fieldMapping.textField", aws.StringValue(mapping.TextField)},
		{"fieldMapping.metadataField", aws.StringValue(mapping.MetadataField)},
	}
	seen := map[string]string{}
	for _, field := range fields {
		if err := validateStorageIdentifier("rdsConfiguration."+field.name, field.value); err != nil {
			return nil, err
		}
		if other, dup := seen[field.value]; dup {
			return nil, awserrors.Errorf(awserrors.ErrorValidationException,
				"bedrock-agent: rdsConfiguration.%s and rdsConfiguration.%s name the same column %q", other, field.name, field.value)
		}
		seen[field.value] = field.name
	}
	return &customerStore{
		instance: arn.Identifier, database: aws.StringValue(rds.DatabaseName), schema: schema, table: table,
		primaryKey: aws.StringValue(mapping.PrimaryKeyField), vector: aws.StringValue(mapping.VectorField),
		text: aws.StringValue(mapping.TextField), metadata: aws.StringValue(mapping.MetadataField),
	}, nil
}

func validateStorageIdentifier(name, value string) error {
	switch {
	case value == "":
		return awserrors.Errorf(awserrors.ErrorValidationException, "bedrock-agent: %s is required", name)
	case len(value) > rdsinstance.MaxKBIdentifierBytes:
		return awserrors.Errorf(awserrors.ErrorValidationException,
			"bedrock-agent: %s is longer than the %d bytes a PostgreSQL identifier holds", name, rdsinstance.MaxKBIdentifierBytes)
	case strings.ContainsRune(value, 0) || strings.Contains(value, "."):
		return awserrors.Errorf(awserrors.ErrorValidationException, "bedrock-agent: %s holds a character a name cannot hold", name)
	}
	return nil
}
