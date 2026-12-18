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

// tagPattern is the pattern the SSM reference gives both a tag's key and its
// value: letters, whitespace, numbers and _ . : / = + - @.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_Tag.html.
var tagPattern = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]*$`)

// ErrInvalidTag is a tag key or value outside the length or pattern the SSM
// reference gives the Tag shape. A request that fails a shape's constraints is
// answered with ValidationException.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/CommonErrors.html.
var ErrInvalidTag = errors.New("tag key or value is not valid")

// Errors returned for a name SSM refuses. ErrNameHasSpaces is the one whose
// wire code the AWS reference names, ValidationException; the others are
// provisionally ParameterPatternMismatchException and
// HierarchyLevelLimitExceededException until characterised against AWS.
var (
	ErrInvalidName                 = errors.New("parameter name is not valid")
	ErrNameHasSpaces               = errors.New("parameter name contains spaces")
	ErrHierarchyLevelLimitExceeded = errors.New("parameter hierarchy is deeper than 15 levels")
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
	case path == "", strings.ContainsFunc(name, invalidNameRune):
		return "", ErrInvalidName
	case hasReservedPrefix(path):
		return "", ErrInvalidName
	// A name in a hierarchy needs its leading slash: MyParameter3/L1 is not
	// fully qualified.
	case !strings.HasPrefix(name, "/") && strings.Contains(path, "/"):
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
// is not checked as CheckName does, because reads reach names no caller can
// create; a name SSM would refuse simply resolves to nothing.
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
	if strings.TrimPrefix(name, "/") == "" {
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

// CheckTags returns ErrInvalidTag unless every key and value meets the Tag
// shape's constraints.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_Tag.html.
func CheckTags(tags map[string]string) error {
	for k, v := range tags {
		if !validTagKey(k) || !validTagValue(v) {
			return ErrInvalidTag
		}
	}
	return nil
}

// CheckTagKeys returns ErrInvalidTag unless every key meets the constraints
// RemoveTagsFromResource gives TagKeys, which are a tag key's.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_RemoveTagsFromResource.html.
func CheckTagKeys(keys []string) error {
	for _, k := range keys {
		if !validTagKey(k) {
			return ErrInvalidTag
		}
	}
	return nil
}

func validTagKey(k string) bool {
	n := utf8.RuneCountInString(k)
	return n >= 1 && n <= maxTagKeyLength && tagPattern.MatchString(k)
}

func validTagValue(v string) bool {
	return utf8.RuneCountInString(v) <= maxTagValueLength && tagPattern.MatchString(v)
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
