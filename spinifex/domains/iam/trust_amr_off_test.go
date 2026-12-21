//go:build !hostedlab

package iam

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The default build refuses the :amr condition with the existing operator list.
func TestTrustPolicy_DefaultBuildRefusesMethodCondition(t *testing.T) {
	t.Parallel()
	host := "idp.example.test/realms/console"
	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Federated":"` +
		OIDCProviderARN(testAccountID, host) + `"},"Action":"sts:AssumeRoleWithWebIdentity","Condition":` +
		`{"ForAnyValue:StringEquals":{"` + host + `:amr":"otp"}}}]}`
	svc := setupTestIAMService(t)
	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{
		RoleName:                 aws.String("amr-default"),
		AssumeRolePolicyDocument: aws.String(doc),
	})
	require.Error(t, err)
	code, message, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorIAMMalformedPolicyDocument, code)
	assert.Contains(t, message, "supported operators are StringEquals and StringLike")
	assert.False(t, MethodConditions)
}
