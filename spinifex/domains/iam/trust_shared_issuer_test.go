package iam

import (
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func githubTrustPolicy(federated, condition string) string {
	stmt := fmt.Sprintf(`{"Effect":"Allow","Principal":{"Federated":%q},"Action":"sts:AssumeRoleWithWebIdentity"`, federated)
	if condition != "" {
		stmt += `,"Condition":` + condition
	}
	return `{"Version":"2012-10-17","Statement":[` + stmt + `}]}`
}

func TestCheckSharedIssuerSubject(t *testing.T) {
	t.Parallel()
	const host = GitHubActionsIssuerHost
	arn := OIDCProviderARN(testAccountID, host)
	aud := fmt.Sprintf(`%q:"sts.amazonaws.com"`, host+":aud")
	cases := []struct {
		name      string
		federated string
		condition string
		ok        bool
	}{
		{"no condition", arn, "", false},
		{"aud only", arn, `{"StringEquals":{` + aud + `}}`, false},
		{"sub star", arn, fmt.Sprintf(`{"StringLike":{%q:"*"}}`, host+":sub"), false},
		{"sub wildcards only", arn, fmt.Sprintf(`{"StringLike":{%q:"?*"}}`, host+":sub"), false},
		{"sub empty", arn, fmt.Sprintf(`{"StringEquals":{%q:""}}`, host+":sub"), false},
		{"one open value in list", arn, fmt.Sprintf(`{"StringLike":{%q:["repo:org/app:*","*"]}}`, host+":sub"), false},
		{"sub not a string", arn, fmt.Sprintf(`{"StringLike":{%q:null}}`, host+":sub"), false},
		{"bare host principal", host, "", false},
		{"repo pattern", arn, fmt.Sprintf(`{"StringEquals":{%s},"StringLike":{%q:"repo:org/*"}}`, aud, host+":sub"), true},
		{"https key form", arn, fmt.Sprintf(`{"StringEquals":{%q:"repo:org/app:ref:refs/heads/main"}}`, "https://"+host+":sub"), true},
		{"other issuer", OIDCProviderARN(testAccountID, "idp.example.com"), "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc, err := ValidateTrustPolicyDocument(githubTrustPolicy(tc.federated, tc.condition))
			require.NoError(t, err)
			err = CheckTrustPolicySharedIssuers(doc)
			if tc.ok {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

// IAM refuses a GitHub Actions trust policy without a limiting :sub on both
// CreateRole and UpdateAssumeRolePolicy, and keeps the stored policy.
func TestRoleTrustPolicy_GitHubSubjectRequired(t *testing.T) {
	t.Parallel()
	svc := setupTestIAMService(t)
	arn := OIDCProviderARN(testAccountID, GitHubActionsIssuerHost)
	open := githubTrustPolicy(arn, fmt.Sprintf(`{"StringLike":{%q:"*"}}`, GitHubActionsIssuerHost+":sub"))
	limited := githubTrustPolicy(arn, fmt.Sprintf(`{"StringLike":{%q:"repo:org/*"}}`, GitHubActionsIssuerHost+":sub"))

	_, err := svc.CreateRole(testAccountID, &iam.CreateRoleInput{RoleName: aws.String("gh-open"), AssumeRolePolicyDocument: aws.String(open)})
	require.True(t, awserrors.IsErrorCode(err, awserrors.ErrorIAMMalformedPolicyDocument), "create: %v", err)
	_, err = svc.GetRole(testAccountID, &iam.GetRoleInput{RoleName: aws.String("gh-open")})
	require.True(t, awserrors.IsErrorCode(err, awserrors.ErrorIAMNoSuchEntity), "no role is written: %v", err)

	_, err = svc.CreateRole(testAccountID, &iam.CreateRoleInput{RoleName: aws.String("gh-ok"), AssumeRolePolicyDocument: aws.String(limited)})
	require.NoError(t, err)
	_, err = svc.UpdateAssumeRolePolicy(testAccountID, &iam.UpdateAssumeRolePolicyInput{RoleName: aws.String("gh-ok"), PolicyDocument: aws.String(open)})
	require.True(t, awserrors.IsErrorCode(err, awserrors.ErrorIAMMalformedPolicyDocument), "update: %v", err)
}
