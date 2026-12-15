package discover

import (
	"encoding/json"
	"fmt"
	"strings"
)

// spinifexPrefix starts every action prefix that only Spinifex serves.
const spinifexPrefix = "spinifex"

type policyDoc struct {
	Statement oneOrMany[policyStatement] `json:"Statement"`
}

type policyStatement struct {
	Sid       string            `json:"Sid"`
	Effect    string            `json:"Effect"`
	Action    oneOrMany[string] `json:"Action"`
	NotAction oneOrMany[string] `json:"NotAction"`
}

// oneOrMany reads an IAM policy element that is a single value or a list.
type oneOrMany[T any] []T

func (o *oneOrMany[T]) UnmarshalJSON(b []byte) error {
	var many []T
	if err := json.Unmarshal(b, &many); err == nil {
		*o = many
		return nil
	}
	var one T
	if err := json.Unmarshal(b, &one); err != nil {
		return err
	}
	*o = []T{one}
	return nil
}

// canMatchSpinifexOnly reports whether an action pattern can match an action
// under a Spinifex-only prefix. It errs towards true for wildcards.
func canMatchSpinifexOnly(pattern string) bool {
	service, _, _ := strings.Cut(strings.ToLower(pattern), ":")
	if i := strings.IndexAny(service, "*?"); i >= 0 {
		lit := service[:i]
		return strings.HasPrefix(spinifexPrefix, lit) || strings.HasPrefix(lit, spinifexPrefix)
	}
	return strings.HasPrefix(service, spinifexPrefix)
}

// spinifexOnlyAllow returns a note for the first Allow that can grant a
// Spinifex-only action, or "" when the document has none. An Allow with
// NotAction grants every action that it does not name, so it always can.
func spinifexOnlyAllow(doc string) (string, error) {
	var d policyDoc
	if err := json.Unmarshal([]byte(doc), &d); err != nil {
		return "", fmt.Errorf("policy document is not valid JSON: %w", err)
	}
	for i, s := range d.Statement {
		if !strings.EqualFold(s.Effect, "Allow") {
			continue
		}
		name := s.Sid
		if name == "" {
			name = fmt.Sprintf("statement %d", i+1)
		}
		if len(s.NotAction) > 0 {
			return fmt.Sprintf("%s: an Allow with NotAction also allows Spinifex-only actions", name), nil
		}
		for _, a := range s.Action {
			if canMatchSpinifexOnly(a) {
				return fmt.Sprintf("%s: Allow of %q also matches Spinifex-only actions", name, a), nil
			}
		}
	}
	return "", nil
}

type trustDoc struct {
	Statement oneOrMany[trustStatement] `json:"Statement"`
}

type trustStatement struct {
	Effect    string          `json:"Effect"`
	Principal json.RawMessage `json:"Principal"`
}

// namedTrust returns the first principal of an Allow of a trust policy that
// is an IAM identity or another account, or "" when there is none. Spinifex
// matches an IAM identity by name, so another identity could assume the role.
func namedTrust(doc, sourceAccount string) (string, error) {
	var d trustDoc
	if err := json.Unmarshal([]byte(doc), &d); err != nil {
		return "", fmt.Errorf("trust policy is not valid JSON: %w", err)
	}
	for _, s := range d.Statement {
		if !strings.EqualFold(s.Effect, "Allow") || len(s.Principal) == 0 {
			continue
		}
		var star string
		if json.Unmarshal(s.Principal, &star) == nil {
			if star != "*" {
				return star, nil
			}
			continue
		}
		var p struct {
			AWS oneOrMany[string] `json:"AWS"`
		}
		if err := json.Unmarshal(s.Principal, &p); err != nil {
			return "", fmt.Errorf("trust policy principal is not valid: %w", err)
		}
		for _, a := range p.AWS {
			if !sourcePrincipal(a, sourceAccount) {
				return a, nil
			}
		}
	}
	return "", nil
}

// sourcePrincipal is true for "*" and for the ID or root ARN of the source account.
func sourcePrincipal(a, sourceAccount string) bool {
	if a == "*" {
		return true
	}
	if sourceAccount == "" {
		return false
	}
	if a == sourceAccount {
		return true
	}
	part := strings.Split(a, ":")
	return len(part) == 6 && part[0] == "arn" && part[2] == "iam" && part[4] == sourceAccount && part[5] == "root"
}
