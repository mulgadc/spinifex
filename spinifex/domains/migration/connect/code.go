// Package connect makes and verifies the connection between a Spinifex
// account and an AWS account: the CloudFormation template that the customer
// creates in AWS, the connection code it outputs, and the records.
package connect

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// CodePrefix starts every connection code; the version is in the prefix.
const CodePrefix = "spxmig1."

// maxCodeLen bounds the pasted code before it is decoded.
const maxCodeLen = 4096

// ErrInvalidCode means the pasted text is not a usable connection code.
var ErrInvalidCode = errors.New("invalid connection code")

var (
	regionPattern = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
	codeARN       = regexp.MustCompile(`^arn:aws:(rolesanywhere|iam):([a-z0-9-]*):([0-9]{12}):(trust-anchor|profile|role)/(.+)$`)
)

// Code is a decoded connection code. All ARNs name the one AccountID.
type Code struct {
	Region           string
	AccountID        string
	TrustAnchorARN   string
	ProfileARN       string
	DiscoveryRoleARN string
	DataRoleARN      string
}

type codeBody struct {
	Region      string `json:"r"`
	TrustAnchor string `json:"ta"`
	Profile     string `json:"p"`
	Discovery   string `json:"d"`
	Data        string `json:"x,omitempty"`
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidCode, fmt.Sprintf(format, args...))
}

// DecodeCode reads a pasted code. It refuses a wrong prefix, a body that does
// not decode, an ARN of the wrong kind or Region, and ARNs that name more
// than one account.
func DecodeCode(code string) (Code, error) {
	code = strings.TrimSpace(code)
	if len(code) > maxCodeLen {
		return Code{}, invalid("the code is too long")
	}
	if !strings.HasPrefix(code, CodePrefix) {
		return Code{}, invalid("this is not a Spinifex connection code; it must start with %q", CodePrefix)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(code, CodePrefix))
	if err != nil {
		return Code{}, invalid("the code is not valid base64; copy the whole ConnectionCode value")
	}
	var body codeBody
	if err := json.Unmarshal(raw, &body); err != nil {
		return Code{}, invalid("the code does not hold the connection details")
	}
	if !regionPattern.MatchString(body.Region) {
		return Code{}, invalid("the code names no valid Region")
	}

	out := Code{Region: body.Region, TrustAnchorARN: body.TrustAnchor, ProfileARN: body.Profile,
		DiscoveryRoleARN: body.Discovery, DataRoleARN: body.Data}
	fields := []struct {
		name, kind, value string
		optional          bool
	}{
		{"trust anchor", "trust-anchor", body.TrustAnchor, false},
		{"profile", "profile", body.Profile, false},
		{"discovery role", "role", body.Discovery, false},
		{"data role", "role", body.Data, true},
	}
	accounts := map[string]bool{}
	for _, f := range fields {
		if f.value == "" && f.optional {
			continue
		}
		m := codeARN.FindStringSubmatch(f.value)
		if m == nil || m[4] != f.kind {
			return Code{}, invalid("the %s is not a %s ARN", f.name, f.kind)
		}
		if m[1] == "rolesanywhere" && m[2] != body.Region {
			return Code{}, invalid("the %s is in Region %s, not %s", f.name, m[2], body.Region)
		}
		if m[1] == "iam" && m[2] != "" {
			return Code{}, invalid("the %s is not an IAM role ARN", f.name)
		}
		accounts[m[3]] = true
		out.AccountID = m[3]
	}
	if len(accounts) != 1 {
		return Code{}, invalid("the ARNs name more than one AWS account")
	}
	return out, nil
}

// EncodeCode is the inverse of DecodeCode, as the stack output builds it.
func EncodeCode(c Code) string {
	body := codeBody{Region: c.Region, TrustAnchor: c.TrustAnchorARN,
		Profile: c.ProfileARN, Discovery: c.DiscoveryRoleARN, Data: c.DataRoleARN}
	raw, _ := json.Marshal(body) //nolint:errchkjson // A struct of strings cannot fail to marshal.
	return CodePrefix + base64.StdEncoding.EncodeToString(raw)
}

// RoleName is the last path segment of a role ARN.
func RoleName(roleARN string) string {
	return roleARN[strings.LastIndex(roleARN, "/")+1:]
}
