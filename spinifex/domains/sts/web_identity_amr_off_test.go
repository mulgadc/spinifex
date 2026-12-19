//go:build !hostedlab

package sts

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The default build refuses a stored :amr condition, even for an external
// token whose methods would match, and its condition check denies it too.
func TestEvalWebIdentity_DefaultBuildDeniesMethodCondition(t *testing.T) {
	t.Parallel()
	key := strings.TrimPrefix(testIRSAIssuer, "https://") + ":amr"
	policy := irsaPolicy(fmt.Sprintf(`{"ForAnyValue:StringEquals":{%q:"otp"}}`, key))
	identity := irsaIdentity()
	identity.external = true
	identity.methods = []string{"otp"}
	require.ErrorContains(t, evalTrustPolicyForWebIdentity(policy, identity), "supported operators are StringEquals and StringLike")

	held, denial := conditionsHold(json.RawMessage(fmt.Sprintf(`{"ForAnyValue:StringEquals":{%q:"otp"}}`, key)), identity)
	assert.False(t, held)
	assert.True(t, denial.unknownKey)
}
