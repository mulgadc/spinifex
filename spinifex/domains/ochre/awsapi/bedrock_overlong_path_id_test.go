//test:in-package — drives the unexported per-service dispatchers.

package awsapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/service/bedrockagent"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ochre"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// overlongPathID makes a KV key whose NATS control line is longer than the
// server's 4,096-byte limit.
var overlongPathID = strings.Repeat("a", 4100)

// startDaemonJobService opens a second connection, as the daemon does, and
// serves DescribeJob and StopJob on it with the real job store.
func startDaemonJobService(t *testing.T, url string) (*nats.Conn, *ochrevector.JobStore) {
	t.Helper()
	daemonConn, err := natsmsg.ConnectNATS(url, "", "")
	require.NoError(t, err)
	t.Cleanup(daemonConn.Close)
	daemonJS, err := jetstream.New(daemonConn)
	require.NoError(t, err)
	jobs := ochrevector.NewJobStore(daemonJS)
	svc := ochrevector.NewVectorService(nil, ochrevector.NewIngestService(jobs, nil, nil, nil, nil), jobs, nil, nil, nil, nil)
	_, err = daemonConn.Subscribe(ochrevector.SubjectDescribeJob, func(msg *nats.Msg) {
		acct := natsmsg.AccountIDFromMsg(msg)
		natsmsg.ServeNATSRequestCtx(msg, func(c context.Context, in *ochrevector.DescribeJobRequest) (*ochrevector.DescribeJobResponse, error) {
			return svc.DescribeJob(c, in, acct)
		})
	})
	require.NoError(t, err)
	_, err = daemonConn.Subscribe(ochrevector.SubjectStopJob, func(msg *nats.Msg) {
		acct := natsmsg.AccountIDFromMsg(msg)
		natsmsg.ServeNATSRequestCtx(msg, func(c context.Context, in *ochrevector.StopJobRequest) (*ochrevector.StopJobResponse, error) {
			return svc.StopJob(c, in, acct)
		})
	})
	require.NoError(t, err)
	require.NoError(t, daemonConn.Flush())
	return daemonConn, jobs
}

// TestBedrockAgentRequest_OverlongIngestionJobIDKeepsDaemonConnected sends
// each job request, with a stored knowledge base and data source, through the
// gateway to a daemon connection. StopIngestionJob uses the Spinifex PUT route.
func TestBedrockAgentRequest_OverlongIngestionJobIDKeepsDaemonConnected(t *testing.T) {
	const account = bedrockAgentTestAccount
	for _, op := range []struct {
		name, method, suffix string
	}{
		{"GetIngestionJob", http.MethodGet, ""},
		{"StopIngestionJob", http.MethodPut, "/stop"},
	} {
		t.Run(op.name, func(t *testing.T) {
			ns, gwConn, gwJS := testutil.StartTestJetStream(t)
			daemonConn, jobs := startDaemonJobService(t, ns.ClientURL())
			gw := &testGateway{Deps: Deps{
				KB:          ochrevector.NewKBStore(gwJS),
				DataSources: ochrevector.NewDataSourceStore(gwJS),
				Vector:      ochrevector.NewNATSVectorService(gwConn),
			}, region: "us-east-1"}
			require.NoError(t, gw.KB.Create(t.Context(), account, ochrevector.KBRecord{
				ID: "kb-1", Name: "docs", Status: ochrevector.StateReady,
				EmbeddingModel: "dummy-embed", Dimension: 8, IndexID: "kb-1",
			}))
			w := httptest.NewRecorder()
			body := `{"name":"src","dataSourceConfiguration":{"type":"S3","s3Configuration":{"bucketArn":"arn:aws:s3:::bucket"}}}`
			require.NoError(t, gw.BedrockAgent_Request(w, requestForAccount(account, http.MethodPut, "/knowledgebases/kb-1/datasources/", body)))
			var created bedrockagent.CreateDataSourceOutput
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &created))
			dsID := *created.DataSource.DataSourceId
			jobsPath := "/knowledgebases/kb-1/datasources/" + dsID + "/ingestionjobs/"
			control := strings.Repeat("j", 63)
			require.NoError(t, jobs.Reserve(t.Context(), account, ochrevector.JobRecord{
				ID: control, AccountID: account, IndexID: "kb-1", DataSourceID: dsID, State: ochrevector.JobStateRunning,
			}))
			send := func(jobID string) error {
				return gw.BedrockAgent_Request(httptest.NewRecorder(), requestForAccount(account, op.method, jobsPath+jobID+op.suffix, ""))
			}

			assert.EqualError(t, send(overlongPathID), "ValidationException")
			require.Equal(t, nats.CONNECTED, daemonConn.Status(), "last error: %v", daemonConn.LastError())
			assert.EqualError(t, send(strings.Repeat("j", 64)), "ValidationException")

			// A stored job with a 63-byte ID is found through the daemon.
			require.NoError(t, send(control))
			require.Equal(t, nats.CONNECTED, daemonConn.Status(), "last error: %v", daemonConn.LastError())
		})
	}
}

// newOverlongIDGateway returns a gateway whose stores share one fresh
// connection, and that connection.
func newOverlongIDGateway(t *testing.T, vector ochrevector.VectorService) (*testGateway, *nats.Conn) {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	return &testGateway{Deps: Deps{
		Guardrails:  ochre.NewGuardrailStore(js, "us-east-1"),
		Provisioned: ochre.NewProvisionedStore(js, "us-east-1", nil),
		KB:          ochrevector.NewKBStore(js),
		DataSources: ochrevector.NewDataSourceStore(js),
		Vector:      vector,
		Access:      grantAllModels{},
	}, region: "us-east-1"}, nc
}

// TestOchreRequest_OverlongIDsKeepGatewayConnected sends each input that names
// a guardrail, provisioned throughput, knowledge base or data source with a
// 4,100-byte value, each on its own connection.
func TestOchreRequest_OverlongIDsKeepGatewayConnected(t *testing.T) {
	const account = bedrockAgentTestAccount
	long := overlongPathID
	const ragArn = "arn:aws:bedrock:us-east-1::foundation-model/meta.llama3-8b-instruct-v1:0"
	cases := []struct {
		name, service, method, path, body, want string
	}{
		{"GetGuardrail", ServiceName, http.MethodGet, "/guardrails/" + long, "", "ValidationException"},
		{"UpdateGuardrail", ServiceName, http.MethodPut, "/guardrails/" + long, `{"name":"g","blockedInputMessaging":"x","blockedOutputsMessaging":"y"}`, "ValidationException"},
		{"DeleteGuardrail", ServiceName, http.MethodDelete, "/guardrails/" + long, "", "ValidationException"},
		{"CreateGuardrailVersion", ServiceName, http.MethodPost, "/guardrails/" + long, "{}", "ValidationException"},
		{"ListGuardrails", ServiceName, http.MethodGet, "/guardrails?guardrailIdentifier=" + long, "", "ValidationException"},
		{"ApplyGuardrail", serviceRuntime, http.MethodPost, "/guardrail/" + long + "/version/DRAFT/apply", `{"source":"INPUT","content":[{"text":{"text":"hi"}}]}`, "ValidationException"},
		{"GetProvisionedModelThroughput", ServiceName, http.MethodGet, "/provisioned-model-throughput/" + long, "", "ValidationException"},
		{"UpdateProvisionedModelThroughput", ServiceName, http.MethodPatch, "/provisioned-model-throughput/" + long, `{"desiredProvisionedModelName":"n"}`, "ValidationException"},
		{"DeleteProvisionedModelThroughput", ServiceName, http.MethodDelete, "/provisioned-model-throughput/" + long, "", "ValidationException"},
		{"GetKnowledgeBase", serviceAgent, http.MethodGet, "/knowledgebases/" + long, "", "ValidationException"},
		{"DeleteKnowledgeBase", serviceAgent, http.MethodDelete, "/knowledgebases/" + long, "", "ValidationException"},
		{"CreateDataSource", serviceAgent, http.MethodPut, "/knowledgebases/" + long + "/datasources/", `{"name":"src","dataSourceConfiguration":{"type":"S3","s3Configuration":{"bucketArn":"arn:aws:s3:::b"}}}`, "ValidationException"},
		{"ListDataSources", serviceAgent, http.MethodPost, "/knowledgebases/" + long + "/datasources/", "{}", "ValidationException"},
		{"GetDataSource", serviceAgent, http.MethodGet, "/knowledgebases/kb-1/datasources/" + long, "", "ValidationException"},
		{"DeleteDataSource", serviceAgent, http.MethodDelete, "/knowledgebases/kb-1/datasources/" + long, "", "ValidationException"},
		{"StartIngestionJob", serviceAgent, http.MethodPut, "/knowledgebases/kb-1/datasources/" + long + "/ingestionjobs/", "", "ValidationException"},
		{"ListIngestionJobs", serviceAgent, http.MethodPost, "/knowledgebases/kb-1/datasources/" + long + "/ingestionjobs/", "{}", "ValidationException"},
		{"Retrieve", serviceAgentRuntime, http.MethodPost, "/knowledgebases/" + long + "/retrieve", `{"retrievalQuery":{"text":"q"}}`, "ResourceNotFoundException"},
		{"RetrieveAndGenerate", serviceAgentRuntime, http.MethodPost, "/retrieveAndGenerate",
			`{"input":{"text":"q"},"retrieveAndGenerateConfiguration":{"type":"KNOWLEDGE_BASE","knowledgeBaseConfiguration":{"knowledgeBaseId":"` + long + `","modelArn":"` + ragArn + `"}}}`, "ResourceNotFoundException"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vector := &fakeBedrockAgentVectorService{}
			gw, nc := newOverlongIDGateway(t, vector)
			err := gw.serve(tc.service, httptest.NewRecorder(), requestForAccount(account, tc.method, tc.path, tc.body))
			require.Equal(t, nats.CONNECTED, nc.Status(), "last error: %v", nc.LastError())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Nil(t, vector.stopJobReq, "a refused request does not reach the vector service")
		})
	}
}

// TestOchreRequest_IdentifierBounds checks each bound with literal lengths on
// one connection: no case here makes a key that NATS refuses.
func TestOchreRequest_IdentifierBounds(t *testing.T) {
	const account = bedrockAgentTestAccount
	gw, nc := newOverlongIDGateway(t, &fakeBedrockAgentVectorService{})
	send := func(service, method, path string) error {
		return gw.serve(service, httptest.NewRecorder(), requestForAccount(account, method, path, ""))
	}
	for _, path := range []string{"/guardrails/" + strings.Repeat("g", 2049), "/provisioned-model-throughput/" + strings.Repeat("p", 2049)} {
		assert.EqualError(t, send(ServiceName, http.MethodGet, path), "ValidationException", "%.40s", path)
	}
	for _, path := range []string{"/guardrails/" + strings.Repeat("g", 2048), "/provisioned-model-throughput/" + strings.Repeat("p", 2048)} {
		assert.ErrorContains(t, send(ServiceName, http.MethodGet, path), "ResourceNotFoundException", "%.40s", path)
	}
	for _, id := range []string{strings.Repeat("k", 64), "has%20space", "a.b"} {
		assert.EqualError(t, send(serviceAgent, http.MethodGet, "/knowledgebases/"+id), "ValidationException", id)
		assert.EqualError(t, send(serviceAgent, http.MethodGet, "/knowledgebases/kb-1/datasources/"+id), "ValidationException", id)
	}
	assert.ErrorContains(t, send(serviceAgent, http.MethodGet, "/knowledgebases/"+strings.Repeat("k", 63)), "ResourceNotFoundException")
	assert.ErrorContains(t, send(serviceAgent, http.MethodGet, "/knowledgebases/kb-1/datasources/"+strings.Repeat("d", 63)), "ResourceNotFoundException")
	require.Equal(t, nats.CONNECTED, nc.Status(), "last error: %v", nc.LastError())
}
