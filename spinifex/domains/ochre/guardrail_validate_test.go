package ochre

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/bedrock"
	"github.com/aws/aws-sdk-go/service/bedrockruntime"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requireValidationError(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorValidationException, awserrors.ValidErrorCodeFromError(err), err.Error())
}

// unsupportedGuardrailMutations each add one setting the filter engine cannot enforce.
func unsupportedGuardrailMutations() map[string]func(*bedrock.CreateGuardrailInput) {
	return map[string]func(*bedrock.CreateGuardrailInput){
		"content filter": func(in *bedrock.CreateGuardrailInput) {
			in.ContentPolicyConfig = &bedrock.GuardrailContentPolicyConfig{FiltersConfig: []*bedrock.GuardrailContentFilterConfig{
				{Type: aws.String(bedrock.GuardrailContentFilterTypeViolence), InputStrength: aws.String(bedrock.GuardrailFilterStrengthHigh), OutputStrength: aws.String(bedrock.GuardrailFilterStrengthHigh)},
			}}
		},
		"grounding filter": func(in *bedrock.CreateGuardrailInput) {
			in.ContextualGroundingPolicyConfig = &bedrock.GuardrailContextualGroundingPolicyConfig{FiltersConfig: []*bedrock.GuardrailContextualGroundingFilterConfig{
				{Type: aws.String(bedrock.GuardrailContextualGroundingFilterTypeGrounding), Threshold: aws.Float64(0.5)},
			}}
		},
		"managed profanity list": func(in *bedrock.CreateGuardrailInput) {
			in.WordPolicyConfig.ManagedWordListsConfig = []*bedrock.GuardrailManagedWordsConfig{{Type: aws.String(bedrock.GuardrailManagedWordsTypeProfanity)}}
		},
		"PII type without a detector": func(in *bedrock.CreateGuardrailInput) {
			in.SensitiveInformationPolicyConfig.PiiEntitiesConfig = append(in.SensitiveInformationPolicyConfig.PiiEntitiesConfig,
				&bedrock.GuardrailPiiEntityConfig{Type: aws.String(bedrock.GuardrailPiiEntityTypeName), Action: aws.String(bedrock.GuardrailSensitiveInformationActionBlock)})
		},
		"PII action NONE": func(in *bedrock.CreateGuardrailInput) {
			in.SensitiveInformationPolicyConfig.PiiEntitiesConfig[0].Action = aws.String("NONE")
		},
		"invalid regex": func(in *bedrock.CreateGuardrailInput) {
			in.SensitiveInformationPolicyConfig.RegexesConfig[0].Pattern = aws.String(`(\d{12}`)
		},
		"regex action NONE": func(in *bedrock.CreateGuardrailInput) {
			in.SensitiveInformationPolicyConfig.RegexesConfig[0].Action = aws.String("NONE")
		},
		"topic without DENY type": func(in *bedrock.CreateGuardrailInput) {
			in.TopicPolicyConfig.TopicsConfig[0].Type = nil
		},
		"KMS key": func(in *bedrock.CreateGuardrailInput) {
			in.KmsKeyId = aws.String("arn:aws:kms:us-east-1:123456789012:key/abc")
		},
		"tags": func(in *bedrock.CreateGuardrailInput) {
			in.Tags = []*bedrock.Tag{{Key: aws.String("team"), Value: aws.String("ml")}}
		},
	}
}

func TestCreateGuardrail_RejectsUnsupportedSettings(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()

	_, err := CreateGuardrail(ctx, grCallerAccount, store, createGuardrailInput("supported"))
	require.NoError(t, err, "the supported word, PII, regex and topic control must be accepted")

	for name, mutate := range unsupportedGuardrailMutations() {
		t.Run(name, func(t *testing.T) {
			in := createGuardrailInput(name)
			mutate(in)
			_, err := CreateGuardrail(ctx, grCallerAccount, store, in)
			requireValidationError(t, err)
		})
	}
	list, err := ListGuardrails(ctx, grCallerAccount, store, nil)
	require.NoError(t, err)
	assert.Len(t, list.Guardrails, 1, "a rejected create must store nothing")
}

func TestUpdateGuardrail_RejectedUpdateLeavesDraftUnchanged(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()
	created, err := CreateGuardrail(ctx, grCallerAccount, store, createGuardrailInput("keep"))
	require.NoError(t, err)
	before, err := GetGuardrail(ctx, grCallerAccount, store, &bedrock.GetGuardrailInput{GuardrailIdentifier: created.GuardrailId})
	require.NoError(t, err)

	for name, mutate := range unsupportedGuardrailMutations() {
		if name == "tags" {
			continue // UpdateGuardrailInput has no tags member.
		}
		t.Run(name, func(t *testing.T) {
			in := createGuardrailInput("changed")
			mutate(in)
			_, err := UpdateGuardrail(ctx, grCallerAccount, store, &bedrock.UpdateGuardrailInput{
				GuardrailIdentifier:              created.GuardrailId,
				Name:                             in.Name,
				BlockedInputMessaging:            in.BlockedInputMessaging,
				BlockedOutputsMessaging:          in.BlockedOutputsMessaging,
				KmsKeyId:                         in.KmsKeyId,
				WordPolicyConfig:                 in.WordPolicyConfig,
				SensitiveInformationPolicyConfig: in.SensitiveInformationPolicyConfig,
				ContentPolicyConfig:              in.ContentPolicyConfig,
				TopicPolicyConfig:                in.TopicPolicyConfig,
				ContextualGroundingPolicyConfig:  in.ContextualGroundingPolicyConfig,
			})
			requireValidationError(t, err)

			after, err := GetGuardrail(ctx, grCallerAccount, store, &bedrock.GetGuardrailInput{GuardrailIdentifier: created.GuardrailId})
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

// storeUnsupportedGuardrail writes a READY guardrail with a numbered version,
// then adds a content filter to both directly in the store, as a record saved
// before validation existed would hold.
func storeUnsupportedGuardrail(t *testing.T, store *GuardrailStore) string {
	t.Helper()
	ctx := context.Background()
	created, err := CreateGuardrail(ctx, grCallerAccount, store, createGuardrailInput("stored"))
	require.NoError(t, err)
	_, err = CreateGuardrailVersion(ctx, grCallerAccount, store, &bedrock.CreateGuardrailVersionInput{GuardrailIdentifier: created.GuardrailId})
	require.NoError(t, err)

	id := aws.StringValue(created.GuardrailId)
	key := guardrailKey(grCallerAccount, id)
	rec, rev, found, err := store.getRevision(ctx, key)
	require.NoError(t, err)
	require.True(t, found)
	content := &bedrock.GuardrailContentPolicyConfig{FiltersConfig: []*bedrock.GuardrailContentFilterConfig{
		{Type: aws.String(bedrock.GuardrailContentFilterTypeViolence), InputStrength: aws.String(bedrock.GuardrailFilterStrengthHigh), OutputStrength: aws.String(bedrock.GuardrailFilterStrengthHigh)},
	}}
	rec.ContentPolicy = content
	snap := rec.Versions["1"]
	snap.ContentPolicy = content
	rec.Versions["1"] = snap
	require.NoError(t, store.update(ctx, key, rec, rev))
	return id
}

func storedGuardrailJSON(t *testing.T, store *GuardrailStore, id string) string {
	t.Helper()
	rec, found, err := store.get(context.Background(), grCallerAccount, id)
	require.NoError(t, err)
	require.True(t, found)
	raw, err := json.Marshal(rec)
	require.NoError(t, err)
	return string(raw)
}

func TestStoredUnsupportedGuardrail_NotReadyAndNotVersioned(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()
	id := storeUnsupportedGuardrail(t, store)
	before := storedGuardrailJSON(t, store, id)

	for _, version := range []string{guardrailDraftVersion, "1"} {
		got, err := GetGuardrail(ctx, grCallerAccount, store, &bedrock.GetGuardrailInput{GuardrailIdentifier: aws.String(id), GuardrailVersion: aws.String(version)})
		require.NoError(t, err)
		assert.Equal(t, bedrock.GuardrailStatusFailed, aws.StringValue(got.Status), "version %s", version)
	}
	list, err := ListGuardrails(ctx, grCallerAccount, store, nil)
	require.NoError(t, err)
	require.Len(t, list.Guardrails, 1)
	assert.Equal(t, bedrock.GuardrailStatusFailed, aws.StringValue(list.Guardrails[0].Status))

	_, err = CreateGuardrailVersion(ctx, grCallerAccount, store, &bedrock.CreateGuardrailVersionInput{GuardrailIdentifier: aws.String(id)})
	requireValidationError(t, err)
	assert.Equal(t, before, storedGuardrailJSON(t, store, id), "a refused version must not change the record")
}

// listAllGuardrails pages through ListGuardrails one row at a time so that
// every row's status comes from a single-row page.
func listAllGuardrails(t *testing.T, store *GuardrailStore, ident *string) []*bedrock.GuardrailSummary {
	t.Helper()
	var all []*bedrock.GuardrailSummary
	var token *string
	for {
		out, err := ListGuardrails(context.Background(), grCallerAccount, store, &bedrock.ListGuardrailsInput{
			GuardrailIdentifier: ident, MaxResults: aws.Int64(1), NextToken: token,
		})
		require.NoError(t, err)
		require.LessOrEqual(t, len(out.Guardrails), 1)
		all = append(all, out.Guardrails...)
		if out.NextToken == nil {
			return all
		}
		token = out.NextToken
	}
}

func TestStoredUnsupportedGuardrail_ListStatusMatchesGet(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()
	supported, err := CreateGuardrail(ctx, grCallerAccount, store, createGuardrailInput("supported"))
	require.NoError(t, err)
	_, err = CreateGuardrailVersion(ctx, grCallerAccount, store, &bedrock.CreateGuardrailVersionInput{GuardrailIdentifier: supported.GuardrailId})
	require.NoError(t, err)
	unsupported := storeUnsupportedGuardrail(t, store)

	getStatus := func(id, version string) string {
		got, err := GetGuardrail(ctx, grCallerAccount, store, &bedrock.GetGuardrailInput{GuardrailIdentifier: aws.String(id), GuardrailVersion: aws.String(version)})
		require.NoError(t, err)
		return aws.StringValue(got.Status)
	}

	accountRows := listAllGuardrails(t, store, nil)
	require.Len(t, accountRows, 2)
	statuses := map[string]string{}
	for _, row := range accountRows {
		id := aws.StringValue(row.Id)
		assert.Equal(t, guardrailDraftVersion, aws.StringValue(row.Version))
		assert.Equal(t, getStatus(id, guardrailDraftVersion), aws.StringValue(row.Status), "account list, guardrail %s", id)
		statuses[id] = aws.StringValue(row.Status)
	}
	assert.Equal(t, bedrock.GuardrailStatusReady, statuses[aws.StringValue(supported.GuardrailId)])
	assert.Equal(t, bedrock.GuardrailStatusFailed, statuses[unsupported])

	for id, want := range map[string]string{aws.StringValue(supported.GuardrailId): bedrock.GuardrailStatusReady, unsupported: bedrock.GuardrailStatusFailed} {
		rows := listAllGuardrails(t, store, aws.String(id))
		require.Len(t, rows, 2)
		assert.Equal(t, guardrailDraftVersion, aws.StringValue(rows[0].Version))
		assert.Equal(t, "1", aws.StringValue(rows[1].Version))
		for _, row := range rows {
			version := aws.StringValue(row.Version)
			assert.Equal(t, want, aws.StringValue(row.Status), "version list, guardrail %s version %s", id, version)
			assert.Equal(t, getStatus(id, version), aws.StringValue(row.Status), "version list, guardrail %s version %s", id, version)
		}
	}
}

func TestStoredUnsupportedGuardrail_ApplyAndInferenceFail(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()
	id := storeUnsupportedGuardrail(t, store)
	before := storedGuardrailJSON(t, store, id)

	modelID := "meta.llama3-2-1b-instruct-v1:0"
	chat, chatHits := countingVLLMServer(t, "hi")
	completions, completionHits := countingLlamaCompletionsServer(t, "hi")
	chatRouter := NewRouter(nil, NewStaticEndpointResolver(map[string]string{modelID: chat.URL}), nil, grantAll{}, nil, store, nil)
	completionsRouter := NewRouter(nil, NewStaticEndpointResolver(map[string]string{modelID: completions.URL}), nil, grantAll{}, nil, store, nil)

	for _, version := range []string{guardrailDraftVersion, "1"} {
		t.Run(version, func(t *testing.T) {
			_, err := ApplyGuardrail(ctx, grCallerAccount, store, nil, &bedrockruntime.ApplyGuardrailInput{
				GuardrailIdentifier: aws.String(id),
				GuardrailVersion:    aws.String(version),
				Source:              aws.String(bedrockruntime.GuardrailContentSourceInput),
				Content:             []*bedrockruntime.GuardrailContentBlock{{Text: &bedrockruntime.GuardrailTextBlock{Text: aws.String("hello")}}},
			})
			requireValidationError(t, err)

			converse := guardedConverseInput("hello", aws.String(id), false)
			converse.GuardrailConfig.GuardrailVersion = aws.String(version)
			_, err = chatRouter.Converse(ctx, grCallerAccount, modelID, converse)
			requireValidationError(t, err)

			stream := guardrailStreamConverseInput("hello", aws.String(id), false)
			stream.GuardrailConfig.GuardrailVersion = aws.String(version)
			body, err := json.Marshal(stream)
			require.NoError(t, err)
			rec := httptest.NewRecorder()
			err = ConverseStream(ctx, rec, grCallerAccount, modelID, body, nil, NewStaticEndpointResolver(map[string]string{modelID: chat.URL}), nil, grantAll{}, nil, store, nil)
			requireValidationError(t, err)
			assert.Zero(t, rec.Body.Len(), "a refused stream must write no frame")

			_, _, err = completionsRouter.InvokeModel(ctx, grCallerAccount, modelID, []byte(`{"prompt":"hello"}`), id, version)
			requireValidationError(t, err)
			_, err = completionsRouter.InvokeModelWithResponseStream(ctx, grCallerAccount, modelID, []byte(`{"prompt":"hello"}`), id, version)
			requireValidationError(t, err)
		})
	}
	assert.Zero(t, chatHits.Load(), "a refused guardrail must keep the chat model uncalled")
	assert.Zero(t, completionHits.Load(), "a refused guardrail must keep the completions model uncalled")
	assert.Equal(t, before, storedGuardrailJSON(t, store, id), "a refused apply must not change the record")
}
