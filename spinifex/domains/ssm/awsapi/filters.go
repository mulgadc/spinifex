package awsapi

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// filterKeyPatternText is the pattern the reference gives a
// ParameterStringFilter's Key.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_ParameterStringFilter.html.
const filterKeyPatternText = `^(tag:.+|Name|Type|KeyId|Path|Label|Tier|DataType)$`

var filterKeyPattern = regexp.MustCompile(filterKeyPatternText)

// Filter options the reference names for ParameterStringFilter.
const (
	optionEquals     = "Equals"
	optionBeginsWith = "BeginsWith"
	optionContains   = "Contains"
	optionRecursive  = "Recursive"
	optionOneLevel   = "OneLevel"
)

// filterJSON is SSM's ParameterStringFilter.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_ParameterStringFilter.html.
type filterJSON struct {
	Key    *string   `json:"Key"`
	Option *string   `json:"Option"`
	Values *[]string `json:"Values"`
}

// legacyFilterJSON is SSM's deprecated ParametersFilter, which DescribeParameters
// still accepts as Filters.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_ParametersFilter.html.
type legacyFilterJSON struct {
	Key    *string   `json:"Key"`
	Values *[]string `json:"Values"`
}

// stringFilter is a checked filter: Option defaults to Equals.
type stringFilter struct {
	key    string
	option string
	values []string
}

// filterViolations appends the shape violations of a ParameterStringFilter
// list at location. Within one filter its values are checked before its key
// and its key before its option, the order a 16-bucket Java HashMap holds
// those member names in; see putParameterInput.check. The wording for a
// values list of the wrong size or with a bad entry is provisional until
// characterised against AWS.
func filterViolations(vs []ssm.Violation, location string, filters []filterJSON) []ssm.Violation {
	for i, f := range filters {
		at := location + "." + strconv.Itoa(i+1) + ".member."
		if f.Values != nil {
			vs = valuesViolations(vs, at+"values", *f.Values)
		}
		if f.Key == nil {
			vs = append(vs, nullViolation(at+"key"))
		} else {
			if !filterKeyPattern.MatchString(*f.Key) {
				vs = append(vs, ssm.Violation{Value: *f.Key, Location: at + "key", Constraint: "satisfy regular expression pattern: " + filterKeyPatternText})
			}
			vs = lengthViolations(vs, *f.Key, at+"key", 1, 132)
		}
		if f.Option != nil {
			vs = lengthViolations(vs, *f.Option, at+"option", 1, 10)
		}
	}
	return vs
}

// legacyFilterViolations appends the shape violations of a deprecated
// ParametersFilter list: Key is one of Name, Type and KeyId, and Values is
// required. The enum's listing order is provisional until characterised
// against AWS.
func legacyFilterViolations(vs []ssm.Violation, filters []legacyFilterJSON) []ssm.Violation {
	for i, f := range filters {
		at := "filters." + strconv.Itoa(i+1) + ".member."
		if f.Values == nil {
			vs = append(vs, nullViolation(at+"values"))
		} else {
			vs = valuesViolations(vs, at+"values", *f.Values)
		}
		if f.Key == nil {
			vs = append(vs, nullViolation(at+"key"))
		} else {
			vs = enumViolations(vs, *f.Key, at+"key", "Name", "Type", "KeyId")
		}
	}
	return vs
}

// valuesViolations appends the violations of a filter's Values: one to fifty
// entries of 1 to 1024 characters.
func valuesViolations(vs []ssm.Violation, location string, values []string) []ssm.Violation {
	if len(values) < 1 || len(values) > 50 {
		limit := "less than or equal to 50"
		if len(values) < 1 {
			limit = "greater than or equal to 1"
		}
		vs = append(vs, ssm.Violation{Value: "[" + strings.Join(values, ", ") + "]", Location: location, Constraint: "have length " + limit})
	}
	for _, v := range values {
		if n := utf8.RuneCountInString(v); n < 1 || n > 1024 {
			return append(vs, ssm.Violation{Location: location, OmitValue: true,
				Constraint: "satisfy constraint: [Member must have length less than or equal to 1024, Member must have length greater than or equal to 1]"})
		}
	}
	return vs
}

// filterRules are the keys an action accepts, as its InvalidFilterKey message
// lists them, and the options each key takes. The first option listed is the
// default.
type filterRules struct {
	keys    []string
	options func(key string) (options []string, ok bool)
}

var (
	byPathFilters   = filterRules{keys: []string{"Type", "KeyId", "Label"}, options: byPathFilterRules}
	describeFilters = filterRules{keys: []string{"Name", "Type", "KeyId", "Path", "Tier", "DataType", "tag"}, options: describeFilterRules}
)

// byPathFilterRules are GetParametersByPath's: Type, KeyId and Label, with
// Label taking only Equals.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParametersByPath.html.
func byPathFilterRules(key string) ([]string, bool) {
	switch key {
	case "Type", "KeyId":
		return []string{optionEquals, optionBeginsWith}, true
	case "Label":
		return []string{optionEquals}, true
	}
	return nil, false
}

// describeFilterRules are DescribeParameters': every key but Label. Name also
// takes Contains, and Path takes Recursive and OneLevel, OneLevel by default
// provisionally until characterised against AWS. Name defaults to Equals, as
// the user guide says.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_ParameterStringFilter.html
// and https://docs.aws.amazon.com/systems-manager/latest/userguide/parameter-search.html.
func describeFilterRules(key string) ([]string, bool) {
	switch {
	case key == "Name":
		return []string{optionEquals, optionBeginsWith, optionContains}, true
	case key == "Path":
		return []string{optionOneLevel, optionRecursive}, true
	case key == "Type", key == "KeyId", key == "Tier", key == "DataType", strings.HasPrefix(key, "tag:"):
		return []string{optionEquals, optionBeginsWith}, true
	}
	return nil, false
}

// checkFilters resolves filters under rules: a key the action does not take
// is InvalidFilterKey, an option the key does not take InvalidFilterOption,
// and a filter with no values, except a tag filter, InvalidFilterValue. The
// messages were captured from real AWS in ap-southeast-2 on 2026-12-19:
//
//	aws ssm get-parameters-by-path --region ap-southeast-2 --path /test/p --parameter-filters Key=Name,Values=x
//	aws ssm get-parameters-by-path --region ap-southeast-2 --path /test/p --parameter-filters Key=Label,Option=BeginsWith,Values=c
//	aws ssm get-parameters-by-path --region ap-southeast-2 --path /test/p --parameter-filters Key=Type
//
// failed with, in turn:
//
//	An error occurred (InvalidFilterKey) ...: The following filter key is not valid: Name. Valid filter keys include: [Type, KeyId, Label].
//	An error occurred (InvalidFilterOption) ...: The following filter option is not valid: BeginsWith. Valid options include: [Equals].
//	An error occurred (InvalidFilterValue) ...: The following filter values are missing : null for filter key Type.
//
// The key list DescribeParameters gives, the option list for a key taking
// more than one, and the value text for an empty Values list rather than an
// absent one are provisional until characterised against AWS.
func checkFilters(filters []filterJSON, rules filterRules) ([]stringFilter, error) {
	out := make([]stringFilter, 0, len(filters))
	for _, f := range filters {
		options, ok := rules.options(*f.Key)
		if !ok {
			return nil, awserrors.Errorf(awserrors.ErrorSSMInvalidFilterKey,
				"The following filter key is not valid: %s. Valid filter keys include: [%s].", *f.Key, strings.Join(rules.keys, ", "))
		}
		option := options[0]
		if f.Option != nil {
			if !slices.Contains(options, *f.Option) {
				return nil, awserrors.Errorf(awserrors.ErrorSSMInvalidFilterOption,
					"The following filter option is not valid: %s. Valid options include: [%s].", *f.Option, strings.Join(options, ", "))
			}
			option = *f.Option
		}
		var values []string
		if f.Values != nil {
			values = *f.Values
		}
		if len(values) == 0 && !strings.HasPrefix(*f.Key, "tag:") {
			missing := "null"
			if f.Values != nil {
				missing = "[]"
			}
			return nil, awserrors.Errorf(awserrors.ErrorSSMInvalidFilterValue,
				"The following filter values are missing : %s for filter key %s.", missing, *f.Key)
		}
		out = append(out, stringFilter{key: *f.Key, option: option, values: values})
	}
	return out, nil
}

// matches reports whether s satisfies the filter's option for any of its
// values.
func (f stringFilter) matches(s string) bool {
	return slices.ContainsFunc(f.values, func(v string) bool {
		switch f.option {
		case optionBeginsWith:
			return strings.HasPrefix(s, v)
		case optionContains:
			return strings.Contains(s, v)
		}
		return s == v
	})
}

// matchesName is matches for a Name filter. With Equals a root name matches
// with or without its leading slash, as SSM finds the parameter either way:
// on real AWS in ap-southeast-2 on 2026-12-19, a parameter created as test-x
// was listed by DescribeParameters for both Values=test-x and Values=/test-x.
// BeginsWith and Contains compare the created name as it is, provisionally
// until characterised against AWS.
func (f stringFilter) matchesName(name string) bool {
	if f.option != optionEquals {
		return f.matches(name)
	}
	return slices.ContainsFunc(f.values, func(v string) bool {
		return strings.TrimPrefix(v, "/") == strings.TrimPrefix(name, "/")
	})
}

// underPath reports whether name sits under the filter's path: one level
// below it, or with Recursive at any depth.
func (f stringFilter) underPath(name string) bool {
	return slices.ContainsFunc(f.values, func(v string) bool {
		prefix := strings.TrimSuffix(v, "/") + "/"
		rest, ok := strings.CutPrefix(name, prefix)
		if !ok || rest == "" {
			return false
		}
		return f.option == optionRecursive || !strings.Contains(rest, "/")
	})
}
