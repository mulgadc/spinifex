// Runs against the real minting core, so it swaps the unexported IAM backend.
//
//test:in-package — fault injection reaches STSServiceImpl.iamSvc
package sts

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testKBRoleName  = "kb-exec"
	testKBSessionID = "3f2b8c1e-5a7d-4e90-9b1c-0d4e6f7a8b9c"

	bedrockTrustPolicyDoc = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"bedrock.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
)

func kbSessionRequest(roleARN string) BedrockKnowledgeBaseSessionRequest {
	return BedrockKnowledgeBaseSessionRequest{AccountID: testCallerAccountID, RoleARN: roleARN, SessionID: testKBSessionID}
}

func TestAssumeRoleForBedrockKnowledgeBase_IssuesCredentialNamedForTheSession(t *testing.T) {
	t.Parallel()

	svc, nc := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testKBRoleName, bedrockTrustPolicyDoc)

	out, err := svc.AssumeRoleForBedrockKnowledgeBase(t.Context(), kbSessionRequest(*role.Arn))
	require.NoError(t, err)

	akid := aws.StringValue(out.Credentials.AccessKeyId)
	assert.True(t, strings.HasPrefix(akid, SessionAccessKeyIDPrefix))
	assert.Equal(t, fmt.Sprintf("arn:aws:sts::%s:assumed-role/%s/%s", testCallerAccountID, testKBRoleName, testKBSessionID),
		aws.StringValue(out.AssumedRoleUser.Arn))
	assert.Equal(t, aws.StringValue(role.RoleId)+":"+testKBSessionID, aws.StringValue(out.AssumedRoleUser.AssumedRoleId))

	stored, err := svc.LookupSessionCredential(akid)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.True(t, svc.VerifySessionToken(stored, aws.StringValue(out.Credentials.SessionToken)))
	_, err = svc.VerifySessionPrincipal(stored)
	require.NoError(t, err)
	assert.Equal(t, 1, sessionCount(t, svc, nc))
}

func TestAssumeRoleForBedrockKnowledgeBase_LifetimeIsTheShortestSTSIssues(t *testing.T) {
	t.Parallel()

	svc, _ := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testKBRoleName, bedrockTrustPolicyDoc)

	out, err := svc.AssumeRoleForBedrockKnowledgeBase(t.Context(), kbSessionRequest(*role.Arn))
	require.NoError(t, err)
	stored, err := svc.LookupSessionCredential(aws.StringValue(out.Credentials.AccessKeyId))
	require.NoError(t, err)
	assert.Equal(t, time.Duration(minDurationSeconds)*time.Second, stored.ExpiresAt.Sub(stored.CreatedAt))
}

func TestAssumeRoleForBedrockKnowledgeBase_RefusesWithoutBedrockTrust(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"lambda only":                `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`,
		"user only":                  trustPolicyAllowingUser(testCallerARN()),
		"bedrock for another action": `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"bedrock.amazonaws.com"},"Action":"sts:TagSession"}]}`,
	}
	for name, trust := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			svc, nc := newTestSetup(t)
			role := createRoleInAccount(t, svc, testCallerAccountID, testKBRoleName, trust)

			out, err := svc.AssumeRoleForBedrockKnowledgeBase(t.Context(), kbSessionRequest(*role.Arn))
			assert.Nil(t, out)
			assertErrorCode(t, err, awserrors.ErrorAccessDenied)
			assert.Zero(t, sessionCount(t, svc, nc))
		})
	}
}

// A role in another account and a role that does not exist give the same answer.
func TestAssumeRoleForBedrockKnowledgeBase_RefusesForeignOrMissingRole(t *testing.T) {
	t.Parallel()

	svc, nc := newTestSetup(t)
	foreign := createRoleInAccount(t, svc, testCrossAccountID, testKBRoleName, bedrockTrustPolicyDoc)

	_, foreignErr := svc.AssumeRoleForBedrockKnowledgeBase(t.Context(), kbSessionRequest(*foreign.Arn))
	assertErrorCode(t, foreignErr, awserrors.ErrorAccessDenied)

	missingARN := fmt.Sprintf("arn:aws:iam::%s:role/ghost", testCallerAccountID)
	_, missingErr := svc.AssumeRoleForBedrockKnowledgeBase(t.Context(), kbSessionRequest(missingARN))
	assertErrorCode(t, missingErr, awserrors.ErrorAccessDenied)

	assert.Equal(t, foreignErr.Error(), missingErr.Error())
	assert.Zero(t, sessionCount(t, svc, nc))
}

func TestAssumeRoleForBedrockKnowledgeBase_ValidatesRequest(t *testing.T) {
	t.Parallel()

	svc, nc := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testKBRoleName, bedrockTrustPolicyDoc)

	cases := []struct {
		name   string
		mutate func(*BedrockKnowledgeBaseSessionRequest)
		code   string
	}{
		{"no account", func(r *BedrockKnowledgeBaseSessionRequest) { r.AccountID = "" }, awserrors.ErrorMissingParameter},
		{"no role", func(r *BedrockKnowledgeBaseSessionRequest) { r.RoleARN = "" }, awserrors.ErrorMissingParameter},
		{"no session ID", func(r *BedrockKnowledgeBaseSessionRequest) { r.SessionID = "" }, awserrors.ErrorMissingParameter},
		{"one character", func(r *BedrockKnowledgeBaseSessionRequest) { r.SessionID = "a" }, awserrors.ErrorValidationError},
		{"too long", func(r *BedrockKnowledgeBaseSessionRequest) { r.SessionID = strings.Repeat("a", 64) }, awserrors.ErrorValidationError},
		{"slash", func(r *BedrockKnowledgeBaseSessionRequest) { r.SessionID = "kb/1" }, awserrors.ErrorValidationError},
		{"space", func(r *BedrockKnowledgeBaseSessionRequest) { r.SessionID = "kb 1" }, awserrors.ErrorValidationError},
		{"leading dash", func(r *BedrockKnowledgeBaseSessionRequest) { r.SessionID = "-kb1" }, awserrors.ErrorValidationError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := kbSessionRequest(*role.Arn)
			tc.mutate(&req)
			out, err := svc.AssumeRoleForBedrockKnowledgeBase(t.Context(), req)
			assert.Nil(t, out)
			assertErrorCode(t, err, tc.code)
		})
	}
	assert.Zero(t, sessionCount(t, svc, nc))
}

func TestAssumeRoleForBedrockKnowledgeBase_InactiveAccountRefused(t *testing.T) {
	t.Parallel()

	svc, nc := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testKBRoleName, bedrockTrustPolicyDoc)
	putTestAccount(t, nc, testCallerAccountID, iamdomain.AccountStatusSuspended)

	out, err := svc.AssumeRoleForBedrockKnowledgeBase(t.Context(), kbSessionRequest(*role.Arn))
	assert.Nil(t, out)
	assertErrorCode(t, err, awserrors.ErrorAccessDenied)
	assert.Zero(t, sessionCount(t, svc, nc))
}
