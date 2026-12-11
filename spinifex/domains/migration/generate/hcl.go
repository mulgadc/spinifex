package generate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// quote renders s as an HCL string literal. Template sequences are escaped so
// a value is never read as an interpolation.
func quote(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) //nolint:errchkjson // a string always encodes
	q := strings.TrimSuffix(buf.String(), "\n")
	q = strings.ReplaceAll(q, "${", "$${")
	return strings.ReplaceAll(q, "%{", "%%{")
}

// tagsHCL renders a string map in key order.
func tagsHCL(m map[string]string, indent int) string {
	if len(m) == 0 {
		return "{}"
	}
	pad := strings.Repeat(" ", indent+2)
	var b strings.Builder
	b.WriteString("{\n")
	for _, k := range slices.Sorted(maps.Keys(m)) {
		fmt.Fprintf(&b, "%s%s = %s\n", pad, quote(k), quote(m[k]))
	}
	b.WriteString(strings.Repeat(" ", indent) + "}")
	return b.String()
}

// valueHCL renders a decoded JSON value as an HCL expression.
func valueHCL(v any, indent int) string {
	pad := strings.Repeat(" ", indent+2)
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case string:
		return quote(x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = valueHCL(e, indent)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		if len(x) == 0 {
			return "{}"
		}
		var b strings.Builder
		b.WriteString("{\n")
		for _, k := range slices.Sorted(maps.Keys(x)) {
			fmt.Fprintf(&b, "%s%s = %s\n", pad, quote(k), valueHCL(x[k], indent+2))
		}
		b.WriteString(strings.Repeat(" ", indent) + "}")
		return b.String()
	default:
		return quote(fmt.Sprint(x))
	}
}

// policyHCL renders a JSON policy document as jsonencode(...), with the
// source account in ARNs replaced by the target account.
func policyHCL(doc, srcAccount, dstAccount string, indent int) (string, error) {
	if srcAccount != "" && dstAccount != "" {
		doc = strings.ReplaceAll(doc, ":"+srcAccount+":", ":"+dstAccount+":")
	}
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", fmt.Errorf("policy document: %w", err)
	}
	return "jsonencode(" + valueHCL(v, indent) + ")", nil
}

var nonIdent = regexp.MustCompile(`[^a-zA-Z0-9_]+`)

// ident turns a name into a Terraform identifier.
func ident(s string) string {
	s = strings.Trim(strings.ToLower(nonIdent.ReplaceAllString(s, "_")), "_")
	if s == "" {
		return "r"
	}
	if s[0] >= '0' && s[0] <= '9' {
		s = "r_" + s
	}
	return s
}
