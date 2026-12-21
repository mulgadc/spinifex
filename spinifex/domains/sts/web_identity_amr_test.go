//go:build hostedlab

package sts

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func externalIdentityWithMethods(methods []string) webIdentityContext {
	identity := irsaIdentity()
	identity.external = true
	identity.methods = methods
	return identity
}

func methodPolicy(values string) string {
	awsKey := strings.TrimPrefix(testIRSAIssuer, "https://")
	return irsaPolicy(fmt.Sprintf(`{"StringEquals":{%q:%q},"ForAnyValue:StringEquals":{%q:%s}}`,
		awsKey+":sub", testIRSASubject, awsKey+":amr", values))
}

func requireDenied(t *testing.T, err error, reason, msg string) {
	t.Helper()
	var denied *trustPolicyDeniedError
	require.ErrorAs(t, err, &denied, msg)
	assert.Equal(t, reason, denied.reason, msg)
}

func TestVerifiedMethods(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		raw  string
		want []string
	}{
		"array":         {`["pwd","otp"]`, []string{"pwd", "otp"}},
		"empty array":   {`[]`, []string{}},
		"missing":       {``, nil},
		"null":          {`null`, nil},
		"scalar":        {`"otp"`, nil},
		"number":        {`1`, nil},
		"mixed":         {`["otp",1]`, nil},
		"null element":  {`["otp",null]`, nil},
		"empty element": {`["otp",""]`, nil},
		"object":        {`{"otp":true}`, nil},
	}
	for name, tt := range tests {
		got := verifiedMethods(json.RawMessage(tt.raw))
		assert.Equal(t, tt.want, got, name)
	}
}

// A verified external token's amr list satisfies the method condition only
// when it holds one of the expected values.
func TestEvalWebIdentity_MethodCondition(t *testing.T) {
	t.Parallel()
	require.NoError(t, evalTrustPolicyForWebIdentity(methodPolicy(`"otp"`), externalIdentityWithMethods([]string{"pwd", "otp"})))
	require.NoError(t, evalTrustPolicyForWebIdentity(methodPolicy(`["hwk","otp"]`), externalIdentityWithMethods([]string{"otp"})))

	httpsPolicy := irsaPolicy(fmt.Sprintf(`{"ForAnyValue:StringEquals":{%q:"otp"}}`, testIRSAIssuer+":amr"))
	require.NoError(t, evalTrustPolicyForWebIdentity(httpsPolicy, externalIdentityWithMethods([]string{"otp"})))

	for name, methods := range map[string][]string{
		"missing or malformed": nil,
		"empty":                {},
		"wrong":                {"pwd"},
		"case differs":         {"OTP"},
	} {
		err := evalTrustPolicyForWebIdentity(methodPolicy(`"otp"`), externalIdentityWithMethods(methods))
		requireDenied(t, err, denyReasonCondMismatch, name)
	}
}

// An issuer and provider ARN with a trailing slash match the :amr key
// without it, as for :sub and :aud.
func TestEvalWebIdentity_MethodConditionTrailingSlashIssuer(t *testing.T) {
	t.Parallel()
	identity := externalIdentityWithMethods([]string{"otp"})
	identity.issuer = testIRSAIssuer + "/"
	identity.federatedPrincipalARN = testIRSAFedARN + "/"
	hostPath := strings.TrimPrefix(testIRSAIssuer, "https://")
	policy := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringEquals":{%q:%q},"ForAnyValue:StringEquals":{%q:"otp"}}}]}`,
		identity.federatedPrincipalARN, hostPath+":sub", testIRSASubject, hostPath+":amr")
	require.NoError(t, evalTrustPolicyForWebIdentity(policy, identity))

	identity.methods = []string{"pwd"}
	requireDenied(t, evalTrustPolicyForWebIdentity(policy, identity), denyReasonCondMismatch, "wrong method")
}

// The method key is unsupported on the cluster path, for another issuer, and
// with empty expected values; each fails closed.
func TestEvalWebIdentity_MethodConditionUnsupported(t *testing.T) {
	t.Parallel()
	cluster := irsaIdentity()
	cluster.methods = []string{"otp"}
	requireDenied(t, evalTrustPolicyForWebIdentity(methodPolicy(`"otp"`), cluster), denyReasonCondUnsupport, "cluster path")

	otherIssuer := irsaPolicy(`{"ForAnyValue:StringEquals":{"other.example.test:amr":"otp"}}`)
	require.Error(t, evalTrustPolicyForWebIdentity(otherIssuer, externalIdentityWithMethods([]string{"otp"})), "other issuer")

	amrKeys := []string{"idp.example.test:amr"}
	for name, block := range map[string]map[string]json.RawMessage{
		"empty block":  nil,
		"other key":    {"other.example.test:amr": json.RawMessage(`"otp"`)},
		"empty value":  {"idp.example.test:amr": json.RawMessage(`""`)},
		"empty list":   {"idp.example.test:amr": json.RawMessage(`[]`)},
		"number value": {"idp.example.test:amr": json.RawMessage(`1`)},
	} {
		ok, cd := methodConditionHolds("ForAnyValue:StringEquals", block, amrKeys, externalIdentityWithMethods([]string{"otp", ""}))
		assert.False(t, ok, name)
		assert.True(t, cd.unknownKey, name)
	}
}

// A stored :amr key under StringEquals stays unsupported: that Allow does not
// match, and another Allow in the same role still grants.
func TestEvalWebIdentity_StoredMethodKeyUnderStringEquals(t *testing.T) {
	t.Parallel()
	awsKey := strings.TrimPrefix(testIRSAIssuer, "https://")
	identity := externalIdentityWithMethods([]string{"otp"})

	only := irsaPolicy(fmt.Sprintf(`{"StringEquals":{%q:"otp"}}`, awsKey+":amr"))
	requireDenied(t, evalTrustPolicyForWebIdentity(only, identity), denyReasonCondUnsupport, "old statement alone")

	withAlternative := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringEquals":{%q:"otp"}}},
		{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity","Condition":{"StringEquals":{%q:%q}}}
	]}`, testIRSAFedARN, awsKey+":amr", testIRSAFedARN, awsKey+":sub", testIRSASubject)
	require.NoError(t, evalTrustPolicyForWebIdentity(withAlternative, identity))
}
