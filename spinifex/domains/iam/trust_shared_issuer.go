package iam

import (
	"encoding/json"
	"fmt"
	"strings"
)

// GitHubActionsIssuerHost is the shared GitHub Actions issuer. Any repository
// can get a token from it, so a role must limit the token subject.
const GitHubActionsIssuerHost = "token.actions.githubusercontent.com"

// CheckTrustPolicySharedIssuers refuses a document with an Allow statement
// that trusts the GitHub Actions issuer without a qualifying :sub condition.
func CheckTrustPolicySharedIssuers(doc *TrustPolicyDocument) error {
	for i, stmt := range doc.Statement {
		if err := CheckSharedIssuerSubject(stmt); err != nil {
			return fmt.Errorf("statement %d: %w", i, err)
		}
	}
	return nil
}

// CheckSharedIssuerSubject refuses an Allow statement that trusts the GitHub
// Actions issuer unless a :sub condition holds only values that are not empty
// and not made of wildcards alone.
func CheckSharedIssuerSubject(stmt TrustStatement) error {
	if stmt.Effect != PolicyEffectAllow || !trustsGitHubActions(stmt.Principal) {
		return nil
	}
	var ops map[string]map[string]json.RawMessage
	if isRawJSONNonEmpty(stmt.Condition) {
		if err := json.Unmarshal(stmt.Condition, &ops); err != nil {
			return fmt.Errorf("condition: %w", err)
		}
	}
	subKey := GitHubActionsIssuerHost + ":sub"
	for _, keys := range ops {
		for key, raw := range keys {
			if key != subKey && key != "https://"+subKey {
				continue
			}
			if values, ok := conditionStrings(raw); ok && len(values) > 0 && !hasUnboundedValue(values) {
				return nil
			}
		}
	}
	return fmt.Errorf("a role that trusts %s must limit %q to values that are not empty or wildcards only", GitHubActionsIssuerHost, subKey)
}

// trustsGitHubActions reports whether Principal.Federated names the GitHub
// Actions issuer, as its provider ARN in any account or as the bare host.
func trustsGitHubActions(principal json.RawMessage) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(principal, &m) != nil {
		return false
	}
	entries, _ := conditionStrings(m["Federated"])
	for _, e := range entries {
		if e == GitHubActionsIssuerHost {
			return true
		}
		if hostPath, err := OIDCProviderHostPathFromARN(e); err == nil && hostPath == GitHubActionsIssuerHost {
			return true
		}
	}
	return false
}

func conditionStrings(raw json.RawMessage) ([]string, bool) {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return []string{single}, true
	}
	var arr []string
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr, true
	}
	return nil, false
}

// hasUnboundedValue reports whether any value is empty or only wildcards.
func hasUnboundedValue(values []string) bool {
	for _, v := range values {
		if strings.Trim(v, "*?") == "" {
			return true
		}
	}
	return false
}
