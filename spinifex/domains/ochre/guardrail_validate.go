package ochre

import (
	"regexp"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/bedrock"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// AWS limits a sensitive information policy to 30 regex filters and each
// regex pattern to 500 characters.
const (
	maxGuardrailRegexes            = 30
	maxGuardrailRegexPatternLength = 500
)

// errUnsupportedGuardrail reports a guardrail setting the filter engine cannot
// enforce, so it is refused instead of being stored and silently ignored.
func errUnsupportedGuardrail(format string, args ...any) error {
	return awserrors.Errorf(awserrors.ErrorValidationException, "guardrail: "+format, args...)
}

// validGuardrailAction reports whether action is one the PII and regex filters enforce.
func validGuardrailAction(action string) bool {
	return action == bedrock.GuardrailSensitiveInformationActionBlock ||
		action == bedrock.GuardrailSensitiveInformationActionAnonymize
}

// validateGuardrailView refuses any policy setting the filter engine does not
// enforce. It runs before a draft is written or versioned, and again before a
// stored policy is applied.
func validateGuardrailView(view guardrailView) error {
	if view.ContentPolicy != nil {
		return errUnsupportedGuardrail("content filters are not supported")
	}
	if view.ContextualGroundingPolicy != nil {
		return errUnsupportedGuardrail("contextual grounding filters are not supported")
	}
	if w := view.WordPolicy; w != nil {
		if len(w.ManagedWordListsConfig) > 0 {
			return errUnsupportedGuardrail("managed word lists are not supported")
		}
		for _, word := range w.WordsConfig {
			if word == nil || aws.StringValue(word.Text) == "" {
				return errUnsupportedGuardrail("a custom word must have text")
			}
		}
	}
	if s := view.SensitiveInformationPolicy; s != nil {
		for _, e := range s.PiiEntitiesConfig {
			if e == nil {
				return errUnsupportedGuardrail("a PII entity must have a type and an action")
			}
			if builtinPIIPattern(aws.StringValue(e.Type)) == nil {
				return errUnsupportedGuardrail("PII type %q is not supported", aws.StringValue(e.Type))
			}
			if !validGuardrailAction(aws.StringValue(e.Action)) {
				return errUnsupportedGuardrail("PII action %q is not supported", aws.StringValue(e.Action))
			}
		}
		if len(s.RegexesConfig) > maxGuardrailRegexes {
			return errUnsupportedGuardrail("a guardrail allows at most %d regex filters", maxGuardrailRegexes)
		}
		for _, r := range s.RegexesConfig {
			if r == nil || aws.StringValue(r.Name) == "" || aws.StringValue(r.Pattern) == "" {
				return errUnsupportedGuardrail("a regex filter must have a name and a pattern")
			}
			if utf8.RuneCountInString(aws.StringValue(r.Pattern)) > maxGuardrailRegexPatternLength {
				return errUnsupportedGuardrail("regex filter %q has a pattern longer than %d characters", aws.StringValue(r.Name), maxGuardrailRegexPatternLength)
			}
			if _, err := regexp.Compile(aws.StringValue(r.Pattern)); err != nil {
				return errUnsupportedGuardrail("regex filter %q has an invalid pattern", aws.StringValue(r.Name))
			}
			if !validGuardrailAction(aws.StringValue(r.Action)) {
				return errUnsupportedGuardrail("regex action %q is not supported", aws.StringValue(r.Action))
			}
		}
	}
	if t := view.TopicPolicy; t != nil {
		for _, topic := range t.TopicsConfig {
			if topic == nil || aws.StringValue(topic.Name) == "" {
				return errUnsupportedGuardrail("a denied topic must have a name")
			}
			if aws.StringValue(topic.Type) != bedrock.GuardrailTopicTypeDeny {
				return errUnsupportedGuardrail("topic type %q is not supported", aws.StringValue(topic.Type))
			}
		}
	}
	return nil
}

// validateGuardrailExtras refuses the KMS key and tags, which guardrails do not store or use.
func validateGuardrailExtras(kmsKeyID *string, tags []*bedrock.Tag) error {
	if aws.StringValue(kmsKeyID) != "" {
		return errUnsupportedGuardrail("a KMS key is not supported")
	}
	if len(tags) > 0 {
		return errUnsupportedGuardrail("tags are not supported")
	}
	return nil
}

// guardrailViewStatus is READY for an enforceable view and FAILED for a stored
// view that holds a setting the filter engine cannot enforce.
func guardrailViewStatus(stored string, view guardrailView) string {
	if validateGuardrailView(view) != nil {
		return bedrock.GuardrailStatusFailed
	}
	return stored
}
