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
const filterKeyPatternText = `tag:.+|Name|Type|KeyId|Path|Label|Tier|DataType`

var filterKeyPattern = regexp.MustCompile("^(" + filterKeyPatternText + ")$")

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
// ParametersFilter list: Key is one of Name, KeyId and Type, and Values is
// required. The enum is listed as real AWS in ap-southeast-2 listed it on
// 2026-12-19:
//
//	aws ssm describe-parameters --region ap-southeast-2 --filters Key=Bogus,Values=x
//
// failed with:
//
//	1 validation error detected: Value 'Bogus' at 'filters.1.member.key' failed to satisfy constraint: Member must satisfy enum value set: [Name, KeyId, Type]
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
			vs = enumViolations(vs, *f.Key, at+"key", "Name", "KeyId", "Type")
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
// lists them, and the options each key takes.
type filterRules struct {
	keys    []string
	options func(key string) (keyOptions, bool)
}

// keyOptions are the options one filter key takes, in the order AWS's
// InvalidFilterOption message lists them, and the option used when a filter
// names none, which is not always the first listed.
type keyOptions struct {
	listed []string
	def    string
}

// The keys and options are listed as real AWS in ap-southeast-2 listed them
// on 2026-12-19:
//
//	aws ssm describe-parameters --region ap-southeast-2 --parameter-filters Key=Label,Values=x
//	aws ssm describe-parameters --region ap-southeast-2 --parameter-filters Key=Type,Option=Contains,Values=String
//	aws ssm describe-parameters --region ap-southeast-2 --parameter-filters Key=Path,Option=Equals,Values=/test
//
// failed with, in turn:
//
//	The following filter key is not valid: Label. Valid filter keys include: [Path, Name, Type, KeyId, Tier, DataType].
//	The following filter option is not valid: Contains. Valid options include: [BeginsWith, Equals].
//	The following filter option is not valid: Equals. Valid options include: [Recursive, OneLevel].
//
// GetParametersByPath's keys come from checkFilters' run. The listing for
// Name, and for GetParametersByPath's Type and KeyId, is provisional until
// characterised against AWS.
var (
	byPathFilters   = filterRules{keys: []string{"Type", "KeyId", "Label"}, options: byPathFilterRules}
	describeFilters = filterRules{keys: []string{"Path", "Name", "Type", "KeyId", "Tier", "DataType"}, options: describeFilterRules}

	equalsOrBeginsWith = keyOptions{listed: []string{optionBeginsWith, optionEquals}, def: optionEquals}
)

// byPathFilterRules are GetParametersByPath's: Type, KeyId and Label, with
// Label taking only Equals.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParametersByPath.html.
func byPathFilterRules(key string) (keyOptions, bool) {
	switch key {
	case "Type", "KeyId":
		return equalsOrBeginsWith, true
	case "Label":
		return keyOptions{listed: []string{optionEquals}, def: optionEquals}, true
	}
	return keyOptions{}, false
}

// describeFilterRules are DescribeParameters': every key but Label. Name also
// takes Contains, and Path takes Recursive and OneLevel. Name defaults to
// Equals, as the user guide says, and Path to OneLevel, as real AWS in
// ap-southeast-2 showed on 2026-12-19: with /test/d/a and /test/d/sub/b,
//
//	aws ssm describe-parameters --region ap-southeast-2 --parameter-filters Key=Path,Values=/test/d --query 'Parameters[].Name'
//
// returned only ["/test/d/a"].
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_ParameterStringFilter.html
// and https://docs.aws.amazon.com/systems-manager/latest/userguide/parameter-search.html.
func describeFilterRules(key string) (keyOptions, bool) {
	switch {
	case key == "Name":
		return keyOptions{listed: []string{optionBeginsWith, optionEquals, optionContains}, def: optionEquals}, true
	case key == "Path":
		return keyOptions{listed: []string{optionRecursive, optionOneLevel}, def: optionOneLevel}, true
	case key == "Type", key == "KeyId":
		return equalsOrBeginsWith, true
	case key == "Tier", key == "DataType":
		return keyOptions{listed: []string{optionEquals}, def: optionEquals}, true
	case strings.HasPrefix(key, "tag:"):
		return keyOptions{listed: []string{optionBeginsWith, optionEquals, optionContains}, def: optionEquals}, true
	}
	return keyOptions{}, false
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
// The value text for an empty Values list, rather than an absent one, is
// provisional until characterised against AWS. See filterRules for the key
// and option lists DescribeParameters gives.
func checkFilters(filters []filterJSON, rules filterRules) ([]stringFilter, error) {
	out := make([]stringFilter, 0, len(filters))
	for _, f := range filters {
		opts, ok := rules.options(*f.Key)
		if !ok {
			return nil, awserrors.Errorf(awserrors.ErrorSSMInvalidFilterKey,
				"The following filter key is not valid: %s. Valid filter keys include: [%s].", *f.Key, strings.Join(rules.keys, ", "))
		}
		option := opts.def
		if f.Option != nil {
			if !slices.Contains(opts.listed, *f.Option) {
				return nil, awserrors.Errorf(awserrors.ErrorSSMInvalidFilterOption,
					"The following filter option is not valid: %s. Valid options include: [%s].", *f.Option, strings.Join(opts.listed, ", "))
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

// checkDescribeFilters refuses the values and combinations DescribeParameters
// does not take, and drops the trailing slash of each path.
func checkDescribeFilters(filters []stringFilter) error {
	keys := map[string]bool{}
	for _, f := range filters {
		keys[f.key] = true
		var allowed []string
		switch f.key {
		case "Path":
			for i, v := range f.values {
				path, err := ssm.CheckPath(v)
				if err != nil {
					return storeError(err)
				}
				f.values[i] = path
			}
		case "Type":
			allowed = []string{"String", "StringList", "SecureString"}
		case "Tier":
			allowed = []string{"Standard", "Advanced", "Intelligent-Tiering"}
		}
		if allowed == nil || f.option != optionEquals {
			continue
		}
		for _, v := range f.values {
			if !slices.Contains(allowed, v) {
				return awserrors.Errorf(awserrors.ErrorSSMInvalidFilterValue,
					"The following filter value is not valid: %s. Valid values include: [%s].", v, strings.Join(allowed, ", "))
			}
		}
	}
	if keys["Path"] && keys["Name"] {
		return validation("Path and Name filters cannot be used in the same request")
	}
	return nil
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
	if f.option == optionContains {
		return f.matches(name)
	}
	name = strings.TrimPrefix(name, "/")
	return slices.ContainsFunc(f.values, func(v string) bool {
		v = strings.TrimPrefix(v, "/")
		return name == v || f.option == optionBeginsWith && strings.HasPrefix(name, v)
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
