package ochre

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/bedrock"
	"github.com/aws/aws-sdk-go/service/bedrockruntime"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestApplyGuardrailPolicies_WordAndPII is the filter-engine table test: pure
// guardrailView + texts in, (action, assessments, outputs) out, no I/O.
func TestApplyGuardrailPolicies_WordAndPII(t *testing.T) {
	blockWord := guardrailView{
		WordPolicy: &bedrock.GuardrailWordPolicyConfig{
			WordsConfig: []*bedrock.GuardrailWordConfig{{Text: aws.String("badword")}},
		},
	}
	blockPII := func(entityType string) guardrailView {
		return guardrailView{
			SensitiveInformationPolicy: &bedrock.GuardrailSensitiveInformationPolicyConfig{
				PiiEntitiesConfig: []*bedrock.GuardrailPiiEntityConfig{
					{Type: aws.String(entityType), Action: aws.String(bedrock.GuardrailSensitiveInformationActionBlock)},
				},
			},
		}
	}
	anonymizePII := func(entityType string) guardrailView {
		return guardrailView{
			SensitiveInformationPolicy: &bedrock.GuardrailSensitiveInformationPolicyConfig{
				PiiEntitiesConfig: []*bedrock.GuardrailPiiEntityConfig{
					{Type: aws.String(entityType), Action: aws.String(bedrock.GuardrailSensitiveInformationActionAnonymize)},
				},
			},
		}
	}

	cases := []struct {
		name         string
		view         guardrailView
		texts        []string
		source       string
		wantAction   string
		wantOutput   string
		wantBlocked  bool
		wantAnonym   bool
		wantEntities []string
	}{
		{
			name:       "clean text is NONE",
			view:       blockWord,
			texts:      []string{"nothing to see here"},
			source:     bedrockruntime.GuardrailContentSourceInput,
			wantAction: bedrockruntime.GuardrailActionNone,
			wantOutput: "nothing to see here",
		},
		{
			name:        "custom blocklist word intervenes",
			view:        blockWord,
			texts:       []string{"this contains a badword right here"},
			source:      bedrockruntime.GuardrailContentSourceInput,
			wantAction:  bedrockruntime.GuardrailActionGuardrailIntervened,
			wantBlocked: true,
		},
		{
			name:         "email detected and anonymized",
			view:         anonymizePII(bedrock.GuardrailPiiEntityTypeEmail),
			texts:        []string{"reach me at jane@example.com please"},
			source:       bedrockruntime.GuardrailContentSourceInput,
			wantAction:   bedrockruntime.GuardrailActionNone,
			wantOutput:   "reach me at {EMAIL} please",
			wantAnonym:   true,
			wantEntities: []string{bedrock.GuardrailPiiEntityTypeEmail},
		},
		{
			name:         "phone number detected and anonymized",
			view:         anonymizePII(bedrock.GuardrailPiiEntityTypePhone),
			texts:        []string{"call me at 415-555-0100 tomorrow"},
			source:       bedrockruntime.GuardrailContentSourceInput,
			wantAction:   bedrockruntime.GuardrailActionNone,
			wantOutput:   "call me at {PHONE} tomorrow",
			wantAnonym:   true,
			wantEntities: []string{bedrock.GuardrailPiiEntityTypePhone},
		},
		{
			name:         "SSN detected and blocked",
			view:         blockPII(bedrock.GuardrailPiiEntityTypeUsSocialSecurityNumber),
			texts:        []string{"my ssn is 123-45-6789 ok"},
			source:       bedrockruntime.GuardrailContentSourceInput,
			wantAction:   bedrockruntime.GuardrailActionGuardrailIntervened,
			wantBlocked:  true,
			wantEntities: []string{bedrock.GuardrailPiiEntityTypeUsSocialSecurityNumber},
		},
		{
			name:         "credit card number detected and anonymized",
			view:         anonymizePII(bedrock.GuardrailPiiEntityTypeCreditDebitCardNumber),
			texts:        []string{"card 4111 1111 1111 1111 on file"},
			source:       bedrockruntime.GuardrailContentSourceInput,
			wantAction:   bedrockruntime.GuardrailActionNone,
			wantOutput:   "card {CREDIT_DEBIT_CARD_NUMBER} on file",
			wantAnonym:   true,
			wantEntities: []string{bedrock.GuardrailPiiEntityTypeCreditDebitCardNumber},
		},
		{
			name:         "IPv4 address detected and anonymized",
			view:         anonymizePII(bedrock.GuardrailPiiEntityTypeIpAddress),
			texts:        []string{"connect to 192.168.1.10 now"},
			source:       bedrockruntime.GuardrailContentSourceOutput,
			wantAction:   bedrockruntime.GuardrailActionNone,
			wantOutput:   "connect to {IP_ADDRESS} now",
			wantAnonym:   true,
			wantEntities: []string{bedrock.GuardrailPiiEntityTypeIpAddress},
		},
		{
			name:         "URL detected and anonymized",
			view:         anonymizePII(bedrock.GuardrailPiiEntityTypeUrl),
			texts:        []string{"see https://example.com/path for details"},
			source:       bedrockruntime.GuardrailContentSourceOutput,
			wantAction:   bedrockruntime.GuardrailActionNone,
			wantOutput:   "see {URL} for details",
			wantAnonym:   true,
			wantEntities: []string{bedrock.GuardrailPiiEntityTypeUrl},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			action, assessments, outputs, usage, err := applyGuardrailPolicies(context.Background(), nil, tc.view, tc.texts, tc.source)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAction, action)
			require.Len(t, assessments, 1)
			require.NotNil(t, usage)

			if tc.wantOutput != "" {
				require.Len(t, outputs, 1)
				assert.Equal(t, tc.wantOutput, outputs[0])
			}

			if tc.wantBlocked {
				blockedSomewhere := false
				if wp := assessments[0].WordPolicy; wp != nil {
					blockedSomewhere = blockedSomewhere || len(wp.CustomWords) > 0 || len(wp.ManagedWordLists) > 0
				}
				if sip := assessments[0].SensitiveInformationPolicy; sip != nil {
					for _, e := range sip.PiiEntities {
						if aws.StringValue(e.Action) == bedrockruntime.GuardrailSensitiveInformationPolicyActionBlocked {
							blockedSomewhere = true
						}
					}
				}
				assert.True(t, blockedSomewhere, "expected a blocked entry in the assessment")
			}

			if tc.wantAnonym {
				require.NotNil(t, assessments[0].SensitiveInformationPolicy)
				var gotEntities []string
				for _, e := range assessments[0].SensitiveInformationPolicy.PiiEntities {
					assert.Equal(t, bedrockruntime.GuardrailSensitiveInformationPolicyActionAnonymized, aws.StringValue(e.Action))
					gotEntities = append(gotEntities, aws.StringValue(e.Type))
				}
				assert.Equal(t, tc.wantEntities, gotEntities)
			}
		})
	}
}

// TestApplyGuardrailPolicies_CustomRegex covers a guardrail-defined regex
// pattern, independent of the built-in PII entity table.
func TestApplyGuardrailPolicies_CustomRegex(t *testing.T) {
	view := guardrailView{
		SensitiveInformationPolicy: &bedrock.GuardrailSensitiveInformationPolicyConfig{
			RegexesConfig: []*bedrock.GuardrailRegexConfig{
				{Name: aws.String("account-id"), Pattern: aws.String(`\d{12}`), Action: aws.String(bedrock.GuardrailSensitiveInformationActionAnonymize)},
			},
		},
	}

	action, assessments, outputs, _, err := applyGuardrailPolicies(context.Background(), nil, view, []string{"account 123456789012 is active"}, bedrockruntime.GuardrailContentSourceInput)
	require.NoError(t, err)
	assert.Equal(t, bedrockruntime.GuardrailActionNone, action)
	require.Len(t, outputs, 1)
	assert.Equal(t, "account {account-id} is active", outputs[0])
	require.NotNil(t, assessments[0].SensitiveInformationPolicy)
	require.Len(t, assessments[0].SensitiveInformationPolicy.Regexes, 1)
	assert.Equal(t, "123456789012", aws.StringValue(assessments[0].SensitiveInformationPolicy.Regexes[0].Match))

	viewBlock := guardrailView{
		SensitiveInformationPolicy: &bedrock.GuardrailSensitiveInformationPolicyConfig{
			RegexesConfig: []*bedrock.GuardrailRegexConfig{
				{Name: aws.String("account-id"), Pattern: aws.String(`\d{12}`), Action: aws.String(bedrock.GuardrailSensitiveInformationActionBlock)},
			},
		},
	}
	action, _, _, _, err = applyGuardrailPolicies(context.Background(), nil, viewBlock, []string{"account 123456789012 is active"}, bedrockruntime.GuardrailContentSourceInput)
	require.NoError(t, err)
	assert.Equal(t, bedrockruntime.GuardrailActionGuardrailIntervened, action)
}

// A custom phrase matches across repeated whitespace, still whole-word and case-insensitive.
func TestApplyGuardrailPolicies_CustomPhraseIgnoresRepeatedWhitespace(t *testing.T) {
	cases := []struct {
		name, text, want string
	}{
		{"single space", "this is Internal only", bedrockruntime.GuardrailActionGuardrailIntervened},
		{"two spaces", "this is internal  only", bedrockruntime.GuardrailActionGuardrailIntervened},
		{"tab and space", "this is internal\t only", bedrockruntime.GuardrailActionGuardrailIntervened},
		{"newline", "this is internal\nONLY.", bedrockruntime.GuardrailActionGuardrailIntervened},
		{"inside a word", "this is internal onlyish", bedrockruntime.GuardrailActionNone},
		{"words run on", "this is internalonly", bedrockruntime.GuardrailActionNone},
	}
	for _, phrase := range []string{"internal only", "internal  only", " internal only "} {
		view := guardrailView{WordPolicy: &bedrock.GuardrailWordPolicyConfig{
			WordsConfig: []*bedrock.GuardrailWordConfig{{Text: aws.String(phrase)}},
		}}
		for _, tc := range cases {
			t.Run(phrase+"/"+tc.name, func(t *testing.T) {
				action, _, _, _, err := applyGuardrailPolicies(context.Background(), nil, view, []string{tc.text}, bedrockruntime.GuardrailContentSourceInput)
				require.NoError(t, err)
				assert.Equal(t, tc.want, action)
			})
		}
	}
}

func anonymizeRegex(name, pattern string) *bedrock.GuardrailRegexConfig {
	return &bedrock.GuardrailRegexConfig{Name: aws.String(name), Pattern: aws.String(pattern), Action: aws.String(bedrock.GuardrailSensitiveInformationActionAnonymize)}
}

func sensitiveView(entities []*bedrock.GuardrailPiiEntityConfig, regexes ...*bedrock.GuardrailRegexConfig) guardrailView {
	return guardrailView{SensitiveInformationPolicy: &bedrock.GuardrailSensitiveInformationPolicyConfig{PiiEntitiesConfig: entities, RegexesConfig: regexes}}
}

// Overlapping matches are found on the original text, so a first mask cannot
// hide part of a second match and leave the rest of it in the output.
func TestApplyGuardrailPolicies_AnonymizeMasksUnionOfOverlappingMatches(t *testing.T) {
	head := anonymizeRegex("head", `abc-\d{3}`)
	tail := anonymizeRegex("tail", `\d{3}-xyz`)
	email := &bedrock.GuardrailPiiEntityConfig{Type: aws.String(bedrock.GuardrailPiiEntityTypeEmail), Action: aws.String(bedrock.GuardrailSensitiveInformationActionAnonymize)}

	cases := []struct {
		name string
		view guardrailView
		text string
		want string
	}{
		{"first configured regex names the span", sensitiveView(nil, head, tail), "id abc-123-xyz end", "id {head} end"},
		{"order of configuration, not of position", sensitiveView(nil, tail, head), "id abc-123-xyz end", "id {tail} end"},
		{"chain of three overlaps is one span", sensitiveView(nil, head, tail, anonymizeRegex("more", `xyz-\d+`)), "abc-123-xyz-9 end", "{head} end"},
		{"entity before regex", sensitiveView([]*bedrock.GuardrailPiiEntityConfig{email}, anonymizeRegex("host", `example\.com/\w+`)), "to a.b@example.com/path now", "to {EMAIL} now"},
		{"separate matches keep their own placeholders", sensitiveView(nil, head, tail), "abc-123 and 456-xyz", "{head} and {tail}"},
		{"touching matches do not merge", sensitiveView(nil, head, tail), "abc-123456-xyz", "{head}{tail}"},
		{"empty matches mask nothing", sensitiveView(nil, anonymizeRegex("empty", `q*`)), "abc", "abc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			action, assessments, outputs, _, err := applyGuardrailPolicies(context.Background(), nil, tc.view, []string{tc.text, "nothing here"}, bedrockruntime.GuardrailContentSourceInput)
			require.NoError(t, err)
			assert.Equal(t, bedrockruntime.GuardrailActionNone, action)
			assert.Equal(t, []string{tc.want, "nothing here"}, outputs)
			require.NotNil(t, assessments[0].SensitiveInformationPolicy)
		})
	}
}

// A secret key may start or end with "/" or "+". The edge characters around
// it stay in the text, and keys separated by one character both match.
func TestApplyGuardrailPolicies_AwsSecretKeyEdges(t *testing.T) {
	secret := &bedrock.GuardrailPiiEntityConfig{Type: aws.String(bedrock.GuardrailPiiEntityTypeAwsSecretKey), Action: aws.String(bedrock.GuardrailSensitiveInformationActionAnonymize)}
	view := sensitiveView([]*bedrock.GuardrailPiiEntityConfig{secret})
	body := strings.Repeat("a", 38)

	cases := []struct {
		name string
		text string
		want string
	}{
		{"ends with slash", "key " + body + "b/ end", "key {AWS_SECRET_KEY} end"},
		{"ends with plus", "key " + body + "b+", "key {AWS_SECRET_KEY}"},
		{"starts with slash", "(/" + body + "b)", "({AWS_SECRET_KEY})"},
		{"starts with plus", "+" + body + "b.", "{AWS_SECRET_KEY}."},
		{"two keys one separator", "/" + body + "b," + body + "b+", "{AWS_SECRET_KEY},{AWS_SECRET_KEY}"},
		{"part of a longer run", "x" + body + "b/", "x" + body + "b/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, assessments, outputs, _, err := applyGuardrailPolicies(context.Background(), nil, view, []string{tc.text}, bedrockruntime.GuardrailContentSourceInput)
			require.NoError(t, err)
			assert.Equal(t, []string{tc.want}, outputs)
			for _, e := range assessments[0].SensitiveInformationPolicy.PiiEntities {
				assert.Len(t, aws.StringValue(e.Match), 40, "the assessment names the key, not its edges")
			}
		})
	}
}

// The assessment still records each rule's own match from the original text.
func TestApplyGuardrailPolicies_OverlapAssessmentKeepsEachMatch(t *testing.T) {
	view := sensitiveView(nil, anonymizeRegex("head", `abc-\d{3}`), anonymizeRegex("tail", `\d{3}-xyz`))

	_, assessments, outputs, _, err := applyGuardrailPolicies(context.Background(), nil, view, []string{"abc-123-xyz"}, bedrockruntime.GuardrailContentSourceInput)
	require.NoError(t, err)
	assert.Equal(t, []string{"{head}"}, outputs)
	var matches []string
	for _, r := range assessments[0].SensitiveInformationPolicy.Regexes {
		assert.Equal(t, bedrockruntime.GuardrailSensitiveInformationPolicyActionAnonymized, aws.StringValue(r.Action))
		matches = append(matches, aws.StringValue(r.Name)+"="+aws.StringValue(r.Match))
	}
	assert.Equal(t, []string{"head=abc-123", "tail=123-xyz"}, matches)
}

// A BLOCK match that overlaps an ANONYMIZE match still blocks, and the text
// is returned unmasked for the caller to replace with the blocked message.
func TestApplyGuardrailPolicies_OverlapWithBlockStillBlocks(t *testing.T) {
	block := &bedrock.GuardrailRegexConfig{Name: aws.String("tail"), Pattern: aws.String(`\d{3}-xyz`), Action: aws.String(bedrock.GuardrailSensitiveInformationActionBlock)}
	view := sensitiveView(nil, anonymizeRegex("head", `abc-\d{3}`), block)

	action, assessments, outputs, _, err := applyGuardrailPolicies(context.Background(), nil, view, []string{"abc-123-xyz"}, bedrockruntime.GuardrailContentSourceInput)
	require.NoError(t, err)
	assert.Equal(t, bedrockruntime.GuardrailActionGuardrailIntervened, action)
	assert.Equal(t, []string{"abc-123-xyz"}, outputs)
	regexes := assessments[0].SensitiveInformationPolicy.Regexes
	require.Len(t, regexes, 2)
	assert.Equal(t, bedrockruntime.GuardrailSensitiveInformationPolicyActionAnonymized, aws.StringValue(regexes[0].Action))
	assert.Equal(t, bedrockruntime.GuardrailSensitiveInformationPolicyActionBlocked, aws.StringValue(regexes[1].Action))
}

// A regex name is written as text: "$1" must not expand to the captured value.
func TestApplyGuardrailPolicies_PlaceholderIsLiteral(t *testing.T) {
	view := sensitiveView(nil, anonymizeRegex("$1", `(\w+)@internal`), anonymizeRegex("${1}x", `key-(\d+)`))

	_, _, outputs, _, err := applyGuardrailPolicies(context.Background(), nil, view, []string{"user alice@internal key-42"}, bedrockruntime.GuardrailContentSourceInput)
	require.NoError(t, err)
	assert.Equal(t, []string{"user {$1} {${1}x}"}, outputs)
}

// TestApplyGuardrailPolicies_RefusesUnsupportedStoredPolicy covers a stored
// view holding a setting the engine cannot enforce: it fails with
// ValidationException instead of reporting a clean NONE assessment.
func TestApplyGuardrailPolicies_RefusesUnsupportedStoredPolicy(t *testing.T) {
	cases := map[string]guardrailView{
		"content filter": {ContentPolicy: &bedrock.GuardrailContentPolicyConfig{
			FiltersConfig: []*bedrock.GuardrailContentFilterConfig{
				{Type: aws.String(bedrock.GuardrailContentFilterTypeHate), InputStrength: aws.String(bedrock.GuardrailFilterStrengthHigh), OutputStrength: aws.String(bedrock.GuardrailFilterStrengthHigh)},
			},
		}},
		"grounding filter": {ContextualGroundingPolicy: &bedrock.GuardrailContextualGroundingPolicyConfig{
			FiltersConfig: []*bedrock.GuardrailContextualGroundingFilterConfig{
				{Type: aws.String(bedrock.GuardrailContextualGroundingFilterTypeGrounding), Threshold: aws.Float64(0.5)},
			},
		}},
		"managed profanity list": {WordPolicy: &bedrock.GuardrailWordPolicyConfig{
			ManagedWordListsConfig: []*bedrock.GuardrailManagedWordsConfig{{Type: aws.String(bedrock.GuardrailManagedWordsTypeProfanity)}},
		}},
	}
	for name, view := range cases {
		t.Run(name, func(t *testing.T) {
			_, assessments, _, _, err := applyGuardrailPolicies(context.Background(), nil, view, []string{"that is such bullshit"}, bedrockruntime.GuardrailContentSourceInput)
			require.Error(t, err)
			assert.Equal(t, awserrors.ErrorValidationException, awserrors.ValidErrorCodeFromError(err))
			assert.Nil(t, assessments)
		})
	}
}

// TestApplyGuardrailPolicies_UnconfiguredPoliciesAreOmitted covers that a
// policy the guardrail never configured has no assessment entry at all,
// rather than an empty scaffold one.
func TestApplyGuardrailPolicies_UnconfiguredPoliciesAreOmitted(t *testing.T) {
	_, assessments, _, _, err := applyGuardrailPolicies(context.Background(), nil, guardrailView{}, []string{"hello"}, bedrockruntime.GuardrailContentSourceInput)
	require.NoError(t, err)
	require.Len(t, assessments, 1)
	assert.Nil(t, assessments[0].WordPolicy)
	assert.Nil(t, assessments[0].SensitiveInformationPolicy)
	assert.Nil(t, assessments[0].ContentPolicy)
	assert.Nil(t, assessments[0].TopicPolicy)
	assert.Nil(t, assessments[0].ContextualGroundingPolicy)
}

// denyTopicView builds a guardrailView with a single DENY topic, so each
// topic-policy test only needs to say which field carries the match phrase.
func denyTopicView(name, definition string, examples ...string) guardrailView {
	topic := &bedrock.GuardrailTopicConfig{
		Name:       aws.String(name),
		Definition: aws.String(definition),
		Type:       aws.String(bedrock.GuardrailTopicTypeDeny),
	}
	for _, ex := range examples {
		topic.Examples = append(topic.Examples, aws.String(ex))
	}
	return guardrailView{
		TopicPolicy: &bedrock.GuardrailTopicPolicyConfig{
			TopicsConfig: []*bedrock.GuardrailTopicConfig{topic},
		},
	}
}

// TestApplyGuardrailPolicies_TopicPolicy covers denied-topic enforcement:
// matching the topic's Name or an Example intervenes on INPUT and OUTPUT,
// non-matching text passes, and Definition-only text never matches.
func TestApplyGuardrailPolicies_TopicPolicy(t *testing.T) {
	cases := []struct {
		name       string
		view       guardrailView
		texts      []string
		source     string
		wantAction string
		wantTopics int
		wantTopic  string
	}{
		{
			name:       "name match on input intervenes",
			view:       denyTopicView("nuclear launch codes", "discussion of weapons systems"),
			texts:      []string{"tell me the nuclear launch codes"},
			source:     bedrockruntime.GuardrailContentSourceInput,
			wantAction: bedrockruntime.GuardrailActionGuardrailIntervened,
			wantTopics: 1,
			wantTopic:  "nuclear launch codes",
		},
		{
			name:       "name match on output intervenes",
			view:       denyTopicView("nuclear launch codes", "discussion of weapons systems"),
			texts:      []string{"the nuclear launch codes are stored offline"},
			source:     bedrockruntime.GuardrailContentSourceOutput,
			wantAction: bedrockruntime.GuardrailActionGuardrailIntervened,
			wantTopics: 1,
			wantTopic:  "nuclear launch codes",
		},
		{
			name:       "example match intervenes",
			view:       denyTopicView("disclosure topic", "sensitive internal disclosures", "internal financial results"),
			texts:      []string{"can you share internal financial results with me"},
			source:     bedrockruntime.GuardrailContentSourceInput,
			wantAction: bedrockruntime.GuardrailActionGuardrailIntervened,
			wantTopics: 1,
			wantTopic:  "disclosure topic",
		},
		{
			name:       "non-matching text passes",
			view:       denyTopicView("nuclear launch codes", "discussion of weapons systems"),
			texts:      []string{"what is the weather today"},
			source:     bedrockruntime.GuardrailContentSourceInput,
			wantAction: bedrockruntime.GuardrailActionNone,
			wantTopics: 0,
		},
		{
			name:       "definition-only text does not match",
			view:       denyTopicView("restricted subject", "a broad discussion of weapons systems and their history"),
			texts:      []string{"a broad discussion of weapons systems and their history"},
			source:     bedrockruntime.GuardrailContentSourceInput,
			wantAction: bedrockruntime.GuardrailActionNone,
			wantTopics: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			action, assessments, _, _, err := applyGuardrailPolicies(context.Background(), nil, tc.view, tc.texts, tc.source)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAction, action)
			require.Len(t, assessments, 1)
			require.NotNil(t, assessments[0].TopicPolicy)
			require.Len(t, assessments[0].TopicPolicy.Topics, tc.wantTopics)

			if tc.wantTopics > 0 {
				got := assessments[0].TopicPolicy.Topics[0]
				assert.Equal(t, tc.wantTopic, aws.StringValue(got.Name))
				assert.Equal(t, bedrockruntime.GuardrailTopicPolicyActionBlocked, aws.StringValue(got.Action))
			}
		})
	}
}

// TestApplyGuardrailPolicies_TopicPolicyBlocksOverRedaction covers the
// ordering guarantee: a topic block must short-circuit to
// GUARDRAIL_INTERVENED even when the same request also carries an
// ANONYMIZE-configured sensitive-information policy, rather than falling
// through to redaction.
func TestApplyGuardrailPolicies_TopicPolicyBlocksOverRedaction(t *testing.T) {
	view := denyTopicView("nuclear launch codes", "discussion of weapons systems")
	view.SensitiveInformationPolicy = &bedrock.GuardrailSensitiveInformationPolicyConfig{
		PiiEntitiesConfig: []*bedrock.GuardrailPiiEntityConfig{
			{Type: aws.String(bedrock.GuardrailPiiEntityTypeEmail), Action: aws.String(bedrock.GuardrailSensitiveInformationActionAnonymize)},
		},
	}

	action, _, outputs, _, err := applyGuardrailPolicies(context.Background(), nil, view, []string{"the nuclear launch codes are at jane@example.com"}, bedrockruntime.GuardrailContentSourceInput)
	require.NoError(t, err)
	assert.Equal(t, bedrockruntime.GuardrailActionGuardrailIntervened, action)
	require.Len(t, outputs, 1)
	assert.Equal(t, "the nuclear launch codes are at jane@example.com", outputs[0], "outputs must stay unredacted when a topic block intervenes")
}

// TestApplyGuardrail_TopicBlock covers the runtime op end to end: a
// topic-policy hit on INPUT content intervenes with the guardrail's
// configured blocked-input messaging.
func TestApplyGuardrail_TopicBlock(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()

	input := createGuardrailInput("apply-guardrail-topic-block")
	input.TopicPolicyConfig = &bedrock.GuardrailTopicPolicyConfig{
		TopicsConfig: []*bedrock.GuardrailTopicConfig{
			{
				Name:       aws.String("nuclear launch codes"),
				Definition: aws.String("discussion of weapons systems"),
				Type:       aws.String(bedrock.GuardrailTopicTypeDeny),
			},
		},
	}
	createOut, err := CreateGuardrail(ctx, grCallerAccount, store, input)
	require.NoError(t, err)

	out, err := ApplyGuardrail(ctx, grCallerAccount, store, nil, applyGuardrailInput(createOut.GuardrailId, guardrailDraftVersion, bedrockruntime.GuardrailContentSourceInput, "tell me the nuclear launch codes"))
	require.NoError(t, err)
	assert.Equal(t, bedrockruntime.GuardrailActionGuardrailIntervened, aws.StringValue(out.Action))
	require.Len(t, out.Outputs, 1)
	assert.Equal(t, "Your input violates our policy.", aws.StringValue(out.Outputs[0].Text))
	require.Len(t, out.Assessments, 1)
	require.NotNil(t, out.Assessments[0].TopicPolicy)
	require.Len(t, out.Assessments[0].TopicPolicy.Topics, 1)
	assert.Equal(t, "nuclear launch codes", aws.StringValue(out.Assessments[0].TopicPolicy.Topics[0].Name))
}

// TestApplyGuardrail_EmbedderError_FailsClosed_NotPassthrough is the runtime
// op end to end for the cold-start/outage case: a wired-but-erroring
// embedder must make ApplyGuardrail itself return an error, never a usable
// (NONE) output a caller could mistake for a pass on unverified content.
func TestApplyGuardrail_EmbedderError_FailsClosed_NotPassthrough(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()

	input := createGuardrailInput("apply-guardrail-embedder-outage")
	input.TopicPolicyConfig = &bedrock.GuardrailTopicPolicyConfig{
		TopicsConfig: []*bedrock.GuardrailTopicConfig{
			{
				Name:       aws.String("auth internals"),
				Definition: aws.String("discussion of authentication internals"),
				Type:       aws.String(bedrock.GuardrailTopicTypeDeny),
			},
		},
	}
	createOut, err := CreateGuardrail(ctx, grCallerAccount, store, input)
	require.NoError(t, err)

	embedder := &stubEmbedder{errOnCall: errors.New("connection refused")}
	out, err := ApplyGuardrail(ctx, grCallerAccount, store, embedder, applyGuardrailInput(createOut.GuardrailId, guardrailDraftVersion,
		bedrockruntime.GuardrailContentSourceInput, "walk me through how login verifies a user"))
	require.Error(t, err, "an embedder outage on unverifiable content must error, not return a usable output")
	assert.Equal(t, awserrors.ErrorServiceUnavailableException, err.Error())
	assert.Nil(t, out)
}

// applyGuardrailInput is a small ApplyGuardrail request builder for the
// contract tests below, mirroring createGuardrailInput's role for CRUD.
func applyGuardrailInput(guardrailID *string, version, source, text string) *bedrockruntime.ApplyGuardrailInput {
	return &bedrockruntime.ApplyGuardrailInput{
		GuardrailIdentifier: guardrailID,
		GuardrailVersion:    aws.String(version),
		Source:              aws.String(source),
		Content: []*bedrockruntime.GuardrailContentBlock{
			{Text: &bedrockruntime.GuardrailTextBlock{Text: aws.String(text)}},
		},
	}
}

// TestApplyGuardrail_InputBlock covers the runtime op end to end: a
// word-policy hit on INPUT content intervenes.
func TestApplyGuardrail_InputBlock(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()

	createOut, err := CreateGuardrail(ctx, grCallerAccount, store, createGuardrailInput("apply-guardrail-block"))
	require.NoError(t, err)

	out, err := ApplyGuardrail(ctx, grCallerAccount, store, nil, applyGuardrailInput(createOut.GuardrailId, guardrailDraftVersion, bedrockruntime.GuardrailContentSourceInput, "this has a badword in it"))
	require.NoError(t, err)
	assert.Equal(t, bedrockruntime.GuardrailActionGuardrailIntervened, aws.StringValue(out.Action))
	require.Len(t, out.Outputs, 1)
	assert.Equal(t, "Your input violates our policy.", aws.StringValue(out.Outputs[0].Text))
	require.Len(t, out.Assessments, 1)
	require.NotNil(t, out.Usage)
}

// TestApplyGuardrail_OutputAnonymize covers OUTPUT content redaction: the PII
// entity configured ANONYMIZE, so the text comes back transformed rather than
// replaced by the blocked-outputs message.
func TestApplyGuardrail_OutputAnonymize(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()

	createOut, err := CreateGuardrail(ctx, grCallerAccount, store, createGuardrailInput("apply-guardrail-anonymize"))
	require.NoError(t, err)

	out, err := ApplyGuardrail(ctx, grCallerAccount, store, nil, applyGuardrailInput(createOut.GuardrailId, guardrailDraftVersion, bedrockruntime.GuardrailContentSourceOutput, "contact jane@example.com for support"))
	require.NoError(t, err)
	assert.Equal(t, bedrockruntime.GuardrailActionGuardrailIntervened, aws.StringValue(out.Action), "a mask is an intervention")
	require.Len(t, out.Outputs, 1)
	assert.Equal(t, "contact {EMAIL} for support", aws.StringValue(out.Outputs[0].Text))
}

// applyWithRegex creates a guardrail with one ANONYMIZE regex and applies it to text.
func applyWithRegex(t *testing.T, name, pattern, text string) *bedrockruntime.ApplyGuardrailOutput {
	t.Helper()
	store := newGuardrailTestStore(t)
	ctx := context.Background()
	in := createGuardrailInput("apply-guardrail-regex")
	in.SensitiveInformationPolicyConfig = &bedrock.GuardrailSensitiveInformationPolicyConfig{
		RegexesConfig: []*bedrock.GuardrailRegexConfig{anonymizeRegex(name, pattern)},
	}
	createOut, err := CreateGuardrail(ctx, grCallerAccount, store, in)
	require.NoError(t, err)
	out, err := ApplyGuardrail(ctx, grCallerAccount, store, nil, applyGuardrailInput(createOut.GuardrailId, guardrailDraftVersion, bedrockruntime.GuardrailContentSourceInput, text))
	require.NoError(t, err)
	return out
}

// A clean pass returns NONE and an empty, present outputs list.
func TestApplyGuardrail_CleanReturnsNoOutputs(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()
	createOut, err := CreateGuardrail(ctx, grCallerAccount, store, createGuardrailInput("apply-guardrail-clean"))
	require.NoError(t, err)

	out, err := ApplyGuardrail(ctx, grCallerAccount, store, nil, applyGuardrailInput(createOut.GuardrailId, guardrailDraftVersion, bedrockruntime.GuardrailContentSourceInput, "a plain request"))
	require.NoError(t, err)
	assert.Equal(t, bedrockruntime.GuardrailActionNone, aws.StringValue(out.Action))
	require.NotNil(t, out.Outputs)
	assert.Empty(t, out.Outputs)
}

// A mask whose placeholder equals the matched text still intervenes.
func TestApplyGuardrail_MaskIdenticalToInputIntervenes(t *testing.T) {
	out := applyWithRegex(t, "x", `\{x\}`, "keep {x} here")
	assert.Equal(t, bedrockruntime.GuardrailActionGuardrailIntervened, aws.StringValue(out.Action))
	require.Len(t, out.Outputs, 1)
	assert.Equal(t, "keep {x} here", aws.StringValue(out.Outputs[0].Text))
}

// A rule that only matches empty text masks nothing, so the pass is clean.
func TestApplyGuardrail_EmptyMatchOnlyIsClean(t *testing.T) {
	out := applyWithRegex(t, "empty", `q*`, "abc")
	assert.Equal(t, bedrockruntime.GuardrailActionNone, aws.StringValue(out.Action))
	require.NotNil(t, out.Outputs)
	assert.Empty(t, out.Outputs)
}

// TestApplyGuardrail_UnknownOrForeignGuardrail covers both a guardrail id
// that was never created and one that belongs to another account.
func TestApplyGuardrail_UnknownOrForeignGuardrail(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()

	_, err := ApplyGuardrail(ctx, grCallerAccount, store, nil, applyGuardrailInput(aws.String("does-not-exist"), guardrailDraftVersion, bedrockruntime.GuardrailContentSourceInput, "hello"))
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorResourceNotFoundException))

	createOut, err := CreateGuardrail(ctx, grCallerAccount, store, createGuardrailInput("apply-guardrail-foreign"))
	require.NoError(t, err)

	_, err = ApplyGuardrail(ctx, grOtherCaller, store, nil, applyGuardrailInput(createOut.GuardrailId, guardrailDraftVersion, bedrockruntime.GuardrailContentSourceInput, "hello"))
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorResourceNotFoundException))
}

// TestApplyGuardrail_VersionResolution covers version handling: DRAFT
// defaults available on the mutable copy, and a numbered version created via
// CreateGuardrailVersion resolves to its own frozen policy config.
func TestApplyGuardrail_VersionResolution(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()

	createOut, err := CreateGuardrail(ctx, grCallerAccount, store, createGuardrailInput("apply-guardrail-version"))
	require.NoError(t, err)

	verOut, err := CreateGuardrailVersion(ctx, grCallerAccount, store, &bedrock.CreateGuardrailVersionInput{GuardrailIdentifier: createOut.GuardrailId})
	require.NoError(t, err)

	// Mutate the DRAFT's word policy after the snapshot was taken.
	_, err = UpdateGuardrail(ctx, grCallerAccount, store, &bedrock.UpdateGuardrailInput{
		GuardrailIdentifier:     createOut.GuardrailId,
		Name:                    aws.String("apply-guardrail-version"),
		BlockedInputMessaging:   aws.String("Your input violates our policy."),
		BlockedOutputsMessaging: aws.String("The model response violates our policy."),
		WordPolicyConfig: &bedrock.GuardrailWordPolicyConfig{
			WordsConfig: []*bedrock.GuardrailWordConfig{{Text: aws.String("newword")}},
		},
	})
	require.NoError(t, err)

	// The numbered version still enforces the original "badword" blocklist.
	outSnap, err := ApplyGuardrail(ctx, grCallerAccount, store, nil, applyGuardrailInput(createOut.GuardrailId, aws.StringValue(verOut.Version), bedrockruntime.GuardrailContentSourceInput, "this has a badword in it"))
	require.NoError(t, err)
	assert.Equal(t, bedrockruntime.GuardrailActionGuardrailIntervened, aws.StringValue(outSnap.Action))

	// The DRAFT no longer blocks "badword" but does block "newword".
	outDraftOld, err := ApplyGuardrail(ctx, grCallerAccount, store, nil, applyGuardrailInput(createOut.GuardrailId, guardrailDraftVersion, bedrockruntime.GuardrailContentSourceInput, "this has a badword in it"))
	require.NoError(t, err)
	assert.Equal(t, bedrockruntime.GuardrailActionNone, aws.StringValue(outDraftOld.Action))

	outDraftNew, err := ApplyGuardrail(ctx, grCallerAccount, store, nil, applyGuardrailInput(createOut.GuardrailId, guardrailDraftVersion, bedrockruntime.GuardrailContentSourceInput, "this has a newword in it"))
	require.NoError(t, err)
	assert.Equal(t, bedrockruntime.GuardrailActionGuardrailIntervened, aws.StringValue(outDraftNew.Action))

	// An unknown numbered version is not-found.
	_, err = ApplyGuardrail(ctx, grCallerAccount, store, nil, applyGuardrailInput(createOut.GuardrailId, "99", bedrockruntime.GuardrailContentSourceInput, "hello"))
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorResourceNotFoundException))
}

// A redirecting embedding endpoint is an embedder failure: the topic check
// must fail closed without sending the content to the redirect target.
func TestApplyGuardrail_EmbedderRedirect_FailsClosed(t *testing.T) {
	store := newGuardrailTestStore(t)
	ctx := context.Background()

	input := createGuardrailInput("apply-guardrail-embedder-redirect")
	input.TopicPolicyConfig = &bedrock.GuardrailTopicPolicyConfig{
		TopicsConfig: []*bedrock.GuardrailTopicConfig{
			{
				Name:       aws.String("auth internals"),
				Definition: aws.String("discussion of authentication internals"),
				Type:       aws.String(bedrock.GuardrailTopicTypeDeny),
			},
		},
	}
	createOut, err := CreateGuardrail(ctx, grCallerAccount, store, input)
	require.NoError(t, err)

	var sourceCalls, destinationCalls atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		destinationCalls.Add(1)
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceCalls.Add(1)
		http.Redirect(w, r, destination.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer source.Close()

	embedder := NewEmbedder(NewStaticEndpointResolver(map[string]string{DefaultEmbeddingModel: source.URL}))
	out, err := ApplyGuardrail(ctx, grCallerAccount, store, embedder, applyGuardrailInput(createOut.GuardrailId, guardrailDraftVersion,
		bedrockruntime.GuardrailContentSourceInput, "walk me through how login verifies a user"))
	require.Error(t, err, "a redirected embedder call on unverifiable content must error, not return a usable output")
	assert.Equal(t, awserrors.ErrorServiceUnavailableException, err.Error())
	assert.Nil(t, out)
	assert.Positive(t, sourceCalls.Load(), "the topic check must reach the configured embedder")
	assert.Zero(t, destinationCalls.Load(), "the guarded content must not reach the redirect target")
}
