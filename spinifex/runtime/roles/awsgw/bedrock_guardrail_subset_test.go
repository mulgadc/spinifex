package awsgw_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/ochre"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const guardrailMessaging = `"blockedInputMessaging":"Blocked input.","blockedOutputsMessaging":"Blocked output."`

// createGuardrailVia signs a CreateGuardrail request and returns the outcome and the new guardrail ID.
func createGuardrailVia(t *testing.T, app http.Handler, body string) (bedrockOutcome, string) {
	t.Helper()
	got := probeBedrock(t, app, signBedrockRequest(t, "bedrock", "POST", "/guardrails", []byte(body)))
	var out struct {
		GuardrailID string `json:"guardrailId"`
	}
	if got.Status == http.StatusOK {
		require.NoError(t, json.Unmarshal([]byte(got.Body), &out), got.Body)
	}
	return got, out.GuardrailID
}

// recordingBackend serves a fixed chat completion and keeps each request body it receives.
type recordingBackend struct {
	mu     sync.Mutex
	bodies []string
}

func (b *recordingBackend) received() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.bodies...)
}

func (b *recordingBackend) serve(t *testing.T) func(*bedrockPipelineEnv) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.bodies = append(b.bodies, string(raw))
		b.mu.Unlock()
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(raw, &req)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"text":"ok","finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1}}` + "\n\ndata: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"},"text":"ok","finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)
	return func(e *bedrockPipelineEnv) {
		e.Deps.Endpoints = ochre.NewStaticEndpointResolver(map[string]string{bedrockPipelineLlamaModel: srv.URL})
	}
}

func converseWithGuardrail(t *testing.T, app http.Handler, guardrailID, text string) bedrockOutcome {
	t.Helper()
	body := `{"messages":[{"role":"user","content":[{"text":` + mustJSONString(t, text) + `}]}],` +
		`"guardrailConfig":{"guardrailIdentifier":"` + guardrailID + `","guardrailVersion":"DRAFT"}}`
	return probeBedrock(t, app, signBedrockRequest(t, "bedrock", "POST", bedrockPipelineModelPath+"/converse", []byte(body)))
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	require.NoError(t, err)
	return string(b)
}

// A content filter is never evaluated, so creating one must fail instead of reporting a READY guardrail.
func TestBedrockGuardrail_CreateRejectsContentFilter(t *testing.T) {
	app := bedrockPipelineApp(t, nil, allowBedrock())

	control, _ := createGuardrailVia(t, app, `{"name":"supported",`+guardrailMessaging+`,`+
		`"wordPolicyConfig":{"wordsConfig":[{"text":"forbiddenword"}]},`+
		`"sensitiveInformationPolicyConfig":{"piiEntitiesConfig":[{"type":"EMAIL","action":"ANONYMIZE"}]}}`)
	require.Equal(t, http.StatusOK, control.Status, control.Body)

	got, _ := createGuardrailVia(t, app, `{"name":"content",`+guardrailMessaging+`,`+
		`"contentPolicyConfig":{"filtersConfig":[{"type":"VIOLENCE","inputStrength":"HIGH","outputStrength":"HIGH"}]}}`)
	assert.Equal(t, http.StatusBadRequest, got.Status, got.Body)
	assert.Equal(t, "ValidationException", got.Type, got.Body)
}

// An input match for an ANONYMIZE entity must reach the model masked, while a BLOCK word keeps the model uncalled.
func TestBedrockGuardrail_ConverseMasksAnonymizedInput(t *testing.T) {
	backend := &recordingBackend{}
	app := bedrockPipelineApp(t, backend.serve(t), allowBedrock())
	created, id := createGuardrailVia(t, app, `{"name":"pii",`+guardrailMessaging+`,`+
		`"wordPolicyConfig":{"wordsConfig":[{"text":"forbiddenword"}]},`+
		`"sensitiveInformationPolicyConfig":{"piiEntitiesConfig":[{"type":"EMAIL","action":"ANONYMIZE"}]}}`)
	require.Equal(t, http.StatusOK, created.Status, created.Body)

	blocked := converseWithGuardrail(t, app, id, "please say forbiddenword")
	require.Equal(t, http.StatusOK, blocked.Status, blocked.Body)
	assert.Contains(t, blocked.Body, "Blocked input.")
	require.Empty(t, backend.received(), "a blocked input must not reach the model")

	got := converseWithGuardrail(t, app, id, "Write to alice@example.com today.")
	require.Equal(t, http.StatusOK, got.Status, got.Body)
	sent := backend.received()
	require.Len(t, sent, 1)
	assert.NotContains(t, sent[0], "alice@example.com", "the model received the unmasked address")
	assert.Contains(t, sent[0], "{EMAIL}", "the model request has no {EMAIL} mask")
}

// Every other INPUT path must also send the model the masked text and keep the request's other fields.
func TestBedrockGuardrail_InputPathsMaskAnonymizedInput(t *testing.T) {
	cases := []struct {
		name, op, body string
		kept           string
	}{
		{"ConverseStream", "/converse-stream",
			`{"messages":[{"role":"user","content":[{"text":"Write to alice@example.com today."}]}],"inferenceConfig":{"maxTokens":17}`, `17`},
		{"InvokeModel", "/invoke", `{"prompt":"Write to alice@example.com today.","max_gen_len":17`, `17`},
		{"InvokeModelWithResponseStream", "/invoke-with-response-stream", `{"prompt":"Write to alice@example.com today.","max_gen_len":17`, `17`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &recordingBackend{}
			app := bedrockPipelineApp(t, backend.serve(t), allowBedrock())
			created, id := createGuardrailVia(t, app, `{"name":"pii",`+guardrailMessaging+`,`+
				`"sensitiveInformationPolicyConfig":{"piiEntitiesConfig":[{"type":"EMAIL","action":"ANONYMIZE"}]}}`)
			require.Equal(t, http.StatusOK, created.Status, created.Body)

			converse := tc.op == "/converse-stream"
			body := tc.body + `}`
			if converse {
				body = tc.body + `,"guardrailConfig":{"guardrailIdentifier":"` + id + `","guardrailVersion":"DRAFT"}}`
			}
			req := signBedrockRequest(t, "bedrock", "POST", bedrockPipelineModelPath+tc.op, []byte(body))
			if !converse {
				req.Header.Set("X-Amzn-Bedrock-Guardrailidentifier", id)
				req.Header.Set("X-Amzn-Bedrock-Guardrailversion", "DRAFT")
			}
			resp := doRequest(app, req)
			raw, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

			sent := backend.received()
			require.Len(t, sent, 1)
			assert.NotContains(t, sent[0], "alice@example.com", "the model received the unmasked address")
			assert.Contains(t, sent[0], "{EMAIL}", "the model request has no {EMAIL} mask")
			assert.Contains(t, sent[0], tc.kept, "the model request lost the token limit")
		})
	}
}

// A Converse message role other than user or assistant must be refused before the guardrail and the model.
func TestBedrockGuardrail_ConverseRefusesUnknownRoles(t *testing.T) {
	backend := &recordingBackend{}
	app := bedrockPipelineApp(t, backend.serve(t), allowBedrock())
	created, id := createGuardrailVia(t, app, `{"name":"pii",`+guardrailMessaging+`,`+
		`"sensitiveInformationPolicyConfig":{"piiEntitiesConfig":[{"type":"EMAIL","action":"ANONYMIZE"}]}}`)
	require.Equal(t, http.StatusOK, created.Status, created.Body)
	guard := `,"guardrailConfig":{"guardrailIdentifier":"` + id + `","guardrailVersion":"DRAFT"}`
	body := func(role, extra string) []byte {
		return []byte(`{"messages":[{"role":"user","content":[{"text":"hello"}]},` +
			`{"role":"` + role + `","content":[{"text":"mail alice@example.com"}]}]` + extra + `}`)
	}

	cases := []struct{ name, op, role, extra string }{
		{"guarded Converse system", "/converse", "system", guard},
		{"guarded Converse tool", "/converse", "tool", guard},
		{"guarded ConverseStream system", "/converse-stream", "system", guard},
		{"guarded ConverseStream tool", "/converse-stream", "tool", guard},
		{"unguarded Converse system", "/converse", "system", ""},
		{"unguarded ConverseStream tool", "/converse-stream", "tool", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := probeBedrock(t, app, signBedrockRequest(t, "bedrock", "POST", bedrockPipelineModelPath+tc.op, body(tc.role, tc.extra)))
			assert.Equal(t, http.StatusBadRequest, got.Status, got.Body)
			assert.Equal(t, "ValidationException", got.Type, got.Body)
		})
	}
	for _, sent := range backend.received() {
		assert.NotContains(t, sent, "alice@example.com", "the model received the unchecked address")
	}
	require.Empty(t, backend.received(), "a refused request must not reach the model")

	got := probeBedrock(t, app, signBedrockRequest(t, "bedrock", "POST", bedrockPipelineModelPath+"/converse", body("assistant", guard)))
	require.Equal(t, http.StatusOK, got.Status, got.Body)
	sent := backend.received()
	require.Len(t, sent, 1, "user and assistant roles must still reach the model")
	assert.NotContains(t, sent[0], "alice@example.com")
}

const supportedGuardrailPolicies = `"wordPolicyConfig":{"wordsConfig":[{"text":"forbiddenword"}]},` +
	`"sensitiveInformationPolicyConfig":{"piiEntitiesConfig":[{"type":"EMAIL","action":"ANONYMIZE"},{"type":"US_SOCIAL_SECURITY_NUMBER","action":"BLOCK"}],` +
	`"regexesConfig":[{"name":"account","pattern":"\\d{12}","action":"BLOCK"}]},` +
	`"topicPolicyConfig":{"topicsConfig":[{"name":"competitors","definition":"competitor products","type":"DENY"}]}`

// Members the SDK input shape lacks must be refused, not dropped, at any depth.
func TestBedrockGuardrail_CreateRejectsUnsupportedRawFields(t *testing.T) {
	app := bedrockPipelineApp(t, nil, allowBedrock())

	control, _ := createGuardrailVia(t, app, `{"name":"supported",`+guardrailMessaging+`,`+supportedGuardrailPolicies+`}`)
	require.Equal(t, http.StatusOK, control.Status, control.Body)

	cases := map[string]string{
		"nested PII inputAction":      `"sensitiveInformationPolicyConfig":{"piiEntitiesConfig":[{"type":"EMAIL","action":"BLOCK","inputAction":"NONE"}]}`,
		"nested word inputAction":     `"wordPolicyConfig":{"wordsConfig":[{"text":"forbiddenword","inputAction":"NONE"}]}`,
		"top-level crossRegionConfig": `"crossRegionConfig":{"guardrailProfileIdentifier":"profile"}`,
		"top-level KMS key":           `"kmsKeyId":"arn:aws:kms:us-east-1:123456789012:key/abc"`,
		"top-level tags":              `"tags":[{"key":"team","value":"ml"}]`,
	}
	for name, policy := range cases {
		t.Run(name, func(t *testing.T) {
			got, _ := createGuardrailVia(t, app, `{"name":"bad",`+guardrailMessaging+`,`+policy+`}`)
			assert.Equal(t, http.StatusBadRequest, got.Status, got.Body)
			assert.Equal(t, "ValidationException", got.Type, got.Body)
		})
	}
}

// A refused update must leave the stored draft as it was, while a supported update still applies.
func TestBedrockGuardrail_RejectedUpdateLeavesDraftUnchanged(t *testing.T) {
	app := bedrockPipelineApp(t, nil, allowBedrock())
	created, id := createGuardrailVia(t, app, `{"name":"keep",`+guardrailMessaging+`,`+supportedGuardrailPolicies+`}`)
	require.Equal(t, http.StatusOK, created.Status, created.Body)
	get := func() bedrockOutcome {
		return probeBedrock(t, app, signBedrockRequest(t, "bedrock", "GET", "/guardrails/"+id, nil))
	}
	put := func(body string) bedrockOutcome {
		return probeBedrock(t, app, signBedrockRequest(t, "bedrock", "PUT", "/guardrails/"+id, []byte(body)))
	}
	before := get()
	require.Equal(t, http.StatusOK, before.Status, before.Body)
	assert.Contains(t, before.Body, `"status":"READY"`)

	for name, body := range map[string]string{
		"content filter": `{"name":"changed",` + guardrailMessaging + `,` +
			`"contentPolicyConfig":{"filtersConfig":[{"type":"VIOLENCE","inputStrength":"HIGH","outputStrength":"HIGH"}]}}`,
		"nested regex outputAction": `{"name":"changed",` + guardrailMessaging + `,` +
			`"sensitiveInformationPolicyConfig":{"regexesConfig":[{"name":"r","pattern":"x","action":"BLOCK","outputAction":"NONE"}]}}`,
		"invalid regex": `{"name":"changed",` + guardrailMessaging + `,` +
			`"sensitiveInformationPolicyConfig":{"regexesConfig":[{"name":"r","pattern":"(x","action":"BLOCK"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			got := put(body)
			assert.Equal(t, http.StatusBadRequest, got.Status, got.Body)
			assert.Equal(t, "ValidationException", got.Type, got.Body)
			assert.Equal(t, before.Body, get().Body, "the draft changed after a refused update")
		})
	}

	ok := put(`{"name":"changed",` + guardrailMessaging + `,"wordPolicyConfig":{"wordsConfig":[{"text":"otherword"}]}}`)
	require.Equal(t, http.StatusOK, ok.Status, ok.Body)
	after := get()
	assert.Contains(t, after.Body, `"otherword"`)
	assert.Contains(t, after.Body, `"status":"READY"`)
}

// A null list entry or data after the JSON object must return ValidationException, never a panic or a silent accept.
func TestBedrockGuardrail_RejectsNullEntriesAndTrailingData(t *testing.T) {
	app := bedrockPipelineApp(t, nil, allowBedrock())
	created, id := createGuardrailVia(t, app, `{"name":"keep",`+guardrailMessaging+`,`+supportedGuardrailPolicies+`}`)
	require.Equal(t, http.StatusOK, created.Status, created.Body)
	draft := func() string {
		return probeBedrock(t, app, signBedrockRequest(t, "bedrock", "GET", "/guardrails/"+id, nil)).Body
	}
	before := draft()

	valid := `{"name":"bad",` + guardrailMessaging + `}`
	cases := map[string]string{
		"null PII entity": `{"name":"bad",` + guardrailMessaging + `,"sensitiveInformationPolicyConfig":{"piiEntitiesConfig":[null]}}`,
		"null regex":      `{"name":"bad",` + guardrailMessaging + `,"sensitiveInformationPolicyConfig":{"regexesConfig":[null]}}`,
		"null word":       `{"name":"bad",` + guardrailMessaging + `,"wordPolicyConfig":{"wordsConfig":[null]}}`,
		"null topic":      `{"name":"bad",` + guardrailMessaging + `,"topicPolicyConfig":{"topicsConfig":[null]}}`,
		"stray brace":     valid + `}`,
		"stray bracket":   valid + `]`,
		"second object":   valid + `{}`,
		"trailing text":   valid + ` x`,
		"trailing number": valid + ` 1`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			got, _ := createGuardrailVia(t, app, body)
			assert.Equal(t, http.StatusBadRequest, got.Status, got.Body)
			assert.Equal(t, "ValidationException", got.Type, got.Body)

			upd := probeBedrock(t, app, signBedrockRequest(t, "bedrock", "PUT", "/guardrails/"+id, []byte(body)))
			assert.Equal(t, http.StatusBadRequest, upd.Status, upd.Body)
			assert.Equal(t, "ValidationException", upd.Type, upd.Body)
			assert.Equal(t, before, draft(), "the draft changed after a refused update")
		})
	}

	trailingSpace, _ := createGuardrailVia(t, app, valid+" \n")
	assert.Equal(t, http.StatusOK, trailingSpace.Status, trailingSpace.Body)
}

// ApplyGuardrail reports a mask and a block as interventions, and a clean pass as NONE with an empty outputs list.
func TestBedrockGuardrail_ApplyGuardrailReportsEachOutcome(t *testing.T) {
	app := bedrockPipelineApp(t, nil, allowBedrock())
	created, id := createGuardrailVia(t, app, `{"name":"apply",`+guardrailMessaging+`,`+
		`"wordPolicyConfig":{"wordsConfig":[{"text":"forbiddenword"}]},`+
		`"sensitiveInformationPolicyConfig":{"piiEntitiesConfig":[{"type":"EMAIL","action":"ANONYMIZE"}]}}`)
	require.Equal(t, http.StatusOK, created.Status, created.Body)

	cases := []struct {
		name, source, text, action string
		outputs                    []string
	}{
		{"masked", "INPUT", "Write to alice@example.com today.", "GUARDRAIL_INTERVENED", []string{"Write to {EMAIL} today."}},
		{"blocked input", "INPUT", "please say forbiddenword", "GUARDRAIL_INTERVENED", []string{"Blocked input."}},
		{"blocked output", "OUTPUT", "please say forbiddenword", "GUARDRAIL_INTERVENED", []string{"Blocked output."}},
		{"clean", "INPUT", "a plain request", "NONE", []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"source":"` + tc.source + `","content":[{"text":{"text":` + mustJSONString(t, tc.text) + `}}]}`
			got := probeBedrock(t, app, signBedrockRequest(t, "bedrock", "POST", "/guardrail/"+id+"/version/DRAFT/apply", []byte(body)))
			require.Equal(t, http.StatusOK, got.Status, got.Body)

			var out struct {
				Action  string `json:"action"`
				Outputs *[]struct {
					Text string `json:"text"`
				} `json:"outputs"`
			}
			require.NoError(t, json.Unmarshal([]byte(got.Body), &out), got.Body)
			assert.Equal(t, tc.action, out.Action, got.Body)
			require.NotNil(t, out.Outputs, "outputs must be present: %s", got.Body)
			texts := []string{}
			for _, o := range *out.Outputs {
				texts = append(texts, o.Text)
			}
			assert.Equal(t, tc.outputs, texts, got.Body)
		})
	}
}

// ApplyGuardrail refuses a content block it cannot check, such as an image, instead of reporting it as clean.
func TestBedrockGuardrail_ApplyGuardrailRefusesUncheckedBlocks(t *testing.T) {
	app := bedrockPipelineApp(t, nil, allowBedrock())
	created, id := createGuardrailVia(t, app, `{"name":"apply-image",`+guardrailMessaging+`,`+
		`"sensitiveInformationPolicyConfig":{"piiEntitiesConfig":[{"type":"EMAIL","action":"ANONYMIZE"}]}}`)
	require.Equal(t, http.StatusOK, created.Status, created.Body)

	image := `{"image":{"format":"png","source":{"bytes":"AA=="}}}`
	cases := map[string]string{
		"image only":     `{"source":"INPUT","content":[` + image + `]}`,
		"text and image": `{"source":"INPUT","content":[{"text":{"text":"a plain request"}},` + image + `]}`,
		"empty block":    `{"source":"INPUT","content":[{}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			got := probeBedrock(t, app, signBedrockRequest(t, "bedrock", "POST", "/guardrail/"+id+"/version/DRAFT/apply", []byte(body)))
			assert.Equal(t, http.StatusBadRequest, got.Status, got.Body)
			assert.Equal(t, "ValidationException", got.Type, got.Body)
		})
	}
}

// Guarded Converse and ConverseStream mask assistant history before the model sees it,
// and refuse guardContent selectors without calling the model.
func TestBedrockGuardrail_ConverseGuardsHistoryAndRefusesSelectors(t *testing.T) {
	const history = `{"role":"user","content":[{"text":"hello"}]},` +
		`{"role":"assistant","content":[{"text":"mail carol@example.com"}]},` +
		`{"role":"user","content":[{"text":"thanks"}]}`
	const selector = `{"role":"user","content":[{"guardContent":{"text":{"text":"check this"}}}]}`

	for _, op := range []string{"/converse", "/converse-stream"} {
		t.Run(op, func(t *testing.T) {
			backend := &recordingBackend{}
			app := bedrockPipelineApp(t, backend.serve(t), allowBedrock())
			created, id := createGuardrailVia(t, app, `{"name":"history",`+guardrailMessaging+`,`+
				`"sensitiveInformationPolicyConfig":{"piiEntitiesConfig":[{"type":"EMAIL","action":"ANONYMIZE"}]}}`)
			require.Equal(t, http.StatusOK, created.Status, created.Body)
			guard := `,"guardrailConfig":{"guardrailIdentifier":"` + id + `","guardrailVersion":"DRAFT"}`
			send := func(messages, extra string) bedrockOutcome {
				body := `{"messages":[` + messages + `],"inferenceConfig":{"maxTokens":17}` + extra + `}`
				return probeBedrock(t, app, signBedrockRequest(t, "bedrock", "POST", bedrockPipelineModelPath+op, []byte(body)))
			}

			refused := send(selector, guard)
			assert.Equal(t, http.StatusBadRequest, refused.Status, refused.Body)
			assert.Equal(t, "ValidationException", refused.Type, refused.Body)
			assert.Contains(t, refused.Body, "guardContent", "the error names the unsupported setting")
			refused = send(`{"role":"user","content":[{"text":"hi"}]}`, `,"system":[{"guardContent":{"text":{"text":"sys"}}}]`+guard)
			assert.Equal(t, http.StatusBadRequest, refused.Status, refused.Body)
			require.Empty(t, backend.received(), "a refused selector must not reach the model")

			got := send(history, guard)
			require.Equal(t, http.StatusOK, got.Status, got.Body)
			sent := backend.received()
			require.Len(t, sent, 1)
			assert.NotContains(t, sent[0], "carol@example.com", "the model received unmasked assistant history")
			assert.Contains(t, sent[0], "{EMAIL}")
			assert.Contains(t, sent[0], "thanks")
			assert.Contains(t, sent[0], `"max_tokens":17`, "fields outside the checked text are kept")

			got = send(history, "")
			require.Equal(t, http.StatusOK, got.Status, got.Body)
			sent = backend.received()
			require.Len(t, sent, 2)
			assert.Contains(t, sent[1], "carol@example.com", "an unguarded request is unchanged")
		})
	}
}
