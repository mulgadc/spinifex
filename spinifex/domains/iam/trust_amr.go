package iam

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ConditionForAnyValueStringEquals is the only set operator a web identity
// trust policy accepts, and only on the provider's :amr key.
const ConditionForAnyValueStringEquals = "ForAnyValue:StringEquals"

// methodKeySuffix ends the condition key for the verified amr claim.
const methodKeySuffix = ":amr"

// validateMethodCondition accepts a ForAnyValue:StringEquals block on an Allow
// statement whose single key is the :amr key of the statement's one provider,
// with non-empty values.
func validateMethodCondition(stmt TrustStatement, keys map[string]json.RawMessage) error {
	if stmt.Effect != PolicyEffectAllow {
		return fmt.Errorf("condition operator %q is supported only on Allow statements", ConditionForAnyValueStringEquals)
	}
	hostPath, err := singleProviderHostPath(stmt.Principal)
	if err != nil {
		return fmt.Errorf("condition operator %q needs exactly one Principal.Federated oidc-provider ARN: %w", ConditionForAnyValueStringEquals, err)
	}
	// Condition keys drop the issuer's trailing slash, as STS builds them.
	want := strings.TrimSuffix(hostPath, "/") + methodKeySuffix
	if len(keys) != 1 {
		return fmt.Errorf("condition operator %q supports only the key %q", ConditionForAnyValueStringEquals, want)
	}
	for key, raw := range keys {
		if key != want && key != "https://"+want {
			return fmt.Errorf("condition operator %q supports only the key %q, got %q", ConditionForAnyValueStringEquals, want, key)
		}
		values, ok := conditionStrings(raw)
		if !ok || len(values) == 0 {
			return fmt.Errorf("condition key %q needs a string or a non-empty list of strings", key)
		}
		if slices.Contains(values, "") {
			return fmt.Errorf("condition key %q values must not be empty", key)
		}
	}
	return nil
}

// singleProviderHostPath returns the issuer host-path of the one
// Principal.Federated oidc-provider ARN.
func singleProviderHostPath(principal json.RawMessage) (string, error) {
	var m map[string]json.RawMessage
	if json.Unmarshal(principal, &m) != nil {
		return "", errors.New("principal is not an object")
	}
	entries, ok := conditionStrings(m["Federated"])
	if !ok || len(entries) != 1 {
		return "", errors.New("Principal.Federated must name one provider")
	}
	return OIDCProviderHostPathFromARN(entries[0])
}
