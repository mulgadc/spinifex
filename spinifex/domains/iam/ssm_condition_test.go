package iam

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The gateway does not supply the Parameter Store condition keys, so a policy
// that relies on one is refused when it is saved, never stored without effect.
func TestValidatePolicyDocumentRefusesSSMConditionKeys(t *testing.T) {
	for _, key := range []string{"ssm:Overwrite", "ssm:Policies", "ssm:Recursive"} {
		_, err := ValidatePolicyDocument(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"ssm:PutParameter",` +
			`"Resource":"*","Condition":{"StringEquals":{"` + key + `":["true"]}}}]}`)
		require.ErrorContains(t, err, `on key "`+key+`" is not supported`)
	}
}
