package ssm

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
)

// maxNameLength is the longest name SSM accepts, counted together with the
// ARN that precedes it: the 45 characters of
// arn:aws:ssm:us-east-2:111122223333:parameter/ count towards it.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/what-is-a-parameter.html.
const maxNameLength = 1011

// maxHierarchyLevels is the deepest a name's hierarchy may go. Each
// slash-separated part of a name is one level, so
// /Level-1/L2/.../L14/parameter-name is the deepest name SSM allows.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/what-is-a-parameter.html.
const maxHierarchyLevels = 15

// maxLabelLength is the longest label SSM attaches.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/sysman-paramstore-labels.html.
const maxLabelLength = 100

// maxTagKeyLength and maxTagValueLength bound a tag's key and value, counted
// in characters. A key is at least one character; a value may be empty.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_Tag.html.
const (
	maxTagKeyLength   = 128
	maxTagValueLength = 256
)

// tagPatternText is the pattern the SSM reference gives both a tag's key and
// its value: letters, whitespace, numbers and _ . : / = + - @. AWS quotes it
// verbatim when a tag fails it.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_Tag.html.
const tagPatternText = `^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$`

var tagPattern = regexp.MustCompile(tagPatternText)

// Tag is one key and value, in the order the request listed it.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_Tag.html.
type Tag struct {
	Key   string
	Value string
}

// ValidationError is a request that fails the constraints of the SSM API's
// shapes. AWS answers it with ValidationException and the message Error
// returns, naming every value that failed, where it sits in the request and
// the constraint it broke.
//
// The message was captured from put-parameter against real AWS in
// ap-southeast-2 on 2026-12-18:
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/badtag --type String --value v --tags 'Key=k#,Value=v'
//	aws ssm put-parameter --region ap-southeast-2 --name /test/badtag --type String --value v --tags "Key=$(printf '%0129d' 0),Value=v"
//	aws ssm put-parameter --region ap-southeast-2 --name /test/badtag --type String --value v --tags "Key=k,Value=$(printf '%0257d' 0)"
//
// failed with, in turn (the long values shortened here):
//
//	1 validation error detected: Value 'k#' at 'tags.1.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$
//	1 validation error detected: Value '000…000' at 'tags.1.member.key' failed to satisfy constraint: Member must have length less than or equal to 128
//	1 validation error detected: Value '000…000' at 'tags.1.member.value' failed to satisfy constraint: Member must have length less than or equal to 256
//
// and a delete-parameter afterwards found nothing. A second run the same day
// showed how several failures are reported:
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/badtag --type String --value v --tags "Key=k#,Value=$(printf '%0257d' 0)"
//	aws ssm put-parameter --region ap-southeast-2 --name /test/badtag --type String --value v --tags "Key=k,Value=$(printf '%0256d' 0)#"
//	aws ssm remove-tags-from-resource --region ap-southeast-2 --resource-type Parameter --resource-id /test/badtag --tag-keys 'k#'
//
// failed with, in turn:
//
//	2 validation errors detected: Value '000…000' at 'tags.1.member.value' failed to satisfy constraint: Member must have length less than or equal to 256; Value 'k#' at 'tags.1.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$
//	2 validation errors detected: Value '000…000#' at 'tags.1.member.value' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$; Value '000…000#' at 'tags.1.member.value' failed to satisfy constraint: Member must have length less than or equal to 256
//	1 validation error detected: Value at 'tagKeys' failed to satisfy constraint: Member must satisfy constraint: [Member must have length less than or equal to 128, Member must have length greater than or equal to 1, Member must satisfy regular expression pattern: ^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$]
//
// A third run showed failures in different tags reported in request order:
//
//	aws ssm put-parameter --region ap-southeast-2 --name /test/badtag --type String --value v --tags 'Key=a#,Value=v' 'Key=b#,Value=v'
//
// failed with:
//
//	2 validation errors detected: Value 'a#' at 'tags.1.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$; Value 'b#' at 'tags.2.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$
//
// So tags are reported in request order; within a tag, its value before its
// key; on one value, a pattern failure before a length failure; and a bad
// TagKeys entry as one failure of the whole list, with no value quoted. Each
// order was seen in one run.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/CommonErrors.html.
type ValidationError struct {
	Violations []Violation
}

// Violation is one value that failed one constraint. Constraint is the text
// that follows "Member must", or with Predicate set the text that follows
// "Member ", as in AWS's "Member is not a valid resourceType". OmitValue
// leaves the value out of the message, as AWS does for a list whose members
// failed; Null reports a required member the request left out as "Value
// null", provisionally until characterised against AWS.
type Violation struct {
	Value      string
	Location   string
	Constraint string
	Predicate  bool
	OmitValue  bool
	Null       bool
}

func (e *ValidationError) Error() string {
	head := "1 validation error detected: "
	if len(e.Violations) != 1 {
		head = strconv.Itoa(len(e.Violations)) + " validation errors detected: "
	}
	parts := make([]string, len(e.Violations))
	for i, v := range e.Violations {
		value := "Value '" + v.Value + "'"
		switch {
		case v.OmitValue:
			value = "Value"
		case v.Null:
			value = "Value null"
		}
		member := "Member must " + v.Constraint
		if v.Predicate {
			member = "Member " + v.Constraint
		}
		parts[i] = value + " at '" + v.Location + "' failed to satisfy constraint: " + member
	}
	return head + strings.Join(parts, "; ")
}

// Errors returned for a name SSM refuses. AWS answers ErrInvalidName and
// ErrNameHasSpaces with a ValidationException and InvalidNameMessage, and
// ErrNameNotFullyQualified with one and NotFullyQualifiedMessage; see
// InvalidNameMessage. ErrHierarchyLevelLimitExceeded is provisionally
// HierarchyLevelLimitExceededException until characterised against AWS.
var (
	ErrInvalidName                 = errors.New("parameter name is not valid")
	ErrNameHasSpaces               = errors.New("parameter name contains spaces")
	ErrNameNotFullyQualified       = errors.New("parameter name in a hierarchy has no leading slash")
	ErrHierarchyLevelLimitExceeded = errors.New("parameter hierarchy is deeper than 15 levels")
)

// InvalidNameMessage and NotFullyQualifiedMessage are the messages AWS sends
// with the ValidationException for a name it refuses. They were captured
// from real AWS in ap-southeast-2 on 2026-12-19 (account shown as
// 111122223333):
//
//	aws ssm put-parameter --region ap-southeast-2 --name '/test/bad#' --type String --value v
//	aws ssm get-parameter --region ap-southeast-2 --name '/test/a b'
//	aws ssm put-parameter --region ap-southeast-2 --name arn:aws:ssm:ap-southeast-2:111122223333:parameter/test/viaarn --type String --value v
//
// The first two failed with InvalidNameMessage, the third with
// NotFullyQualifiedMessage. The ARN holds a colon, which no name may, so AWS
// tests for the leading slash before it tests the characters. The message
// for a reserved prefix, an empty name and an overlong name is assumed to be
// InvalidNameMessage, provisionally until characterised against AWS.
const (
	InvalidNameMessage       = `Parameter name: can't be prefixed with "ssm" (case-insensitive). If formed as a path, it can consist of sub-paths divided by slash symbol; each sub-path can be formed as a mix of letters, numbers and the following 3 symbols .-_`
	NotFullyQualifiedMessage = "Parameter name must be a fully qualified name."
)

// CheckName returns the name PutParameter would create, or the reason SSM
// refuses it. SSM removes spaces at either end of a name and refuses any
// between characters.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_PutParameter.html.
func CheckName(region, account, name string) (string, error) {
	name = strings.Trim(name, " ")
	path := strings.TrimPrefix(name, "/")
	switch {
	case strings.Contains(name, " "):
		return "", ErrNameHasSpaces
	// A name in a hierarchy needs its leading slash: MyParameter3/L1 is not
	// fully qualified. AWS tests this before the characters; see
	// InvalidNameMessage.
	case !strings.HasPrefix(name, "/") && strings.Contains(path, "/"):
		return "", ErrNameNotFullyQualified
	case path == "", strings.ContainsFunc(name, invalidNameRune):
		return "", ErrInvalidName
	case hasReservedPrefix(path):
		return "", ErrInvalidName
	case len(arn.FormatSSMParameter(region, account, name)) > maxNameLength:
		return "", ErrInvalidName
	case strings.Count(path, "/")+1 > maxHierarchyLevels:
		return "", ErrHierarchyLevelLimitExceeded
	}
	return name, nil
}

// ParseReference splits the name GetParameter takes into the parameter name
// and the version or label it selects, given as name:version or name:label.
// The name may also be the ARN of one of the caller's own parameters. A name
// is checked only for its characters, not as CheckName checks it, because
// reads reach names no caller can create, such as the reserved /aws/ public
// parameters. A bad character is ErrInvalidName, as real AWS in
// ap-southeast-2 answered on 2026-12-19:
//
//	aws ssm get-parameter --region ap-southeast-2 --name '/test/bad#'
//
// failed with a ValidationException and InvalidNameMessage.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParameter.html.
func ParseReference(region, account, ref string) (string, Selector, error) {
	name := strings.Trim(ref, " ")
	if strings.Contains(name, " ") {
		return "", Selector{}, ErrNameHasSpaces
	}
	if strings.HasPrefix(name, "arn:") {
		service, r, a, resource, ok := arn.Split(name)
		rest, isParameter := strings.CutPrefix(resource, "parameter/")
		if !ok || service != "ssm" || !isParameter {
			return "", Selector{}, ErrInvalidName
		}
		// Parameters shared from another account are not supported, so an
		// ARN outside the caller's account and Region names nothing.
		if r != region || a != account {
			return "", Selector{}, ErrParameterNotFound
		}
		name = "/" + rest
	}
	var sel Selector
	if i := strings.LastIndexByte(name, ':'); i >= 0 {
		name, sel = name[:i], selectorFor(name[i+1:])
		if sel == (Selector{}) {
			return "", Selector{}, ErrParameterVersionNotFound
		}
	}
	if strings.TrimPrefix(name, "/") == "" || strings.ContainsFunc(name, invalidNameRune) {
		return "", Selector{}, ErrInvalidName
	}
	return name, sel, nil
}

// selectorFor reads s as a version number when it is all digits, and as a
// label otherwise. Version zero, or one past int64, selects nothing.
func selectorFor(s string) Selector {
	if s != "" && strings.Trim(s, "0123456789") == "" {
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil || v == 0 {
			return Selector{}
		}
		return Selector{Version: v}
	}
	return Selector{Label: s}
}

// CheckLabels splits labels into those SSM attaches and those it reports as
// InvalidLabels: a label is 1 to 100 letters, digits, periods, hyphens or
// underscores, and does not begin with a digit, aws or ssm.
//
// See https://docs.aws.amazon.com/systems-manager/latest/userguide/sysman-paramstore-labels.html.
func CheckLabels(labels []string) (valid, invalid []string) {
	for _, l := range labels {
		if validLabel(l) {
			valid = append(valid, l)
		} else {
			invalid = append(invalid, l)
		}
	}
	return valid, invalid
}

func validLabel(l string) bool {
	switch {
	case l == "", len(l) > maxLabelLength:
		return false
	case l[0] >= '0' && l[0] <= '9':
		return false
	case hasReservedPrefix(l):
		return false
	}
	return !strings.ContainsFunc(l, func(r rune) bool { return r == '/' || invalidNameRune(r) })
}

// CheckTags returns a *ValidationError naming every key and value that fails
// the Tag shape's constraints, located as PutParameter and AddTagsToResource
// locate them: tags.N.member.key and tags.N.member.value, N counting from 1.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_Tag.html.
func CheckTags(tags []Tag) error {
	var vs []Violation
	for i, t := range tags {
		vs = append(vs, TagViolations(i, &t.Key, &t.Value)...)
	}
	return validationErr(vs)
}

// TagViolations returns the violations of the tag at index i of a request's
// tags: its value's before its key's, as AWS reports them. A nil key or value
// is one the request left out.
func TagViolations(i int, key, value *string) []Violation {
	at := "tags." + strconv.Itoa(i+1) + ".member."
	var vs []Violation
	if value == nil {
		vs = append(vs, Violation{Location: at + "value", Constraint: "not be null", Null: true})
	} else {
		vs = appendTagViolations(vs, *value, at+"value", 0, maxTagValueLength)
	}
	if key == nil {
		vs = append(vs, Violation{Location: at + "key", Constraint: "not be null", Null: true})
	} else {
		vs = appendTagViolations(vs, *key, at+"key", 1, maxTagKeyLength)
	}
	return vs
}

// tagKeysConstraint is what AWS reports when any of RemoveTagsFromResource's
// TagKeys fails: every constraint a key carries, whichever one failed.
const tagKeysConstraint = "satisfy constraint: [Member must have length less than or equal to 128, Member must have length greater than or equal to 1, Member must satisfy regular expression pattern: " + tagPatternText + "]"

// CheckTagKeys returns a *ValidationError if any key fails the constraints
// RemoveTagsFromResource gives TagKeys, which are a tag key's. AWS reports
// that as one failure of the whole list, with no value quoted.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_RemoveTagsFromResource.html.
func CheckTagKeys(keys []string) error {
	for _, k := range keys {
		if len(appendTagViolations(nil, k, "", 1, maxTagKeyLength)) > 0 {
			return &ValidationError{Violations: []Violation{{Location: "tagKeys", Constraint: tagKeysConstraint, OmitValue: true}}}
		}
	}
	return nil
}

func appendTagViolations(vs []Violation, s, location string, minLen, maxLen int) []Violation {
	if !tagPattern.MatchString(s) {
		vs = append(vs, Violation{Value: s, Location: location, Constraint: "satisfy regular expression pattern: " + tagPatternText})
	}
	switch n := utf8.RuneCountInString(s); {
	case n < minLen:
		vs = append(vs, Violation{Value: s, Location: location, Constraint: "have length greater than or equal to " + strconv.Itoa(minLen)})
	case n > maxLen:
		vs = append(vs, Violation{Value: s, Location: location, Constraint: "have length less than or equal to " + strconv.Itoa(maxLen)})
	}
	return vs
}

func validationErr(vs []Violation) error {
	if len(vs) == 0 {
		return nil
	}
	return &ValidationError{Violations: vs}
}

// invalidNameRune reports a rune outside a-zA-Z0-9_.- and the slash.
func invalidNameRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return false
	}
	return !strings.ContainsRune("_.-/", r)
}

// hasReservedPrefix reports a name or label beginning with aws or ssm, in any
// case. For a name it applies after the leading slash, so /aws/testparam1 is
// refused too.
func hasReservedPrefix(s string) bool {
	lower := strings.ToLower(s)
	return strings.HasPrefix(lower, "aws") || strings.HasPrefix(lower, "ssm")
}
