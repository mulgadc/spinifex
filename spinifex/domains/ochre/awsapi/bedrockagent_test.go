// In-package: exercises the unexported AWS<->internal mapper helpers
// (kbStatusToAWS, embeddingModelIDFromARN, ...) directly, alongside the
// operation-level tests through the exported Create/Get/List/Delete
// functions.
//
//test:in-package
package awsapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/bedrockagent"
	"github.com/mulgadc/spinifex/internal/testkit"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const bedrockAgentTestAccount = "111111111111"

// fakeBedrockAgentVectorService serves scripted responses so bedrockagent.go's
// mapping logic can be exercised without a daemon or a live NATS connection,
// mirroring operator/cli's fakeVectorService for this package.
type fakeBedrockAgentVectorService struct {
	createIndexReq *ochrevector.CreateIndexRequest
	createIndexErr error

	deletedIndexIDs []string
	deleteIndexErr  error

	ingestReq  *ochrevector.IngestRequest
	ingestResp ochrevector.IngestResponse
	ingestErr  error

	describeJobResp ochrevector.DescribeJobResponse
	describeJobErr  error

	listJobsReq  *ochrevector.ListJobsRequest
	listJobsResp ochrevector.ListJobsResponse
	listJobsErr  error

	queryReq  *ochrevector.QueryRequest
	queryResp ochrevector.QueryResponse
	queryErr  error

	stopJobReq  *ochrevector.StopJobRequest
	stopJobResp ochrevector.StopJobResponse
	stopJobErr  error
}

func (f *fakeBedrockAgentVectorService) CreateIndex(_ context.Context, req *ochrevector.CreateIndexRequest, _ string) (*ochrevector.CreateIndexResponse, error) {
	f.createIndexReq = req
	if f.createIndexErr != nil {
		return nil, f.createIndexErr
	}
	return &ochrevector.CreateIndexResponse{Index: ochrevector.Record{
		ID: req.IndexID, Name: req.Name, Dimension: req.Dimension,
		EmbeddingModel: req.EmbeddingModel, State: ochrevector.StateReady,
	}}, nil
}

func (f *fakeBedrockAgentVectorService) DeleteIndex(_ context.Context, req *ochrevector.DeleteIndexRequest, _ string) (*ochrevector.DeleteIndexResponse, error) {
	f.deletedIndexIDs = append(f.deletedIndexIDs, req.IndexID)
	if f.deleteIndexErr != nil {
		return nil, f.deleteIndexErr
	}
	return &ochrevector.DeleteIndexResponse{}, nil
}

func (f *fakeBedrockAgentVectorService) ListIndexes(_ context.Context, _ *ochrevector.ListIndexesRequest, _ string) (*ochrevector.ListIndexesResponse, error) {
	return &ochrevector.ListIndexesResponse{}, nil
}

func (f *fakeBedrockAgentVectorService) Ingest(_ context.Context, req *ochrevector.IngestRequest, _ string) (*ochrevector.IngestResponse, error) {
	f.ingestReq = req
	if f.ingestErr != nil {
		return nil, f.ingestErr
	}
	resp := f.ingestResp
	return &resp, nil
}

func (f *fakeBedrockAgentVectorService) DescribeJob(_ context.Context, _ *ochrevector.DescribeJobRequest, _ string) (*ochrevector.DescribeJobResponse, error) {
	if f.describeJobErr != nil {
		return nil, f.describeJobErr
	}
	resp := f.describeJobResp
	return &resp, nil
}

func (f *fakeBedrockAgentVectorService) ListJobs(_ context.Context, req *ochrevector.ListJobsRequest, _ string) (*ochrevector.ListJobsResponse, error) {
	f.listJobsReq = req
	if f.listJobsErr != nil {
		return nil, f.listJobsErr
	}
	resp := ochrevector.ListJobsResponse{Jobs: slices.Clone(f.listJobsResp.Jobs)}
	return &resp, nil
}

func (f *fakeBedrockAgentVectorService) Query(_ context.Context, req *ochrevector.QueryRequest, _ string) (*ochrevector.QueryResponse, error) {
	f.queryReq = req
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	resp := f.queryResp
	return &resp, nil
}

func (f *fakeBedrockAgentVectorService) StopJob(_ context.Context, req *ochrevector.StopJobRequest, _ string) (*ochrevector.StopJobResponse, error) {
	f.stopJobReq = req
	if f.stopJobErr != nil {
		return nil, f.stopJobErr
	}
	resp := f.stopJobResp
	return &resp, nil
}

var _ ochrevector.VectorService = (*fakeBedrockAgentVectorService)(nil)

func newBedrockAgentTestStores(t *testing.T) (*ochrevector.KBStore, *ochrevector.DataSourceStore) {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	return ochrevector.NewKBStore(js), ochrevector.NewDataSourceStore(js)
}

func TestEmbeddingModelIDFromARN(t *testing.T) {
	cases := []struct{ arn, want string }{
		{"arn:aws:bedrock:us-east-1::foundation-model/amazon.titan-embed-text-v2:0", "amazon.titan-embed-text-v2:0"},
		{"amazon.titan-embed-text-v2:0", "amazon.titan-embed-text-v2:0"},
		{"", ""},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, embeddingModelIDFromARN(tc.arn))
	}
}

func TestBucketNameFromS3ARN_And_FormatS3BucketARN_RoundTrip(t *testing.T) {
	assert.Equal(t, "my-bucket", bucketNameFromS3ARN("arn:aws:s3:::my-bucket"))
	assert.Equal(t, "my-bucket", bucketNameFromS3ARN("my-bucket"))
	assert.Equal(t, "arn:aws:s3:::my-bucket", formatS3BucketARN("my-bucket"))
	assert.Equal(t, "my-bucket", bucketNameFromS3ARN(formatS3BucketARN("my-bucket")))
}

func TestKBStatusToAWS(t *testing.T) {
	cases := []struct{ status, want string }{
		{ochrevector.StateReady, bedrockagent.KnowledgeBaseStatusActive},
		{ochrevector.StateCreating, bedrockagent.KnowledgeBaseStatusCreating},
		{ochrevector.StateDeleting, bedrockagent.KnowledgeBaseStatusDeleting},
		{ochrevector.StateStale, bedrockagent.KnowledgeBaseStatusFailed},
		{"unknown", bedrockagent.KnowledgeBaseStatusFailed},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, kbStatusToAWS(tc.status))
	}
}

func TestDataSourceStatusToAWS(t *testing.T) {
	assert.Equal(t, bedrockagent.DataSourceStatusDeleting, dataSourceStatusToAWS(ochrevector.StateDeleting))
	assert.Equal(t, bedrockagent.DataSourceStatusAvailable, dataSourceStatusToAWS(ochrevector.StateReady))
}

func TestJobStateToAWS(t *testing.T) {
	cases := []struct{ state, want string }{
		{ochrevector.JobStatePending, bedrockagent.IngestionJobStatusStarting},
		{ochrevector.JobStateRunning, bedrockagent.IngestionJobStatusInProgress},
		{ochrevector.JobStateReady, bedrockagent.IngestionJobStatusComplete},
		{ochrevector.JobStateFailed, bedrockagent.IngestionJobStatusFailed},
		{ochrevector.JobStateStopped, ingestionJobStatusStopped},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, jobStateToAWS(tc.state))
	}
}

func TestTranslateVectorErr(t *testing.T) {
	assert.NoError(t, translateVectorErr(nil))
	assert.True(t, awserrors.IsErrorCode(translateVectorErr(ochrevector.ErrIndexNotFound), awserrors.ErrorResourceNotFoundException))
	assert.True(t, awserrors.IsErrorCode(translateVectorErr(ochrevector.ErrJobNotFound), awserrors.ErrorResourceNotFoundException))
	assert.True(t, awserrors.IsErrorCode(translateVectorErr(ochrevector.ErrIndexExists), awserrors.ErrorConflictException))
}

// TestTranslateVectorErr_BackendDownMapsToServiceUnavailable proves a
// backend-down error (NATS no-responder/timeout, or a bare context deadline)
// maps to ServiceUnavailableException (503) rather than passing through to
// ErrorHandler's opaque ServerInternal (500) fallback.
func TestTranslateVectorErr_BackendDownMapsToServiceUnavailable(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"no responders", fmt.Errorf("NATS request to ochre.vector.query: %w", nats.ErrNoResponders)},
		{"timeout", fmt.Errorf("NATS request to ochre.vector.query: %w", nats.ErrTimeout)},
		{"deadline exceeded", fmt.Errorf("query: %w", context.DeadlineExceeded)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := translateVectorErr(tc.err)
			require.Error(t, got)
			assert.True(t, awserrors.IsErrorCode(got, awserrors.ErrorServiceUnavailableException))
		})
	}
}

// TestTranslateVectorErr_UnmappedErrorPassesThrough proves an error not
// otherwise classified above passes through unchanged, unaffected by the
// new nats/timeout cases -- ErrorHandler's own fallback still sanitizes it
// to ServerInternal.
func TestTranslateVectorErr_UnmappedErrorPassesThrough(t *testing.T) {
	original := errors.New("some other internal failure")
	assert.Equal(t, original, translateVectorErr(original))
}

func validCreateKBInput() *bedrockagent.CreateKnowledgeBaseInput {
	return &bedrockagent.CreateKnowledgeBaseInput{
		Name:    aws.String("docs"),
		RoleArn: aws.String("arn:aws:iam::111111111111:role/kb-role"),
		StorageConfiguration: &bedrockagent.StorageConfiguration{
			Type: aws.String(bedrockagent.KnowledgeBaseStorageTypeRds),
			RdsConfiguration: &bedrockagent.RdsConfiguration{
				ResourceArn:  aws.String("arn:aws:rds:us-east-1:111111111111:db:kb-db"),
				DatabaseName: aws.String("kb"),
				TableName:    aws.String("chunks"),
				FieldMapping: &bedrockagent.RdsFieldMapping{
					PrimaryKeyField: aws.String("id"), VectorField: aws.String("embedding"),
					TextField: aws.String("chunks"), MetadataField: aws.String("metadata"),
				},
			},
		},
		KnowledgeBaseConfiguration: &bedrockagent.KnowledgeBaseConfiguration{
			Type: aws.String(bedrockagent.KnowledgeBaseTypeVector),
			VectorKnowledgeBaseConfiguration: &bedrockagent.VectorKnowledgeBaseConfiguration{
				EmbeddingModelArn: aws.String("arn:aws:bedrock:us-east-1::foundation-model/amazon.titan-embed-text-v2:0"),
				EmbeddingModelConfiguration: &bedrockagent.EmbeddingModelConfiguration{
					BedrockEmbeddingModelConfiguration: &bedrockagent.BedrockEmbeddingModelConfiguration{Dimensions: aws.Int64(1024)},
				},
			},
		},
	}
}

func TestCreateKnowledgeBase_MapsEmbeddingModelAndDimension(t *testing.T) {
	kb, _ := newBedrockAgentTestStores(t)
	vector := &fakeBedrockAgentVectorService{}
	ctx := context.Background()

	out, err := CreateKnowledgeBase(ctx, bedrockAgentTestAccount, "us-east-1", kb, vector, &fakeCustomerStore{}, allowEveryStoreAction, validCreateKBInput())
	require.NoError(t, err)

	require.NotNil(t, vector.createIndexReq)
	assert.Equal(t, 1024, vector.createIndexReq.Dimension)
	assert.Equal(t, "amazon.titan-embed-text-v2:0", vector.createIndexReq.EmbeddingModel)

	assert.Equal(t, bedrockagent.KnowledgeBaseStatusActive, aws.StringValue(out.KnowledgeBase.Status))
	assert.Equal(t, "docs", aws.StringValue(out.KnowledgeBase.Name))
	dims := out.KnowledgeBase.KnowledgeBaseConfiguration.VectorKnowledgeBaseConfiguration.EmbeddingModelConfiguration.BedrockEmbeddingModelConfiguration.Dimensions
	assert.Equal(t, int64(1024), aws.Int64Value(dims))
	assert.Contains(t, aws.StringValue(out.KnowledgeBase.KnowledgeBaseArn), "knowledge-base/")
}

func TestCreateKnowledgeBase_MissingDimensionsIsValidationException(t *testing.T) {
	kb, _ := newBedrockAgentTestStores(t)
	vector := &fakeBedrockAgentVectorService{}
	input := validCreateKBInput()
	input.KnowledgeBaseConfiguration.VectorKnowledgeBaseConfiguration.EmbeddingModelConfiguration = nil

	_, err := CreateKnowledgeBase(context.Background(), bedrockAgentTestAccount, "us-east-1", kb, vector, &fakeCustomerStore{}, allowEveryStoreAction, input)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException))
}

// TestCreateKnowledgeBase_RollbackFailureIsLoggedNotSwallowed proves that
// when kb.Create fails (forcing the just-created index's rollback delete)
// and that rollback delete itself also fails, the caller still sees kb.Create's
// own error unchanged -- not the rollback's -- while the rollback failure is
// logged at Error level with the orphaned index id, so an orphan stays
// observable instead of vanishing silently.
func TestCreateKnowledgeBase_RollbackFailureIsLoggedNotSwallowed(t *testing.T) {
	var buf strings.Builder
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(slog.New(slog.DiscardHandler)) })

	// A KBStore with no JetStream client makes kb.Create fail deterministically
	// (independent of the randomly generated knowledge base id), so the
	// rollback path is reached without needing to force a real id collision.
	kb := ochrevector.NewKBStore(nil)
	vector := &fakeBedrockAgentVectorService{deleteIndexErr: errors.New("rollback backend unavailable")}

	_, err := CreateKnowledgeBase(context.Background(), bedrockAgentTestAccount, "us-east-1", kb, vector, &fakeCustomerStore{}, allowEveryStoreAction, validCreateKBInput())
	require.Error(t, err)
	// The caller-visible error is kb.Create's own failure, not the rollback's.
	assert.Contains(t, err.Error(), "knowledge base store has no JetStream client configured")
	assert.NotContains(t, err.Error(), "rollback backend unavailable")

	require.Len(t, vector.deletedIndexIDs, 1, "rollback delete must still be attempted")
	orphanedIndexID := vector.deletedIndexIDs[0]

	logOutput := buf.String()
	assert.Contains(t, logOutput, "level=ERROR")
	assert.Contains(t, logOutput, "orphaned index")
	assert.Contains(t, logOutput, orphanedIndexID)
	assert.Contains(t, logOutput, "rollback backend unavailable")
}

func TestDeleteKnowledgeBase_MarksOnlyTheKnowledgeBaseDeleting(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1", Status: ochrevector.StateReady}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{ID: "ds-1", KnowledgeBaseID: "kb-1"}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{ID: "ds-2", KnowledgeBaseID: "kb-1"}))

	out, err := DeleteKnowledgeBase(ctx, bedrockAgentTestAccount, kb, &bedrockagent.DeleteKnowledgeBaseInput{KnowledgeBaseId: aws.String("kb-1")})
	require.NoError(t, err)
	assert.Equal(t, bedrockagent.KnowledgeBaseStatusDeleting, aws.StringValue(out.Status))

	got, err := kb.Get(ctx, bedrockAgentTestAccount, "kb-1")
	require.NoError(t, err)
	require.NotNil(t, got, "the record stays until the background cleanup removes the rows")
	assert.Equal(t, ochrevector.StateDeleting, got.Status)

	sources, err := ds.ListByKnowledgeBase(ctx, bedrockAgentTestAccount, "kb-1")
	require.NoError(t, err)
	require.Len(t, sources, 2)
	for _, src := range sources {
		assert.NotEqual(t, ochrevector.StateDeleting, src.Status, "the reaper, not the request, handles each source")
	}
}

func TestDeleteKnowledgeBase_UnknownIDReturnsNotFound(t *testing.T) {
	kb, _ := newBedrockAgentTestStores(t)
	_, err := DeleteKnowledgeBase(context.Background(), bedrockAgentTestAccount, kb, &bedrockagent.DeleteKnowledgeBaseInput{KnowledgeBaseId: aws.String("does-not-exist")})
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorResourceNotFoundException))
}

func TestDeleteDataSource_MarksTheRecordDeletingAndKeepsIt(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1", Status: ochrevector.StateReady}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{ID: "ds-1", KnowledgeBaseID: "kb-1"}))

	out, err := DeleteDataSource(ctx, bedrockAgentTestAccount, ds, &bedrockagent.DeleteDataSourceInput{KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-1")})
	require.NoError(t, err)
	assert.Equal(t, bedrockagent.DataSourceStatusDeleting, aws.StringValue(out.Status))

	got, err := ds.Get(ctx, bedrockAgentTestAccount, "ds-1")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, ochrevector.StateDeleting, got.Status)
}

func TestStartIngestionJob_RefusesADeletingDataSource(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1", Status: ochrevector.StateReady}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{ID: "ds-1", KnowledgeBaseID: "kb-1", Status: ochrevector.StateDeleting}))

	vector := &fakeBedrockAgentVectorService{}
	_, err := StartIngestionJob(ctx, bedrockAgentTestAccount, kb, ds, vector, &bedrockagent.StartIngestionJobInput{KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-1")})
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorConflictException))
	assert.Nil(t, vector.ingestReq, "no job starts for a source being deleted")
}

func TestCreateDataSource_RefusesADeletingKnowledgeBase(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1", Status: ochrevector.StateDeleting, EmbeddingModel: "titan", Dimension: 1024}))

	_, err := CreateDataSource(ctx, bedrockAgentTestAccount, "us-east-1", kb, ds, createDataSourceInput(nil))
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorConflictException))
}

func createDataSourceInput(chunking *bedrockagent.VectorIngestionConfiguration) *bedrockagent.CreateDataSourceInput {
	return &bedrockagent.CreateDataSourceInput{
		KnowledgeBaseId: aws.String("kb-1"),
		Name:            aws.String("s3-docs"),
		DataSourceConfiguration: &bedrockagent.DataSourceConfiguration{
			Type: aws.String(bedrockagent.DataSourceTypeS3),
			S3Configuration: &bedrockagent.S3DataSourceConfiguration{
				BucketArn:         aws.String("arn:aws:s3:::my-bucket"),
				InclusionPrefixes: []*string{aws.String("docs/")},
			},
		},
		VectorIngestionConfiguration: chunking,
	}
}

// D3: ChunkOverlap = round(maxTokens * overlapPercentage/100).
func TestCreateDataSource_ChunkingUnitConversion(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{
		ID: "kb-1", IndexID: "idx-1", Status: ochrevector.StateReady,
		EmbeddingModel: "titan", Dimension: 1024,
	}))

	input := createDataSourceInput(&bedrockagent.VectorIngestionConfiguration{
		ChunkingConfiguration: &bedrockagent.ChunkingConfiguration{
			ChunkingStrategy: aws.String(bedrockagent.ChunkingStrategyFixedSize),
			FixedSizeChunkingConfiguration: &bedrockagent.FixedSizeChunkingConfiguration{
				MaxTokens:         aws.Int64(300),
				OverlapPercentage: aws.Int64(20),
			},
		},
	})

	out, err := CreateDataSource(ctx, bedrockAgentTestAccount, "us-east-1", kb, ds, input)
	require.NoError(t, err)

	rec, err := ds.Get(ctx, bedrockAgentTestAccount, aws.StringValue(out.DataSource.DataSourceId))
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, 300, rec.Source.ChunkSize)
	assert.Equal(t, 60, rec.Source.ChunkOverlap)
	assert.Equal(t, "my-bucket", rec.Source.Bucket)
	assert.Equal(t, "docs/", rec.Source.Prefix)
	// EmbeddingModel/Dimension are inherited from the bound knowledge base.
	assert.Equal(t, "titan", rec.Source.EmbeddingModel)
	assert.Equal(t, 1024, rec.Source.Dimension)

	assert.Equal(t, "arn:aws:s3:::my-bucket", aws.StringValue(out.DataSource.DataSourceConfiguration.S3Configuration.BucketArn))
}

// D3: an omitted chunking block leaves ChunkSize/ChunkOverlap zero, so .9's
// own ingest path applies its defaults rather than this layer inventing one.
func TestCreateDataSource_OmittedChunkingLeavesZeroValues(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1", Status: ochrevector.StateReady}))

	out, err := CreateDataSource(ctx, bedrockAgentTestAccount, "us-east-1", kb, ds, createDataSourceInput(nil))
	require.NoError(t, err)

	rec, err := ds.Get(ctx, bedrockAgentTestAccount, aws.StringValue(out.DataSource.DataSourceId))
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Zero(t, rec.Source.ChunkSize)
	assert.Zero(t, rec.Source.ChunkOverlap)
}

func TestCreateDataSource_RejectsNonS3Type(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1"}))

	input := createDataSourceInput(nil)
	input.DataSourceConfiguration.Type = aws.String("WEB")
	input.DataSourceConfiguration.S3Configuration = nil

	_, err := CreateDataSource(ctx, bedrockAgentTestAccount, "us-east-1", kb, ds, input)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException))
}

func TestCreateDataSource_UnknownKnowledgeBaseIsNotFound(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	_, err := CreateDataSource(context.Background(), bedrockAgentTestAccount, "us-east-1", kb, ds, createDataSourceInput(nil))
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorResourceNotFoundException))
}

func TestStartIngestionJob_BuildsIngestRequestFromDataSourceAgainstBoundIndex(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1", Status: ochrevector.StateReady}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{
		ID: "ds-1", KnowledgeBaseID: "kb-1",
		Source: ochrevector.SourceSpec{Bucket: "b1", Prefix: "p1"},
	}))

	vector := &fakeBedrockAgentVectorService{ingestResp: ochrevector.IngestResponse{
		Job: ochrevector.JobRecord{ID: "job-1", IndexID: "idx-1", DataSourceID: "ds-1", State: ochrevector.JobStatePending},
	}}
	out, err := StartIngestionJob(ctx, bedrockAgentTestAccount, kb, ds, vector, &bedrockagent.StartIngestionJobInput{
		KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-1"),
	})
	require.NoError(t, err)

	require.NotNil(t, vector.ingestReq)
	assert.Equal(t, "idx-1", vector.ingestReq.IndexID)
	assert.Equal(t, "ds-1", vector.ingestReq.DataSourceID)
	assert.Equal(t, "b1", vector.ingestReq.Source.Bucket)
	assert.Equal(t, "p1", vector.ingestReq.Source.Prefix)
	assert.Equal(t, bedrockagent.IngestionJobStatusStarting, aws.StringValue(out.IngestionJob.Status))
}

func TestGetIngestionJob_RejectsJobFromForeignIndex(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1"}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{
		ID: "ds-1", KnowledgeBaseID: "kb-1",
		Source: ochrevector.SourceSpec{Bucket: "b1", Prefix: "p1"},
	}))

	vector := &fakeBedrockAgentVectorService{describeJobResp: ochrevector.DescribeJobResponse{
		Job: ochrevector.JobRecord{ID: "job-1", IndexID: "idx-other", DataSourceID: "ds-1"},
	}}
	_, err := GetIngestionJob(ctx, bedrockAgentTestAccount, kb, ds, vector, &bedrockagent.GetIngestionJobInput{
		KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-1"), IngestionJobId: aws.String("job-1"),
	})
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorResourceNotFoundException))
}

// TestGetIngestionJob_RejectsWrongDataSource proves a job addressed through
// the wrong dataSourceId path segment is rejected even when its IndexID
// matches the knowledge base: a job that really belongs to one data source
// (its exact DataSourceID) must not be readable by guessing a second,
// unrelated data source's id under the same KB. Regression test for the
// ownership check ListIngestionJobs already had but GetIngestionJob was
// missing.
func TestGetIngestionJob_RejectsWrongDataSource(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1"}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{ID: "ds-a", KnowledgeBaseID: "kb-1"}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{ID: "ds-b", KnowledgeBaseID: "kb-1"}))

	// job-1 really belongs to ds-a (its exact DataSourceID), but the request
	// below addresses it through ds-b's path.
	vector := &fakeBedrockAgentVectorService{describeJobResp: ochrevector.DescribeJobResponse{
		Job: ochrevector.JobRecord{ID: "job-1", IndexID: "idx-1", DataSourceID: "ds-a"},
	}}
	_, err := GetIngestionJob(ctx, bedrockAgentTestAccount, kb, ds, vector, &bedrockagent.GetIngestionJobInput{
		KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-b"), IngestionJobId: aws.String("job-1"),
	})
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorResourceNotFoundException))

	// Addressed through its real data source, the same job resolves fine.
	out, err := GetIngestionJob(ctx, bedrockAgentTestAccount, kb, ds, vector, &bedrockagent.GetIngestionJobInput{
		KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-a"), IngestionJobId: aws.String("job-1"),
	})
	require.NoError(t, err)
	assert.Equal(t, "job-1", aws.StringValue(out.IngestionJob.IngestionJobId))
}

// TestGetIngestionJob_RejectsEmptyDataSourceID proves a job with no
// DataSourceID at all (started directly against ochre.vector.ingest, not
// through a bedrock-agent data source) is never returned through a
// dataSourceId path, no matter which data source id is addressed.
func TestGetIngestionJob_RejectsEmptyDataSourceID(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1"}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{ID: "ds-1", KnowledgeBaseID: "kb-1"}))

	vector := &fakeBedrockAgentVectorService{describeJobResp: ochrevector.DescribeJobResponse{
		Job: ochrevector.JobRecord{ID: "job-1", IndexID: "idx-1", DataSourceID: ""},
	}}
	_, err := GetIngestionJob(ctx, bedrockAgentTestAccount, kb, ds, vector, &bedrockagent.GetIngestionJobInput{
		KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-1"), IngestionJobId: aws.String("job-1"),
	})
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorResourceNotFoundException))
}

func TestListIngestionJobs_FiltersToBoundIndexAndExactDataSourceID(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1"}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{ID: "ds-1", KnowledgeBaseID: "kb-1"}))

	now := time.Now().UTC()
	vector := &fakeBedrockAgentVectorService{listJobsResp: ochrevector.ListJobsResponse{Jobs: []ochrevector.JobRecord{
		{ID: "job-match", IndexID: "idx-1", DataSourceID: "ds-1", State: ochrevector.JobStateReady, CreatedAt: now, UpdatedAt: now},
		{ID: "job-wrong-index", IndexID: "idx-2", DataSourceID: "ds-1", CreatedAt: now, UpdatedAt: now},
		{ID: "job-wrong-datasource", IndexID: "idx-1", DataSourceID: "ds-other", CreatedAt: now, UpdatedAt: now},
		{ID: "job-no-datasource", IndexID: "idx-1", DataSourceID: "", CreatedAt: now, UpdatedAt: now},
	}}}

	out, err := ListIngestionJobs(ctx, bedrockAgentTestAccount, kb, ds, vector, &bedrockagent.ListIngestionJobsInput{
		KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-1"),
	})
	require.NoError(t, err)
	require.Len(t, out.IngestionJobSummaries, 1)
	assert.Equal(t, "job-match", aws.StringValue(out.IngestionJobSummaries[0].IngestionJobId))
	assert.Equal(t, bedrockagent.IngestionJobStatusComplete, aws.StringValue(out.IngestionJobSummaries[0].Status))
}

// TestStopIngestionJob_CancelsBoundJobAndReturnsStoppedStatus proves a
// StopIngestionJob call resolved against the right knowledge base/data
// source reaches VectorService.StopJob and renders its STOPPED result.
func TestStopIngestionJob_CancelsBoundJobAndReturnsStoppedStatus(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1"}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{ID: "ds-1", KnowledgeBaseID: "kb-1"}))

	vector := &fakeBedrockAgentVectorService{
		describeJobResp: ochrevector.DescribeJobResponse{
			Job: ochrevector.JobRecord{ID: "job-1", IndexID: "idx-1", DataSourceID: "ds-1", State: ochrevector.JobStateRunning},
		},
		stopJobResp: ochrevector.StopJobResponse{
			Job: ochrevector.JobRecord{ID: "job-1", IndexID: "idx-1", DataSourceID: "ds-1", State: ochrevector.JobStateStopped},
		},
	}
	out, err := StopIngestionJob(ctx, bedrockAgentTestAccount, kb, ds, vector, &StopIngestionJobInput{
		KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-1"), IngestionJobId: aws.String("job-1"),
	})
	require.NoError(t, err)
	require.NotNil(t, vector.stopJobReq)
	assert.Equal(t, "job-1", vector.stopJobReq.JobID)
	assert.Equal(t, ingestionJobStatusStopped, aws.StringValue(out.IngestionJob.Status))
}

// TestStopIngestionJob_RejectsJobFromForeignIndex mirrors
// TestGetIngestionJob_RejectsJobFromForeignIndex: a job whose IndexID does
// not match the addressed knowledge base's bound index must not be
// cancellable through it.
func TestStopIngestionJob_RejectsJobFromForeignIndex(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1"}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{ID: "ds-1", KnowledgeBaseID: "kb-1"}))

	vector := &fakeBedrockAgentVectorService{describeJobResp: ochrevector.DescribeJobResponse{
		Job: ochrevector.JobRecord{ID: "job-1", IndexID: "idx-other", DataSourceID: "ds-1"},
	}}
	_, err := StopIngestionJob(ctx, bedrockAgentTestAccount, kb, ds, vector, &StopIngestionJobInput{
		KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-1"), IngestionJobId: aws.String("job-1"),
	})
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorResourceNotFoundException))
	assert.Nil(t, vector.stopJobReq, "StopJob must never be reached for a job that fails the ownership check")
}

// TestStopIngestionJob_MissingIngestionJobIDIsValidationException proves the
// same input guard GetIngestionJob has applies to StopIngestionJob.
func TestStopIngestionJob_MissingIngestionJobIDIsValidationException(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	_, err := StopIngestionJob(context.Background(), bedrockAgentTestAccount, kb, ds, &fakeBedrockAgentVectorService{}, &StopIngestionJobInput{
		KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-1"),
	})
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException))
}

func TestCreateKnowledgeBase_BindsTheIndexToTheCustomerStore(t *testing.T) {
	kb, _ := newBedrockAgentTestStores(t)
	vector := &fakeBedrockAgentVectorService{}
	input := validCreateKBInput()

	_, err := CreateKnowledgeBase(context.Background(), bedrockAgentTestAccount, "us-east-1", kb, vector, &fakeCustomerStore{}, allowEveryStoreAction, input)
	require.NoError(t, err)

	require.NotNil(t, vector.createIndexReq)
	assert.Equal(t, aws.StringValue(input.RoleArn), vector.createIndexReq.RoleArn)
	require.NotNil(t, vector.createIndexReq.Store)
	rds := input.StorageConfiguration.RdsConfiguration
	assert.Equal(t, aws.StringValue(rds.DatabaseName), vector.createIndexReq.Store.Database)
	assert.Equal(t, aws.StringValue(rds.FieldMapping.VectorField), vector.createIndexReq.Store.VectorField)
	assert.Equal(t, aws.StringValue(rds.FieldMapping.MetadataField), vector.createIndexReq.Store.MetadataField)
	assert.NotEmpty(t, vector.createIndexReq.Store.Instance)
	assert.NotEmpty(t, vector.createIndexReq.Store.Table)
}

func TestCreateDataSource_StoresAndEchoesTheDataDeletionPolicy(t *testing.T) {
	for _, tc := range []struct{ name, given, want string }{
		{"defaults to DELETE", "", "DELETE"},
		{"DELETE", "DELETE", "DELETE"},
		{"RETAIN", "RETAIN", "RETAIN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kb, ds := newBedrockAgentTestStores(t)
			ctx := context.Background()
			require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1", Status: ochrevector.StateReady}))
			input := createDataSourceInput(nil)
			if tc.given != "" {
				input.DataDeletionPolicy = aws.String(tc.given)
			}

			out, err := CreateDataSource(ctx, bedrockAgentTestAccount, "us-east-1", kb, ds, input)
			require.NoError(t, err)
			assert.Equal(t, tc.want, aws.StringValue(out.DataSource.DataDeletionPolicy))

			id := aws.StringValue(out.DataSource.DataSourceId)
			rec, err := ds.Get(ctx, bedrockAgentTestAccount, id)
			require.NoError(t, err)
			assert.Equal(t, tc.want, rec.DataDeletionPolicy, "the default is stored, not left to the reader")

			got, err := GetDataSource(ctx, bedrockAgentTestAccount, "us-east-1", ds, &bedrockagent.GetDataSourceInput{
				KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String(id),
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, aws.StringValue(got.DataSource.DataDeletionPolicy))
		})
	}
}

func TestCreateDataSource_RefusesAnyOtherDataDeletionPolicy(t *testing.T) {
	for _, policy := range []string{"delete", "KEEP", "RETAIN ", "ALL"} {
		t.Run(policy, func(t *testing.T) {
			kb, ds := newBedrockAgentTestStores(t)
			ctx := context.Background()
			require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1", Status: ochrevector.StateReady}))
			input := createDataSourceInput(nil)
			input.DataDeletionPolicy = aws.String(policy)

			_, err := CreateDataSource(ctx, bedrockAgentTestAccount, "us-east-1", kb, ds, input)

			require.Error(t, err)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException), "got %v", err)
			recs, listErr := ds.List(ctx, bedrockAgentTestAccount)
			require.NoError(t, listErr)
			assert.Empty(t, recs, "a refused create stores nothing")
		})
	}
}

// A record written before the policy existed reads as DELETE, as on AWS.
func TestGetDataSource_ARecordWithNoPolicyReadsAsDelete(t *testing.T) {
	kb, ds := newBedrockAgentTestStores(t)
	ctx := context.Background()
	require.NoError(t, kb.Create(ctx, bedrockAgentTestAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1", Status: ochrevector.StateReady}))
	require.NoError(t, ds.Create(ctx, bedrockAgentTestAccount, ochrevector.DataSourceRecord{ID: "ds-old", KnowledgeBaseID: "kb-1", Name: "old", Status: ochrevector.StateReady}))

	got, err := GetDataSource(ctx, bedrockAgentTestAccount, "us-east-1", ds, &bedrockagent.GetDataSourceInput{
		KnowledgeBaseId: aws.String("kb-1"), DataSourceId: aws.String("ds-old"),
	})

	require.NoError(t, err)
	assert.Equal(t, "DELETE", aws.StringValue(got.DataSource.DataDeletionPolicy))
}
