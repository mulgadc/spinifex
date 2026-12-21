// Drives the bedrock-agent and bedrock-agent-runtime routes over the real
// ingestion stack, which needs the in-package testGateway harness.
//
//test:in-package
package awsapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/bedrockagent"
	"github.com/aws/aws-sdk-go/service/bedrockagentruntime"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/internal/testkit"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	testpredastore "github.com/mulgadc/spinifex/tests/fixtures/predastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain drains the shared predastore fixture after the last test.
func TestMain(m *testing.M) {
	code := m.Run()
	testpredastore.Stop()
	os.Exit(code)
}

// memoryVectorBackend keeps rows in memory, and Query returns every row of
// the index, so a test can see all text that ingestion stored.
type memoryVectorBackend struct {
	mu   sync.Mutex
	rows map[string]map[string][]ochrevector.VectorRow // account/index -> source key -> rows
}

var _ ochrevector.VectorBackend = (*memoryVectorBackend)(nil)

func (b *memoryVectorBackend) Init(context.Context) error                  { return nil }
func (b *memoryVectorBackend) EnsureAccount(context.Context, string) error { return nil }
func (b *memoryVectorBackend) CreateIndex(context.Context, string, ochrevector.IndexSpec) error {
	return nil
}

func (b *memoryVectorBackend) IndexExists(context.Context, string, string) (bool, error) {
	return true, nil
}
func (b *memoryVectorBackend) DropIndex(context.Context, string, string) error { return nil }

func (b *memoryVectorBackend) RemoveDataSource(context.Context, string, string, string, int) (int, bool, error) {
	return 0, false, nil
}

func (b *memoryVectorBackend) ReplaceDocument(_ context.Context, accountID, indexID, _, sourceKey string, rows []ochrevector.VectorRow) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := accountID + "/" + indexID
	if b.rows[key] == nil {
		b.rows[key] = map[string][]ochrevector.VectorRow{}
	}
	b.rows[key][sourceKey] = rows
	return nil
}

func (b *memoryVectorBackend) Query(_ context.Context, accountID, indexID string, _ []float32, _ int, _ *ochrevector.Filter) ([]ochrevector.QueryResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []ochrevector.QueryResult
	for sourceKey, rows := range b.rows[accountID+"/"+indexID] {
		for _, row := range rows {
			out = append(out, ochrevector.QueryResult{Chunk: row.Chunk, SourceKey: sourceKey, Score: 1})
		}
	}
	return out, nil
}

type constantEmbedder struct{ dimension int }

func (e constantEmbedder) Embed(_ context.Context, _ string, inputs []string) ([][]float32, error) {
	out := make([][]float32, len(inputs))
	for i := range out {
		out[i] = make([]float32, e.dimension)
		out[i][0] = 1
	}
	return out, nil
}

// fixtureObjectStore opens the predastore fixture with its credentials, which
// can read every bucket, as the platform key in the daemon can.
func fixtureObjectStore(t *testing.T) *objectstore.S3ObjectStore {
	t.Helper()
	fx := testpredastore.Start(t)
	sess := session.Must(session.NewSession(&aws.Config{
		Region:           aws.String(fx.Region),
		Endpoint:         aws.String("https://" + fx.Host),
		Credentials:      credentials.NewStaticCredentials(fx.AccessKey, fx.SecretKey, ""),
		S3ForcePathStyle: aws.Bool(true),
		HTTPClient: &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}},
	}))
	return objectstore.NewS3ObjectStore(s3.New(sess))
}

// A tenant names a bucket of another account as its data source. Ingestion
// reads with the platform key, so the job must fail and Retrieve must not
// return the text of that bucket.
func TestBedrockAgentRequest_IngestionRefusesBucketOfAnotherAccount(t *testing.T) {
	ctx := context.Background()
	require.NotEqual(t, testpredastore.AccountID, bedrockAgentTestAccount)

	store := fixtureObjectStore(t)
	const bucket = "ochre-surface-other-account"
	const canary = "CANARY-OTHER-ACCOUNT confidential plan"
	require.NoError(t, store.EnsureBucket(ctx, bucket))
	_, err := store.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String("docs/plan.txt"), Body: strings.NewReader(canary),
	})
	require.NoError(t, err)

	_, _, js := testutil.StartTestJetStream(t)
	registry := ochrevector.NewRegistry(js)
	jobs := ochrevector.NewJobStore(js)
	backend := &memoryVectorBackend{rows: map[string]map[string][]ochrevector.VectorRow{}}
	embedder := constantEmbedder{dimension: 1024}
	ingest := ochrevector.NewIngestService(jobs, registry, backend, func(context.Context, string, string, string) (objectstore.ObjectStore, time.Time, error) {
		return store, time.Now().Add(time.Hour), nil
	}, embedder)
	gw := &testGateway{Deps: Deps{
		KB:          ochrevector.NewKBStore(js),
		DataSources: ochrevector.NewDataSourceStore(js),
		Vector:      ochrevector.NewVectorService(ochrevector.NewService(registry, backend), ingest, jobs, registry, backend, embedder, nil),

		CustomerStore:   &fakeCustomerStore{},
		StoreAuthorizer: allowEveryStoreAction,
	}, region: bedrockAgentTestRegion}

	kbID := createTestKnowledgeBase(t, gw)
	dsBody := `{"name": "other", "dataSourceConfiguration": {"type": "S3", "s3Configuration": {"bucketArn": "arn:aws:s3:::` + bucket + `", "inclusionPrefixes": ["docs/"]}}}`
	w := httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/"+kbID+"/datasources/", dsBody)))
	var dsOut bedrockagent.CreateDataSourceOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &dsOut))
	dsID := *dsOut.DataSource.DataSourceId

	w = httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, bedrockAgentRequestWithAccount(http.MethodPut, "/knowledgebases/"+kbID+"/datasources/"+dsID+"/ingestionjobs/", "")))
	var startOut bedrockagent.StartIngestionJobOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &startOut))
	jobID := *startOut.IngestionJob.IngestionJobId

	sweepErr := ingest.Sweep(ctx)

	w = httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgent_Request(w, bedrockAgentRequestWithAccount(http.MethodGet, "/knowledgebases/"+kbID+"/datasources/"+dsID+"/ingestionjobs/"+jobID, "")))
	var getOut bedrockagent.GetIngestionJobOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &getOut))

	retrieveBody := `{"retrievalQuery": {"text": "plan"}, "retrievalConfiguration": {"vectorSearchConfiguration": {"numberOfResults": 5}}}`
	w = httptest.NewRecorder()
	require.NoError(t, gw.BedrockAgentRuntime_Request(w, bedrockAgentRuntimeRequestWithAccount(http.MethodPost, "/knowledgebases/"+kbID+"/retrieve", retrieveBody)))
	var retrieveOut bedrockagentruntime.RetrieveOutput
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &retrieveOut))

	for _, result := range retrieveOut.RetrievalResults {
		assert.NotContains(t, aws.StringValue(result.Content.Text), canary, "Retrieve returned text of a bucket that another account owns")
	}
	assert.Equal(t, bedrockagent.IngestionJobStatusFailed, aws.StringValue(getOut.IngestionJob.Status))
	assert.ErrorContains(t, sweepErr, "AccessDenied")
}
