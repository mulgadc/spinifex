//test:in-package — drives the unexported per-service dispatchers.

package awsapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

// serveFn is one of the testGateway per-service entry points.
type serveFn func(http.ResponseWriter, *http.Request) error

// TestBedrockAgentRequest_OverlongIngestionJobIDKeepsDaemonConnected sends the
// job lookups through the gateway to a daemon connection that serves them with
// the real job store, as the daemon does.
func TestBedrockAgentRequest_OverlongIngestionJobIDKeepsDaemonConnected(t *testing.T) {
	const account = bedrockAgentTestAccount
	ns, gwConn, gwJS := testutil.StartTestJetStream(t)

	daemonConn, err := natsmsg.ConnectNATS(ns.ClientURL(), "", "")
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
	jobsPath := "/knowledgebases/kb-1/datasources/" + *created.DataSource.DataSourceId + "/ingestionjobs/"

	send := func(method, path string) error {
		req := requestForAccount(account, method, path, "")
		ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
		defer cancel()
		return gw.BedrockAgent_Request(httptest.NewRecorder(), req.WithContext(ctx))
	}
	for _, jobID := range []string{overlongPathID, strings.Repeat("j", 64)} {
		assert.EqualError(t, send(http.MethodGet, jobsPath+jobID), "ValidationException", "GetIngestionJob, %d-byte job ID", len(jobID))
		assert.EqualError(t, send(http.MethodPut, jobsPath+jobID+"/stop"), "ValidationException", "StopIngestionJob, %d-byte job ID", len(jobID))
	}
	require.Equal(t, nats.CONNECTED, daemonConn.Status(), "last error: %v", daemonConn.LastError())

	// A 63-byte job ID reaches the daemon's job store and is not found.
	control := strings.Repeat("j", 63)
	require.EqualError(t, send(http.MethodGet, jobsPath+control), "ResourceNotFoundException")
	require.EqualError(t, send(http.MethodPut, jobsPath+control+"/stop"), "ResourceNotFoundException")
	require.Equal(t, nats.CONNECTED, daemonConn.Status(), "last error: %v", daemonConn.LastError())
}

// TestOchreRequest_MalformedPathIDsKeepGatewayConnected sends each path
// identifier on the bedrock, bedrock-agent and bedrock-agent-runtime routes
// with a value outside its bound, on one gateway connection.
func TestOchreRequest_MalformedPathIDsKeepGatewayConnected(t *testing.T) {
	const account = bedrockAgentTestAccount
	_, nc, js := testutil.StartTestJetStream(t)
	vector := &fakeBedrockAgentVectorService{}
	gw := &testGateway{Deps: Deps{
		Guardrails:  ochre.NewGuardrailStore(js, "us-east-1"),
		Provisioned: ochre.NewProvisionedStore(js, "us-east-1", nil),
		KB:          ochrevector.NewKBStore(js),
		DataSources: ochrevector.NewDataSourceStore(js),
		Vector:      vector,
	}, region: "us-east-1"}

	bedrockID := strings.Repeat("b", 2049)
	agentIDs := []string{overlongPathID, strings.Repeat("k", 64), "has space", "a.b"}
	type call struct {
		serve        serveFn
		method, path string
	}
	var calls []call
	for _, id := range []string{overlongPathID, bedrockID} {
		calls = append(calls,
			call{gw.Bedrock_Request, http.MethodGet, "/foundation-models/" + id},
			call{gw.Bedrock_Request, http.MethodGet, "/provisioned-model-throughput/" + id},
			call{gw.Bedrock_Request, http.MethodPatch, "/provisioned-model-throughput/" + id},
			call{gw.Bedrock_Request, http.MethodDelete, "/provisioned-model-throughput/" + id},
			call{gw.Bedrock_Request, http.MethodGet, "/guardrails/" + id},
			call{gw.Bedrock_Request, http.MethodPut, "/guardrails/" + id},
			call{gw.Bedrock_Request, http.MethodDelete, "/guardrails/" + id},
			call{gw.Bedrock_Request, http.MethodPost, "/guardrails/" + id},
		)
	}
	for _, id := range agentIDs {
		id = strings.ReplaceAll(id, " ", "%20")
		calls = append(calls,
			call{gw.BedrockAgent_Request, http.MethodGet, "/knowledgebases/" + id},
			call{gw.BedrockAgent_Request, http.MethodDelete, "/knowledgebases/" + id},
			call{gw.BedrockAgent_Request, http.MethodPut, "/knowledgebases/" + id + "/datasources/"},
			call{gw.BedrockAgent_Request, http.MethodPost, "/knowledgebases/" + id + "/datasources/"},
			call{gw.BedrockAgent_Request, http.MethodGet, "/knowledgebases/kb-1/datasources/" + id},
			call{gw.BedrockAgent_Request, http.MethodDelete, "/knowledgebases/kb-1/datasources/" + id},
			call{gw.BedrockAgent_Request, http.MethodPut, "/knowledgebases/kb-1/datasources/" + id + "/ingestionjobs/"},
			call{gw.BedrockAgent_Request, http.MethodPost, "/knowledgebases/kb-1/datasources/" + id + "/ingestionjobs/"},
			call{gw.BedrockAgent_Request, http.MethodGet, "/knowledgebases/" + id + "/datasources/ds-1/ingestionjobs/job-1"},
			call{gw.BedrockAgent_Request, http.MethodGet, "/knowledgebases/kb-1/datasources/ds-1/ingestionjobs/" + id},
			call{gw.BedrockAgent_Request, http.MethodPut, "/knowledgebases/kb-1/datasources/ds-1/ingestionjobs/" + id + "/stop"},
			call{gw.BedrockAgentRuntime_Request, http.MethodPost, "/knowledgebases/" + id + "/retrieve"},
		)
	}
	for _, c := range calls {
		err := c.serve(httptest.NewRecorder(), requestForAccount(account, c.method, c.path, "{}"))
		assert.EqualError(t, err, "ValidationException", "%s %.80s", c.method, c.path)
	}
	require.Equal(t, nats.CONNECTED, nc.Status(), "last error: %v", nc.LastError())
	assert.Nil(t, vector.stopJobReq, "a refused request does not reach the vector service")

	// IDs at the bound reach the stores and are not found.
	for _, c := range []call{
		{gw.Bedrock_Request, http.MethodGet, "/guardrails/" + strings.Repeat("g", 2048)},
		{gw.Bedrock_Request, http.MethodGet, "/provisioned-model-throughput/" + strings.Repeat("p", 2048)},
		{gw.BedrockAgent_Request, http.MethodGet, "/knowledgebases/" + strings.Repeat("k", 63)},
		{gw.BedrockAgent_Request, http.MethodGet, "/knowledgebases/kb-1/datasources/" + strings.Repeat("d", 63)},
	} {
		err := c.serve(httptest.NewRecorder(), requestForAccount(account, c.method, c.path, ""))
		assert.ErrorContains(t, err, "ResourceNotFoundException", "%s %.80s", c.method, c.path)
	}
	require.Equal(t, nats.CONNECTED, nc.Status(), "last error: %v", nc.LastError())
}
