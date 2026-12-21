// In-package: exercises BedrockAgent_Request's route table, dispatcher, and
// the per-route handler closures in bedrockAgentRoutes end-to-end over real
// HTTP requests, mirroring bedrock_request_test.go's harness for the sibling
// bedrock/bedrock-runtime services.
//
//test:in-package
package awsapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/bedrockagent"
	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	"github.com/mulgadc/spinifex/internal/testkit"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/passrole"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newBedrockAgentRequestGateway builds a pipeline.Config with fresh
// gateway-owned KB/DataSource stores over a real (embedded) JetStream and an
// allow-everything IAMService, so the policy gate passes on a real evaluation
// rather than a bypass, mirroring newBedrockRequestGateway.
// The region the fixtures' ARNs name.
const bedrockAgentTestRegion = "us-east-1"

func newBedrockAgentRequestGateway(t *testing.T, vector ochrevector.VectorService) *testGateway {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	return &testGateway{Deps: Deps{
		KB:          ochrevector.NewKBStore(js),
		DataSources: ochrevector.NewDataSourceStore(js),
		Vector:      vector,

		CustomerStore:   &fakeCustomerStore{},
		StoreAuthorizer: allowEveryStoreAction,
	}, region: bedrockAgentTestRegion}
}

func bedrockAgentRequestWithAccount(method, path, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	return req.WithContext(context.WithValue(req.Context(), accountKey{}, bedrockAgentTestAccount))
}

const createKnowledgeBaseRequestBody = `{
	"name": "docs",
	"roleArn": "arn:aws:iam::111111111111:role/kb-role",
	"storageConfiguration": {"type": "RDS", "rdsConfiguration": {
		"resourceArn": "arn:aws:rds:us-east-1:111111111111:db:kb-db",
		"databaseName": "kb", "tableName": "bedrock_integration.chunks",
		"fieldMapping": {"primaryKeyField": "id", "vectorField": "embedding", "textField": "chunks", "metadataField": "metadata"}}},
	"knowledgeBaseConfiguration": {
		"type": "VECTOR",
		"vectorKnowledgeBaseConfiguration": {
			"embeddingModelArn": "arn:aws:bedrock:us-east-1::foundation-model/amazon.titan-embed-text-v2:0",
			"embeddingModelConfiguration": {
				"bedrockEmbeddingModelConfiguration": {"dimensions": 1024}
			}
		}
	}
}`

// createTestKnowledgeBase drives CreateKnowledgeBase through the HTTP route
// so tests that need an existing knowledge base don't have to hand-build a
// KBRecord, and returns its generated id.
func createTestKnowledgeBase(t *testing.T, gw *testGateway) string {
	t.Helper()
	req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/", createKnowledgeBaseRequestBody)
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, req))
	require.Equal(t, http.StatusOK, w.Code)
	var out bedrockagent.CreateKnowledgeBaseOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	return *out.KnowledgeBase.KnowledgeBaseId
}

func TestBedrockAgentRequest_CreateKnowledgeBase(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})

	req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/", createKnowledgeBaseRequestBody)
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, req))
	require.Equal(t, http.StatusOK, w.Code)

	var out bedrockagent.CreateKnowledgeBaseOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	assert.Equal(t, "docs", *out.KnowledgeBase.Name)
	assert.Equal(t, bedrockagent.KnowledgeBaseStatusActive, *out.KnowledgeBase.Status)
}

func TestBedrockAgentRequest_CreateKnowledgeBase_MalformedBodyReturnsValidationException(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})

	req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/", "{not-json")
	w := httptest.NewRecorder()
	err := gw.BedrockAgent_Request(w, req)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorValidationException, err.Error())
}

func TestBedrockAgentRequest_GetKnowledgeBase(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})
	id := createTestKnowledgeBase(t, gw)

	req := bedrockAgentRequestWithAccount(http.MethodGet, "/knowledgebases/"+id, "")
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, req))
	require.Equal(t, http.StatusOK, w.Code)

	var out bedrockagent.GetKnowledgeBaseOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	assert.Equal(t, id, *out.KnowledgeBase.KnowledgeBaseId)
}

func TestBedrockAgentRequest_GetKnowledgeBase_NotFound(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})

	req := bedrockAgentRequestWithAccount(http.MethodGet, "/knowledgebases/does-not-exist", "")
	w := httptest.NewRecorder()
	err := gw.BedrockAgent_Request(w, req)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorResourceNotFoundException))
}

func TestBedrockAgentRequest_ListKnowledgeBases(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})
	id := createTestKnowledgeBase(t, gw)

	req := bedrockAgentRequestWithAccount(http.MethodPost, "/knowledgebases/", "")
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, req))
	require.Equal(t, http.StatusOK, w.Code)

	var out bedrockagent.ListKnowledgeBasesOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	require.Len(t, out.KnowledgeBaseSummaries, 1)
	assert.Equal(t, id, *out.KnowledgeBaseSummaries[0].KnowledgeBaseId)
}

const createDataSourceRequestBody = `{
	"name": "s3-docs",
	"dataSourceConfiguration": {
		"type": "S3",
		"s3Configuration": {
			"bucketArn": "arn:aws:s3:::my-bucket",
			"inclusionPrefixes": ["docs/"]
		}
	},
	"vectorIngestionConfiguration": {
		"chunkingConfiguration": {
			"chunkingStrategy": "FIXED_SIZE",
			"fixedSizeChunkingConfiguration": {"maxTokens": 300, "overlapPercentage": 20}
		}
	}
}`

func createTestDataSource(t *testing.T, gw *testGateway, kbID string) string {
	t.Helper()
	req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/"+kbID+"/datasources/", createDataSourceRequestBody)
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, req))
	require.Equal(t, http.StatusOK, w.Code)
	var out bedrockagent.CreateDataSourceOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	return *out.DataSource.DataSourceId
}

func TestBedrockAgentRequest_CreateDataSource(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})
	kbID := createTestKnowledgeBase(t, gw)

	req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/"+kbID+"/datasources/", createDataSourceRequestBody)
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, req))
	require.Equal(t, http.StatusOK, w.Code)

	var out bedrockagent.CreateDataSourceOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	assert.Equal(t, "s3-docs", *out.DataSource.Name)
	assert.Equal(t, "arn:aws:s3:::my-bucket", *out.DataSource.DataSourceConfiguration.S3Configuration.BucketArn)
}

func TestBedrockAgentRequest_CreateDataSource_UnknownKnowledgeBaseNotFound(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})

	req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/does-not-exist/datasources/", createDataSourceRequestBody)
	w := httptest.NewRecorder()
	err := gw.BedrockAgent_Request(w, req)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorResourceNotFoundException))
}

func TestBedrockAgentRequest_GetDataSource(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})
	kbID := createTestKnowledgeBase(t, gw)
	dsID := createTestDataSource(t, gw, kbID)

	req := bedrockAgentRequestWithAccount(http.MethodGet, "/knowledgebases/"+kbID+"/datasources/"+dsID, "")
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, req))
	require.Equal(t, http.StatusOK, w.Code)

	var out bedrockagent.GetDataSourceOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	assert.Equal(t, dsID, *out.DataSource.DataSourceId)
}

func TestBedrockAgentRequest_ListDataSources(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})
	kbID := createTestKnowledgeBase(t, gw)
	dsID := createTestDataSource(t, gw, kbID)

	req := bedrockAgentRequestWithAccount(http.MethodPost, "/knowledgebases/"+kbID+"/datasources/", "")
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, req))
	require.Equal(t, http.StatusOK, w.Code)

	var out bedrockagent.ListDataSourcesOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	require.Len(t, out.DataSourceSummaries, 1)
	assert.Equal(t, dsID, *out.DataSourceSummaries[0].DataSourceId)
}

func TestBedrockAgentRequest_DeleteDataSource(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})
	kbID := createTestKnowledgeBase(t, gw)
	dsID := createTestDataSource(t, gw, kbID)

	req := bedrockAgentRequestWithAccount(http.MethodDelete, "/knowledgebases/"+kbID+"/datasources/"+dsID, "")
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, req))
	require.Equal(t, http.StatusOK, w.Code)

	getReq := bedrockAgentRequestWithAccount(http.MethodGet, "/knowledgebases/"+kbID+"/datasources/"+dsID, "")
	w2 := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w2, getReq))
	var got bedrockagent.GetDataSourceOutput
	require.NoError(t, json.Unmarshal(w2.Body.Bytes(), &got))
	assert.Equal(t, bedrockagent.DataSourceStatusDeleting, aws.StringValue(got.DataSource.Status))
}

func TestBedrockAgentRequest_DeleteKnowledgeBase(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})
	kbID := createTestKnowledgeBase(t, gw)
	createTestDataSource(t, gw, kbID)

	req := bedrockAgentRequestWithAccount(http.MethodDelete, "/knowledgebases/"+kbID, "")
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, req))
	require.Equal(t, http.StatusOK, w.Code)

	getReq := bedrockAgentRequestWithAccount(http.MethodGet, "/knowledgebases/"+kbID, "")
	w2 := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w2, getReq))
	var got bedrockagent.GetKnowledgeBaseOutput
	require.NoError(t, json.Unmarshal(w2.Body.Bytes(), &got))
	assert.Equal(t, bedrockagent.KnowledgeBaseStatusDeleting, aws.StringValue(got.KnowledgeBase.Status))
}

func TestBedrockAgentRequest_StartAndListAndGetIngestionJob(t *testing.T) {
	vector := &fakeBedrockAgentVectorService{ingestResp: ochrevector.IngestResponse{
		Job: ochrevector.JobRecord{ID: "job-1", State: ochrevector.JobStatePending},
	}}
	gw := newBedrockAgentRequestGateway(t, vector)
	kbID := createTestKnowledgeBase(t, gw)
	dsID := createTestDataSource(t, gw, kbID)

	// vector.Ingest doesn't stamp IndexID/DataSourceID on the returned job
	// itself (that's jobRecordToOutput's job, driven by the KB's own bound
	// index), but ListJobs/GetIngestionJob key off the fake's own scripted
	// response, so both are seeded from the stores' own records here: IndexID
	// from the KB, DataSourceID from the data source's own id (the exact
	// ownership match key GetIngestionJob/ListIngestionJobs use).
	kbRec, err := gw.KB.Get(context.Background(), bedrockAgentTestAccount, kbID)
	require.NoError(t, err)
	dsRec, err := gw.DataSources.Get(context.Background(), bedrockAgentTestAccount, dsID)
	require.NoError(t, err)
	vector.ingestResp.Job.IndexID = kbRec.IndexID
	vector.ingestResp.Job.DataSourceID = dsRec.ID
	vector.describeJobResp = ochrevector.DescribeJobResponse{Job: vector.ingestResp.Job}
	vector.listJobsResp = ochrevector.ListJobsResponse{Jobs: []ochrevector.JobRecord{vector.ingestResp.Job}}

	startReq := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/"+kbID+"/datasources/"+dsID+"/ingestionjobs/", "")
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, startReq))
	require.Equal(t, http.StatusOK, w.Code)
	var startOut bedrockagent.StartIngestionJobOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &startOut))
	assert.Equal(t, "job-1", *startOut.IngestionJob.IngestionJobId)

	listReq := bedrockAgentRequestWithAccount(http.MethodPost, "/knowledgebases/"+kbID+"/datasources/"+dsID+"/ingestionjobs/", "")
	w2 := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w2, listReq))
	require.Equal(t, http.StatusOK, w2.Code)
	var listOut bedrockagent.ListIngestionJobsOutput
	require.NoError(t, json.Unmarshal(w2.Body.Bytes(), &listOut))
	require.Len(t, listOut.IngestionJobSummaries, 1)
	assert.Equal(t, "job-1", *listOut.IngestionJobSummaries[0].IngestionJobId)

	getReq := bedrockAgentRequestWithAccount(http.MethodGet, "/knowledgebases/"+kbID+"/datasources/"+dsID+"/ingestionjobs/job-1", "")
	w3 := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w3, getReq))
	require.Equal(t, http.StatusOK, w3.Code)
	var getOut bedrockagent.GetIngestionJobOutput
	require.NoError(t, json.Unmarshal(w3.Body.Bytes(), &getOut))
	assert.Equal(t, "job-1", *getOut.IngestionJob.IngestionJobId)
}

// TestBedrockAgentRequest_StopIngestionJob proves the StopIngestionJob route
// resolves (bedrockAgentRouter.lookup no longer falls through to
// ErrInvalidAction for it) and round-trips a STOPPED job through the full
// HTTP dispatch path.
func TestBedrockAgentRequest_StopIngestionJob(t *testing.T) {
	vector := &fakeBedrockAgentVectorService{ingestResp: ochrevector.IngestResponse{
		Job: ochrevector.JobRecord{ID: "job-1", State: ochrevector.JobStatePending},
	}}
	gw := newBedrockAgentRequestGateway(t, vector)
	kbID := createTestKnowledgeBase(t, gw)
	dsID := createTestDataSource(t, gw, kbID)

	kbRec, err := gw.KB.Get(context.Background(), bedrockAgentTestAccount, kbID)
	require.NoError(t, err)
	dsRec, err := gw.DataSources.Get(context.Background(), bedrockAgentTestAccount, dsID)
	require.NoError(t, err)
	vector.ingestResp.Job.IndexID = kbRec.IndexID
	vector.ingestResp.Job.DataSourceID = dsRec.ID
	vector.describeJobResp = ochrevector.DescribeJobResponse{Job: vector.ingestResp.Job}
	stopped := vector.ingestResp.Job
	stopped.State = ochrevector.JobStateStopped
	vector.stopJobResp = ochrevector.StopJobResponse{Job: stopped}

	startReq := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/"+kbID+"/datasources/"+dsID+"/ingestionjobs/", "")
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, startReq))
	require.Equal(t, http.StatusOK, w.Code)

	stopReq := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/"+kbID+"/datasources/"+dsID+"/ingestionjobs/job-1/stop", "")
	w2 := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w2, stopReq))
	require.Equal(t, http.StatusOK, w2.Code)

	var out StopIngestionJobOutput
	require.NoError(t, json.Unmarshal(w2.Body.Bytes(), &out))
	assert.Equal(t, "job-1", *out.IngestionJob.IngestionJobId)
	assert.Equal(t, ingestionJobStatusStopped, *out.IngestionJob.Status)
}

func TestBedrockAgentRequest_UnknownRouteReturnsInvalidAction(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})

	req := bedrockAgentRequestWithAccount(http.MethodPatch, "/knowledgebases/", "")
	w := httptest.NewRecorder()
	err := gw.BedrockAgent_Request(w, req)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidAction, err.Error())
}

func TestBedrockAgentRequest_MissingAccountIDReturnsInternalError(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})

	req := httptest.NewRequest(http.MethodPost, "/knowledgebases/", nil)
	w := httptest.NewRecorder()
	// Account-less requests are refused before anything is read or authorized.
	err := gw.BedrockAgent_Request(w, req)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInternalError, err.Error())
	assert.Equal(t, awserrors.ErrorInternalError, err.Error())
}

func TestBedrockAgentRequest_NilDependenciesReturnServerInternal(t *testing.T) {
	gw := &testGateway{}

	req := bedrockAgentRequestWithAccount(http.MethodPost, "/knowledgebases/", "")
	w := httptest.NewRecorder()
	err := gw.BedrockAgent_Request(w, req)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())
}

func createKnowledgeBaseBodyWithStorage(storage string) string {
	return `{
	"name": "docs",
	"roleArn": "arn:aws:iam::111111111111:role/kb-role",
	"storageConfiguration": ` + storage + `,
	"knowledgeBaseConfiguration": {
		"type": "VECTOR",
		"vectorKnowledgeBaseConfiguration": {
			"embeddingModelArn": "arn:aws:bedrock:us-east-1::foundation-model/amazon.titan-embed-text-v2:0",
			"embeddingModelConfiguration": {
				"bedrockEmbeddingModelConfiguration": {"dimensions": 1024}
			}
		}
	}
}`
}

// A knowledge base keeps its vectors only in an RDS instance of the caller's
// account, so every other store, a secret ARN and a foreign ARN are refused.
func TestBedrockAgentRequest_CreateKnowledgeBase_RefusesNonCustomerStores(t *testing.T) {
	cases := []struct {
		name    string
		storage string
	}{
		{"S3_VECTORS", `{"type": "S3_VECTORS"}`},
		{"OPENSEARCH_SERVERLESS", `{"type": "OPENSEARCH_SERVERLESS"}`},
		{"RDS with credentialsSecretArn", `{"type": "RDS", "rdsConfiguration": {
			"resourceArn": "arn:aws:rds:us-east-1:111111111111:db:kb-db",
			"credentialsSecretArn": "arn:aws:secretsmanager:us-east-1:111111111111:secret:kb-creds",
			"databaseName": "kb", "tableName": "chunks",
			"fieldMapping": {"primaryKeyField": "id", "vectorField": "embedding", "textField": "chunks", "metadataField": "metadata"}}}`},
		{"RDS instance in another account", `{"type": "RDS", "rdsConfiguration": {
			"resourceArn": "arn:aws:rds:us-east-1:222222222222:db:other-db",
			"databaseName": "kb", "tableName": "chunks",
			"fieldMapping": {"primaryKeyField": "id", "vectorField": "embedding", "textField": "chunks", "metadataField": "metadata"}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vector := &fakeBedrockAgentVectorService{}
			gw := newBedrockAgentRequestGateway(t, vector)

			req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/", createKnowledgeBaseBodyWithStorage(tc.storage))
			w := httptest.NewRecorder()
			err := gw.BedrockAgent_Request(w, req)

			require.Error(t, err, "create must be refused, got HTTP %d", w.Code)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException), "got %v", err)
			assert.Nil(t, vector.createIndexReq, "a refused create must not create an index")
		})
	}
}

type stubRoles struct{ err error }

func (s stubRoles) ResolveRole(_, roleARN string) (passrole.Role, error) {
	if s.err != nil {
		return passrole.Role{}, s.err
	}
	return passrole.Role{ARN: roleARN, Name: "kb-role"}, nil
}

func createKnowledgeBaseForRole(t *testing.T, gw *testGateway) error {
	t.Helper()
	req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/", createKnowledgeBaseRequestBody)
	return gw.BedrockAgent_Request(httptest.NewRecorder(), req)
}

func TestBedrockAgentRequest_CreateKnowledgeBase_ChecksPassRoleForBedrock(t *testing.T) {
	vector := &fakeBedrockAgentVectorService{}
	gw := newBedrockAgentRequestGateway(t, vector)
	var passed []iampolicy.ConditionKeys
	var resources [][]string
	gw.authorize = func(service, action string, res []string, keys iampolicy.ConditionKeys) error {
		if service == "iam" && action == "PassRole" {
			passed = append(passed, keys)
			resources = append(resources, res)
		}
		return nil
	}

	require.NoError(t, createKnowledgeBaseForRole(t, gw))
	require.Len(t, passed, 1)
	assert.Equal(t, "bedrock.amazonaws.com", passed[0][iampolicy.KeyPassedToService])
	assert.Equal(t, [][]string{{"arn:aws:iam::111111111111:role/kb-role"}}, resources)
	assert.NotNil(t, vector.createIndexReq)
}

func TestBedrockAgentRequest_CreateKnowledgeBase_CallerWithoutPassRoleIsDenied(t *testing.T) {
	vector := &fakeBedrockAgentVectorService{}
	gw := newBedrockAgentRequestGateway(t, vector)
	gw.authorize = func(service, action string, _ []string, _ iampolicy.ConditionKeys) error {
		if service == "iam" && action == "PassRole" {
			return awserrors.Errorf(awserrors.ErrorAccessDenied, "not allowed to pass the role")
		}
		return nil
	}

	err := createKnowledgeBaseForRole(t, gw)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorAccessDenied), "got %v", err)
	assert.Nil(t, vector.createIndexReq, "a refused create must not create an index")
}

func TestBedrockAgentRequest_CreateKnowledgeBase_RoleBedrockCannotAssumeIsRefused(t *testing.T) {
	cases := map[string]struct {
		roles  passrole.Resolver
		trusts func(string, string) (bool, error)
	}{
		"the trust policy does not admit Bedrock": {permissiveRoles{}, func(_, _ string) (bool, error) { return false, nil }},
		"the role does not exist":                 {stubRoles{err: passrole.ErrNotFound}, func(_, _ string) (bool, error) { return true, nil }},
		"the role is in another account":          {stubRoles{err: passrole.ErrForeignAccount}, func(_, _ string) (bool, error) { return true, nil }},
		"the role reference is malformed":         {stubRoles{err: passrole.ErrMalformed}, func(_, _ string) (bool, error) { return true, nil }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			vector := &fakeBedrockAgentVectorService{}
			gw := newBedrockAgentRequestGateway(t, vector)
			gw.Roles, gw.Trusts = tc.roles, tc.trusts

			err := createKnowledgeBaseForRole(t, gw)
			require.Error(t, err)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException), "got %v", err)
			assert.Nil(t, vector.createIndexReq, "a refused create must not create an index")
		})
	}
}

func TestBedrockAgentRequest_CreateKnowledgeBase_RoleOutageIsNotARefusal(t *testing.T) {
	gw := newBedrockAgentRequestGateway(t, &fakeBedrockAgentVectorService{})
	gw.Roles = stubRoles{err: fmt.Errorf("iam unavailable")}

	err := createKnowledgeBaseForRole(t, gw)
	require.Error(t, err)
	assert.False(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException), "an outage must not read as a caller fault: %v", err)
}

func validRDSStorage() string {
	return `{"type": "RDS", "rdsConfiguration": {
		"resourceArn": "arn:aws:rds:us-east-1:111111111111:db:kb-db",
		"databaseName": "kb", "tableName": "chunks",
		"fieldMapping": {"primaryKeyField": "id", "vectorField": "embedding", "textField": "chunks", "metadataField": "metadata"}}}`
}

func TestBedrockAgentRequest_CreateKnowledgeBase_RefusesAnInvalidRDSStoreBeforeCreatingAnything(t *testing.T) {
	rds := func(edit func(string) string) string { return edit(validRDSStorage()) }
	replace := func(old, replacement string) func(string) string {
		return func(s string) string {
			require.Contains(t, s, old)
			return strings.Replace(s, old, replacement, 1)
		}
	}
	long := strings.Repeat("x", 64)
	cases := []struct {
		name    string
		storage string
		message string
	}{
		{"no rdsConfiguration", `{"type": "RDS"}`, "rdsConfiguration is required"},
		{"secret ARN", rds(replace(`"databaseName"`, `"credentialsSecretArn": "arn:aws:secretsmanager:us-east-1:111111111111:secret:s", "databaseName"`)), "Secrets Manager"},
		{"another region", rds(replace("rds:us-east-1", "rds:eu-west-1")), "region"},
		{"another account", rds(replace("111111111111:db", "222222222222:db")), "another account"},
		{"cluster ARN", rds(replace("111111111111:db:kb-db", "111111111111:cluster:kb-db")), "Aurora clusters"},
		{"snapshot ARN", rds(replace("111111111111:db:kb-db", "111111111111:snapshot:kb-snap")), "DB instance"},
		{"malformed ARN", rds(replace("arn:aws:rds:us-east-1:111111111111:db:kb-db", "kb-db")), "DB instance ARN"},
		{"no database", rds(replace(`"databaseName": "kb"`, `"databaseName": ""`)), "databaseName is required"},
		{"no table", rds(replace(`"tableName": "chunks"`, `"tableName": ""`)), "tableName is required"},
		{"long table", rds(replace(`"tableName": "chunks"`, `"tableName": "`+long+`"`)), "tableName is longer"},
		{"table with two dots", rds(replace(`"tableName": "chunks"`, `"tableName": "a.b.c"`)), "tableName"},
		{"no field mapping", `{"type": "RDS", "rdsConfiguration": {"resourceArn": "arn:aws:rds:us-east-1:111111111111:db:kb-db", "databaseName": "kb", "tableName": "chunks"}}`, "fieldMapping is required"},
		{"no vector field", rds(replace(`"vectorField": "embedding"`, `"vectorField": ""`)), "vectorField is required"},
		{"long text field", rds(replace(`"textField": "chunks"`, `"textField": "`+long+`"`)), "textField is longer"},
		{"two fields on one column", rds(replace(`"textField": "chunks"`, `"textField": "metadata"`)), "same column"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vector := &fakeBedrockAgentVectorService{}
			gw := newBedrockAgentRequestGateway(t, vector)

			req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/", createKnowledgeBaseBodyWithStorage(tc.storage))
			err := gw.BedrockAgent_Request(httptest.NewRecorder(), req)

			require.Error(t, err)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException), "got %v", err)
			assert.Contains(t, err.Error(), tc.message)
			assert.Nil(t, vector.createIndexReq, "a refused create must not create an index")
		})
	}
}

func TestBedrockAgentRequest_CreateKnowledgeBase_AcceptsAnRDSInstanceStoreOfTheCaller(t *testing.T) {
	for name, storage := range map[string]string{
		"schema-qualified table": validRDSStorage(),
		"bare table":             strings.Replace(validRDSStorage(), `"tableName": "chunks"`, `"tableName": "bedrock_integration.chunks"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			vector := &fakeBedrockAgentVectorService{}
			gw := newBedrockAgentRequestGateway(t, vector)

			req := bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/", createKnowledgeBaseBodyWithStorage(storage))
			w := httptest.NewRecorder()
			require.NoError(t, gw.BedrockAgent_Request(w, req))
			assert.Equal(t, http.StatusOK, w.Code)
			assert.NotNil(t, vector.createIndexReq)
		})
	}
}
