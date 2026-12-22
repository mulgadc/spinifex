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

// legacyFilterJSON is SSM's deprecated ParametersFilter, which
// DescribeParameters still accepts as Filters.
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
// list at location.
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
// required.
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

// The keys and options are in the order AWS lists them in its messages.
var (
	byPathFilters   = filterRules{keys: []string{"Type", "KeyId", "Label"}, options: byPathFilterRules}
	describeFilters = filterRules{keys: []string{"Path", "Name", "Type", "KeyId", "Tier", "DataType"}, options: describeFilterRules}

	equalsOrBeginsWith = keyOptions{listed: []string{optionBeginsWith, optionEquals}, def: optionEquals}
)

// byPathFilterRules are GetParametersByPath's: Type, KeyId and Label, with
// Label taking only Equals.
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
// takes Contains, and Path takes Recursive and OneLevel.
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
// and a filter with no values, except a tag filter, InvalidFilterValue.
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

// matchesName is matches for a Name filter.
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
