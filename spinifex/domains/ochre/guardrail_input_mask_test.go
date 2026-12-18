package ochre

import (
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/bedrockruntime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetInvokePromptTexts_LlamaKeepsUnmodelledFields(t *testing.T) {
	body := []byte(`{"prompt":"mail alice@example.com","max_gen_len":64,"temperature":0.2,"top_k":7}`)

	got, err := setInvokePromptTexts(tierSelfHost, body, []string{"mail {EMAIL}"})
	require.NoError(t, err)

	texts, ok := extractInvokePromptTexts(tierSelfHost, got)
	require.True(t, ok)
	assert.Equal(t, []string{"mail {EMAIL}"}, texts)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(got, &fields))
	assert.InDelta(t, 64, fields["max_gen_len"], 0)
	assert.InDelta(t, 0.2, fields["temperature"], 0)
	assert.InDelta(t, 7, fields["top_k"], 0)
}

func TestSetInvokePromptTexts_AnthropicMasksOnlyCheckedText(t *testing.T) {
	backend := providerPrefix + vendorAnthropic
	body := []byte(`{"anthropic_version":"bedrock-2023-05-31","max_tokens":32,"top_k":5,"metadata":{"user_id":"u1"},` +
		`"system":"sys bob@example.com",` +
		`"messages":[` +
		`{"role":"user","content":[{"type":"text","text":"hi alice@example.com","cache_control":{"type":"ephemeral"}},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"reply carol@example.com"}]},` +
		`{"role":"user","content":[{"type":"text","text":"again dave@example.com"}]}]}`)

	before, ok := extractInvokePromptTexts(backend, body)
	require.True(t, ok)
	require.Len(t, before, 4)

	masked := []string{"sys {EMAIL}", "hi {EMAIL}", "reply {EMAIL}", "again {EMAIL}"}
	got, err := setInvokePromptTexts(backend, body, masked)
	require.NoError(t, err)

	after, ok := extractInvokePromptTexts(backend, got)
	require.True(t, ok)
	assert.Equal(t, masked, after)
	s := string(got)
	for _, kept := range []string{`"top_k":5`, `"user_id":"u1"`, `"anthropic_version":"bedrock-2023-05-31"`,
		`"cache_control":{"type":"ephemeral"}`, `"data":"AA=="`} {
		assert.Contains(t, s, kept)
	}
	for _, gone := range []string{"bob@example.com", "alice@example.com", "carol@example.com", "dave@example.com"} {
		assert.NotContains(t, s, gone)
	}
}

func TestSetInvokePromptTexts_UnchangedTextsKeepBodyBytes(t *testing.T) {
	body := []byte(`{ "prompt" : "no pii here", "max_gen_len": 8 }`)
	got, err := setInvokePromptTexts(tierSelfHost, body, []string{"no pii here"})
	require.NoError(t, err)
	assert.Equal(t, string(body), string(got))
}

func TestSetInvokePromptTexts_RejectsUnsafeRewrite(t *testing.T) {
	anthropic := providerPrefix + vendorAnthropic
	cases := []struct {
		name    string
		backend string
		body    string
		texts   []string
	}{
		{"llama extra text", tierSelfHost, `{"prompt":"a@example.com"}`, []string{"{EMAIL}", "x"}},
		{"anthropic missing text", anthropic, `{"system":"s","messages":[{"role":"user","content":[{"type":"text","text":"a@example.com"}]}]}`, []string{"{EMAIL}"}},
		{"undecodable body", tierSelfHost, `{"prompt":`, []string{"{EMAIL}"}},
		{"unknown backend", "provider:other", `{"prompt":"a@example.com"}`, []string{"{EMAIL}"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := setInvokePromptTexts(tc.backend, []byte(tc.body), tc.texts)
			require.Error(t, err)
			assert.Nil(t, got)
		})
	}
}

func TestMaskedConverseInput_MasksCopyAndKeepsOriginal(t *testing.T) {
	image := &bedrockruntime.ContentBlock{Image: &bedrockruntime.ImageBlock{Format: aws.String("png")}}
	input := &bedrockruntime.ConverseInput{
		System: []*bedrockruntime.SystemContentBlock{{Text: aws.String("sys bob@example.com")}},
		Messages: []*bedrockruntime.Message{
			{Role: aws.String("user"), Content: []*bedrockruntime.ContentBlock{{Text: aws.String("hi alice@example.com")}, image}},
			{Role: aws.String("assistant"), Content: []*bedrockruntime.ContentBlock{{Text: aws.String("reply carol@example.com")}}},
			{Role: aws.String("user"), Content: []*bedrockruntime.ContentBlock{{Text: aws.String("thanks")}}},
		},
		InferenceConfig: &bedrockruntime.InferenceConfiguration{MaxTokens: aws.Int64(16)},
	}
	original := []string{"sys bob@example.com", "hi alice@example.com", "reply carol@example.com", "thanks"}
	require.Equal(t, original, converseGuardrailTexts(input), "system, then user and assistant text in message order")
	masked := []string{"sys {EMAIL}", "hi {EMAIL}", "reply {EMAIL}", "thanks"}

	got, err := maskedConverseInput(input, masked)
	require.NoError(t, err)
	assert.Equal(t, masked, converseGuardrailTexts(got))
	assert.Equal(t, "reply {EMAIL}", aws.StringValue(got.Messages[1].Content[0].Text), "assistant history is masked")
	assert.Same(t, image, got.Messages[0].Content[1], "a non-text block is passed through")
	assert.Equal(t, int64(16), aws.Int64Value(got.InferenceConfig.MaxTokens))
	assert.Equal(t, original, converseGuardrailTexts(input), "the caller's request is unchanged")

	_, err = maskedConverseInput(input, masked[:3])
	require.Error(t, err)
	streamInput := &bedrockruntime.ConverseStreamInput{System: input.System, Messages: input.Messages}
	_, err = maskedConverseStreamInput(streamInput, append(masked, "extra"))
	require.Error(t, err)
}

func TestRefuseGuardContentSelectors(t *testing.T) {
	selector := &bedrockruntime.GuardrailConverseContentBlock{Text: &bedrockruntime.GuardrailConverseTextBlock{Text: aws.String("x")}}
	plain := []*bedrockruntime.Message{{Role: aws.String("user"), Content: []*bedrockruntime.ContentBlock{{Text: aws.String("hi")}}}}
	require.NoError(t, refuseGuardContentSelectors([]*bedrockruntime.SystemContentBlock{{Text: aws.String("sys")}}, plain))

	err := refuseGuardContentSelectors([]*bedrockruntime.SystemContentBlock{{GuardContent: selector}}, plain)
	requireValidationError(t, err)
	assert.Contains(t, err.Error(), "guardContent")

	inMessage := []*bedrockruntime.Message{{Role: aws.String("assistant"), Content: []*bedrockruntime.ContentBlock{{GuardContent: selector}}}}
	err = refuseGuardContentSelectors(nil, inMessage)
	requireValidationError(t, err)
	assert.Contains(t, err.Error(), "guardContent")
}
