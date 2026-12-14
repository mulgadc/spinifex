//test:in-package — drives the unexported per-service dispatchers.

package awsapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ochre"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// overlongID is longer than the 2048 characters AWS accepts for a model
// identifier, and long enough that a KV key built from it exceeds
// the NATS server's 4096-byte control line.
var overlongID = strings.Repeat("a", 3500)

// usageKeyCount reports how many usage counters the metering consumer has
// written.
func usageKeyCount(ctx context.Context, js jetstream.JetStream) int {
	kv, err := js.KeyValue(ctx, "bedrock-usage")
	if err != nil {
		return 0
	}
	keys, err := kv.Keys(ctx)
	if err != nil {
		return 0
	}
	return len(keys)
}

func TestBedrockRuntimeRequest_OverlongModelIDKeepsNATSConnected(t *testing.T) {
	const account = "111111111111"
	const body = `{"messages":[{"role":"user","content":[{"text":"hello"}]}]}`
	_, nc, js := testutil.StartTestJetStream(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	logging := ochre.NewLoggingConfigStore(js)
	_, err := ochre.EnsureInvocationStream(ctx, js)
	require.NoError(t, err)
	queue, err := ochre.EnsureUsageConsumer(ctx, js)
	require.NoError(t, err)
	go ochre.NewUsageConsumer(ochre.NewUsageStore(js), ochre.NewPriceStore(js)).Run(ctx, queue)
	gw := &testGateway{Deps: Deps{
		Access:   ochre.NewModelAccessStore(js),
		Recorder: ochre.NewStreamRecorder(js, logging),
		Logging:  logging,
	}, region: "ap-southeast-2"}

	for _, modelID := range []string{overlongID, strings.Repeat("b", 2049)} {
		for _, suffix := range []string{"converse", "invoke", "converse-stream", "invoke-with-response-stream"} {
			err := gw.BedrockRuntime_Request(httptest.NewRecorder(), requestForAccount(account, http.MethodPost, "/model/"+modelID+"/"+suffix, body))
			assert.EqualError(t, err, "ValidationException", "%s with a %d-byte model ID", suffix, len(modelID))
		}
	}

	// The control request, at the bound, is recorded after the ones above, so
	// once its counter exists the consumer has seen every earlier record.
	err = gw.BedrockRuntime_Request(httptest.NewRecorder(), requestForAccount(account, http.MethodPost, "/model/"+strings.Repeat("c", 2048)+"/converse", body))
	require.EqualError(t, err, "ResourceNotFoundException")
	require.Eventually(t, func() bool {
		return nc.Status() != nats.CONNECTED || usageKeyCount(ctx, js) > 0
	}, 15*time.Second, 25*time.Millisecond)
	require.Equal(t, nats.CONNECTED, nc.Status(), "last error: %v", nc.LastError())
	require.Equal(t, 1, usageKeyCount(ctx, js), "only the control request is metered")

	stream, err := js.Stream(ctx, ochre.InvocationStreamName)
	require.NoError(t, err)
	info, err := stream.Info(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, info.State.Msgs, "refused requests publish no invocation record")
}

// quotaSpy fails the test when a quota check runs.
type quotaSpy struct{ t *testing.T }

func (q quotaSpy) CheckBedrockRPM(string) error {
	q.t.Error("RPM quota checked for a request refused at validation")
	return nil
}

func (q quotaSpy) CheckBedrockTokens(context.Context, string) error {
	q.t.Error("token quota checked for a request refused at validation")
	return nil
}

func TestBedrockAgentRuntimeRequest_RetrieveAndGenerate_OverlongModelArnReturnsValidationException(t *testing.T) {
	const prefix = "arn:aws:bedrock:us-east-1::foundation-model/"
	for _, modelArn := range []string{prefix + overlongID, prefix + strings.Repeat("a", 2049-len(prefix))} {
		require.EqualError(t, retrieveAndGenerateWithModelArn(t, modelArn), "ValidationException", "%d-byte modelArn", len(modelArn))
	}
}

// retrieveAndGenerateWithModelArn sends RetrieveAndGenerate against a ready
// knowledge base, failing the test if a quota check runs.
func retrieveAndGenerateWithModelArn(t *testing.T, modelArn string) error {
	t.Helper()
	ts := newVLLMStub(t)
	vector := &fakeBedrockAgentVectorService{queryResp: ochrevector.QueryResponse{
		Results: []ochrevector.QueryResult{{Chunk: "the dragon lives in a cave", SourceKey: "docs/a.txt", Score: 0.9}},
	}}
	gw := newBedrockAgentRuntimeRequestGateway(t, vector, ts.URL)
	gw.Quota = quotaSpy{t}
	newTestKnowledgeBaseRecord(t, gw, "kb-1", "idx-1")

	body := `{
		"input": {"text": "where does the dragon live?"},
		"retrieveAndGenerateConfiguration": {
			"type": "KNOWLEDGE_BASE",
			"knowledgeBaseConfiguration": {
				"knowledgeBaseId": "kb-1",
				"modelArn": "` + modelArn + `"
			}
		}
	}`
	req := bedrockAgentRuntimeRequestWithAccount(http.MethodPost, "/retrieveAndGenerate", body)
	return gw.BedrockAgentRuntime_Request(httptest.NewRecorder(), req)
}
