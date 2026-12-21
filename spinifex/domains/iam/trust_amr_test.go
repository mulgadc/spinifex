//go:build hostedlab

package iam

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const amrTestHost = "idp.example.test/realms/console"

const amrBaseCondition = `"StringEquals":{"` + amrTestHost + `:aud":"console","` + amrTestHost + `:sub":"user-1"}`

// amrTrustDoc is a web identity trust policy for the external amrTestHost provider.
func amrTrustDoc(condition string) string {
	return amrTrustDocWith("Allow", `{"Federated":"`+OIDCProviderARN(testAccountID, amrTestHost)+`"}`, condition)
}

func amrTrustDocWith(effect, principal, condition string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"` + effect + `","Principal":` + principal +
		`,"Action":"sts:AssumeRoleWithWebIdentity","Condition":` + condition + `}]}`
}

func requireMalformedTrust(t *testing.T, err error, wantInMessage string) {
	t.Helper()
	require.Error(t, err)
	code, message, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorIAMMalformedPolicyDocument, code)
	assert.Contains(t, message, wantInMessage)
}

// Both role policy writes accept ForAnyValue:StringEquals on the provider's own :amr key.
func TestTrustPolicy_MethodConditionAccepted(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	createTestRole(t, svc, "amr-update")
	docs := map[string]string{
		"host form":  amrTrustDoc(`{` + amrBaseCondition + `,"ForAnyValue:StringEquals":{"` + amrTestHost + `:amr":"otp"}}`),
		"https form": amrTrustDoc(`{` + amrBaseCondition + `,"ForAnyValue:StringEquals":{"https://` + amrTestHost + `:amr":["otp","hwk"]}}`),
	}
	for name, doc := range docs {
		_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
			RoleName:                 aws.String("amr-create-" + name[:4]),
			AssumeRolePolicyDocument: aws.String(doc),
		})
		require.NoError(t, err, name)
		_, err = svc.UpdateAssumeRolePolicy(testAccountID, &iam.UpdateAssumeRolePolicyInput{
			RoleName:       aws.String("amr-update"),
			PolicyDocument: aws.String(doc),
		})
		require.NoError(t, err, name)
	}
}

func TestTrustPolicy_MethodConditionRefused(t *testing.T) {
	t.Parallel()
	fed := `{"Federated":"` + OIDCProviderARN(testAccountID, amrTestHost) + `"}`
	other := OIDCProviderARN(testAccountID, "other.example.test")
	amr := func(block string) string {
		return `{` + amrBaseCondition + `,"ForAnyValue:StringEquals":` + block + `}`
	}
	tests := []struct {
		name string
		doc  string
		want string
	}{
		{"other issuer key", amrTrustDoc(amr(`{"other.example.test:amr":"otp"}`)), "supports only the key"},
		{"sub key", amrTrustDoc(amr(`{"` + amrTestHost + `:sub":"user-1"}`)), "supports only the key"},
		{"two keys", amrTrustDoc(amr(`{"` + amrTestHost + `:amr":"otp","https://` + amrTestHost + `:amr":"otp"}`)), "supports only the key"},
		{"empty block", amrTrustDoc(amr(`{}`)), "supports only the key"},
		{"null block", amrTrustDoc(amr(`null`)), "supports only the key"},
		{"empty value", amrTrustDoc(amr(`{"` + amrTestHost + `:amr":""}`)), "must not be empty"},
		{"empty list", amrTrustDoc(amr(`{"` + amrTestHost + `:amr":[]}`)), "non-empty list"},
		{"empty element", amrTrustDoc(amr(`{"` + amrTestHost + `:amr":["otp",""]}`)), "must not be empty"},
		{"number value", amrTrustDoc(amr(`{"` + amrTestHost + `:amr":1}`)), "non-empty list"},
		{"deny statement", amrTrustDocWith("Deny", fed, amr(`{"`+amrTestHost+`:amr":"otp"}`)), "only on Allow"},
		{"two providers", amrTrustDocWith("Allow", `{"Federated":["`+OIDCProviderARN(testAccountID, amrTestHost)+`","`+other+`"]}`, amr(`{"`+amrTestHost+`:amr":"otp"}`)), "exactly one"},
		{"no provider", amrTrustDocWith("Allow", `{"AWS":"arn:aws:iam::000000000000:root"}`, amr(`{"`+amrTestHost+`:amr":"otp"}`)), "exactly one"},
		{"ForAllValues", amrTrustDoc(`{` + amrBaseCondition + `,"ForAllValues:StringEquals":{"` + amrTestHost + `:amr":"otp"}}`), "ForAllValues:StringEquals"},
		{"ForAnyValue:StringLike", amrTrustDoc(`{` + amrBaseCondition + `,"ForAnyValue:StringLike":{"` + amrTestHost + `:amr":"otp"}}`), "ForAnyValue:StringLike"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			svc := setupTestIAMService(t)
			createTestRole(t, svc, "amr-update")
			_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
				RoleName:                 aws.String("amr-create"),
				AssumeRolePolicyDocument: aws.String(tt.doc),
			})
			requireMalformedTrust(t, err, tt.want)
			_, err = svc.UpdateAssumeRolePolicy(testAccountID, &iam.UpdateAssumeRolePolicyInput{
				RoleName:       aws.String("amr-update"),
				PolicyDocument: aws.String(tt.doc),
			})
			requireMalformedTrust(t, err, tt.want)
		})
	}
}

// A provider whose issuer ends in a slash takes the :amr key without it,
// as STS builds condition keys; the principal ARN stays exact.
func TestTrustPolicy_MethodConditionTrailingSlashIssuer(t *testing.T) {
	t.Parallel()
	fed := `{"Federated":"` + OIDCProviderARN(testAccountID, amrTestHost+"/") + `"}`
	ok := amrTrustDocWith("Allow", fed, `{"ForAnyValue:StringEquals":{"`+amrTestHost+`:amr":"otp"}}`)
	_, err := ValidateTrustPolicyDocument(ok)
	require.NoError(t, err)
	slashed := amrTrustDocWith("Allow", fed, `{"ForAnyValue:StringEquals":{"`+amrTestHost+`/:amr":"otp"}}`)
	_, err = ValidateTrustPolicyDocument(slashed)
	require.ErrorContains(t, err, "supports only the key")
}

// An :amr key under StringEquals keeps its earlier parse result, so stored
// roles that hold one still load; STS treats the key as unsupported.
func TestTrustPolicy_MethodKeyUnderStringEqualsStillParses(t *testing.T) {
	t.Parallel()
	_, err := ValidateTrustPolicyDocument(amrTrustDoc(`{"StringEquals":{"` + amrTestHost + `:amr":"otp"}}`))
	require.NoError(t, err)
}
