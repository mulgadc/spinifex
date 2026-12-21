package agent

import (
	"fmt"
	"strconv"
	"strings"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
)

// compileKBFilter turns a validated filter tree into one jsonpath predicate over
// the metadata column, or "" for no filter. Every key and string is written as a
// jsonpath string literal, so a value can only ever be data in the predicate.
// A missing key never matches, as with the SQL comparisons it replaces; equals,
// in and the comparisons are typed, so the string "5" does not equal the number 5.
func compileKBFilter(f *rdsinstance.KnowledgeBaseFilter) (string, error) {
	if f == nil {
		return "", nil
	}
	if err := f.Validate(); err != nil {
		return "", err
	}
	return compileKBFilterNode(f)
}

func compileKBFilterNode(f *rdsinstance.KnowledgeBaseFilter) (string, error) {
	switch f.Op {
	case rdsinstance.KBFilterAndAll, rdsinstance.KBFilterOrAll:
		joiner := " && "
		if f.Op == rdsinstance.KBFilterOrAll {
			joiner = " || "
		}
		parts := make([]string, len(f.Children))
		for i, child := range f.Children {
			part, err := compileKBFilterNode(child)
			if err != nil {
				return "", err
			}
			parts[i] = part
		}
		return "(" + strings.Join(parts, joiner) + ")", nil
	}

	key := "$" + jsonpathKey(f.Key)
	switch f.Op {
	case rdsinstance.KBFilterEquals, rdsinstance.KBFilterNotEquals:
		value, err := jsonpathScalar(f.Value)
		if err != nil {
			return "", err
		}
		op := " == "
		if f.Op == rdsinstance.KBFilterNotEquals {
			op = " != "
		}
		return key + op + value, nil
	case rdsinstance.KBFilterGreaterThan, rdsinstance.KBFilterGreaterThanOrEqual,
		rdsinstance.KBFilterLessThan, rdsinstance.KBFilterLessThanOrEqual:
		number, _ := rdsinstance.KnowledgeBaseFilterNumber(f.Value)
		op := map[string]string{
			rdsinstance.KBFilterGreaterThan: " > ", rdsinstance.KBFilterGreaterThanOrEqual: " >= ",
			rdsinstance.KBFilterLessThan: " < ", rdsinstance.KBFilterLessThanOrEqual: " <= ",
		}[f.Op]
		return key + op + strconv.FormatFloat(number, 'f', -1, 64), nil
	case rdsinstance.KBFilterIn, rdsinstance.KBFilterNotIn:
		list, _ := f.Value.([]any)
		parts := make([]string, len(list))
		for i, item := range list {
			value, err := jsonpathScalar(item)
			if err != nil {
				return "", err
			}
			parts[i] = key + " == " + value
		}
		anyOf := "(" + strings.Join(parts, " || ") + ")"
		if f.Op == rdsinstance.KBFilterIn {
			return anyOf, nil
		}
		// A row without the key is not "not in" the list, as with the SQL form.
		return "(exists(" + key + ") && !" + anyOf + ")", nil
	case rdsinstance.KBFilterStartsWith:
		text, err := filterText(f)
		if err != nil {
			return "", err
		}
		return key + " starts with " + jsonpathString(text), nil
	case rdsinstance.KBFilterStringContains:
		text, err := filterText(f)
		if err != nil {
			return "", err
		}
		return key + " like_regex " + jsonpathString(regexpEscape(text)), nil
	case rdsinstance.KBFilterListContains:
		text, err := filterText(f)
		if err != nil {
			return "", err
		}
		return "exists(" + key + "[*] ? (@ == " + jsonpathString(text) + "))", nil
	}
	return "", fmt.Errorf("unknown knowledge base filter operator %q", f.Op)
}

func filterText(f *rdsinstance.KnowledgeBaseFilter) (string, error) {
	text, ok := f.Value.(string)
	if !ok {
		return "", fmt.Errorf("knowledge base filter operator %q needs a string value", f.Op)
	}
	return text, nil
}

func jsonpathKey(key string) string { return "." + jsonpathString(key) }

func jsonpathScalar(v any) (string, error) {
	switch t := v.(type) {
	case string:
		return jsonpathString(t), nil
	case bool:
		return strconv.FormatBool(t), nil
	}
	if number, ok := rdsinstance.KnowledgeBaseFilterNumber(v); ok {
		return strconv.FormatFloat(number, 'f', -1, 64), nil
	}
	return "", fmt.Errorf("knowledge base filter value %v is not a string, bool or number", v)
}

// A jsonpath string literal: backslash, quote and control characters escaped, so
// nothing in s can end the literal.
func jsonpathString(s string) string {
	var out strings.Builder
	out.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '\\' || r == '"':
			out.WriteByte('\\')
			out.WriteRune(r)
		case r < 0x20 || r == 0x7f || r == 0x2028 || r == 0x2029:
			fmt.Fprintf(&out, `\u%04x`, r)
		default:
			out.WriteRune(r)
		}
	}
	out.WriteByte('"')
	return out.String()
}

// Escapes the characters a regular expression gives meaning to, so like_regex
// matches the text literally.
func regexpEscape(s string) string {
	var out strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`\.^$|?*+()[]{}-`, r) {
			out.WriteByte('\\')
		}
		out.WriteRune(r)
	}
	return out.String()
}
