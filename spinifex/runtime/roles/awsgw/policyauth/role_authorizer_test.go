package policyauth_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/sts"
	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/policyauth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	kbRoleArn  = "arn:aws:iam::111111111111:role/team/kb-role"
	kbInstance = "arn:aws:rds:us-east-1:111111111111:db:kb-db"
)

func roleAllowing(resolved *string, actions ...string) *gwfix.PolicyIAM {
	return &gwfix.PolicyIAM{GetRolePoliciesFn: func(_, roleName string) ([]iamdomain.PolicyDocument, error) {
		*resolved = roleName
		return []iamdomain.PolicyDocument{{Version: "2012-10-17", Statement: []iamdomain.Statement{
			{Effect: "Allow", Action: iamdomain.StringOrArr(actions), Resource: iamdomain.StringOrArr{kbInstance}},
		}}}, nil
	}}
}

func TestRoleAuthorizer_AllowsOnlyWhatTheRolePolicyAllows(t *testing.T) {
	t.Parallel()
	var resolved string
	authorize := policyauth.New(roleAllowing(&resolved, "rds-data:ExecuteStatement"), policyauth.WithRetryBase(time.Millisecond)).RoleAuthorizer()

	require.NoError(t, authorize(context.Background(), "111111111111", kbRoleArn, "rds-data:ExecuteStatement", kbInstance))
	assert.Equal(t, "kb-role", resolved, "policies resolve by the role, not a session name")

	err := authorize(context.Background(), "111111111111", kbRoleArn, "rds-data:BatchExecuteStatement", kbInstance)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorAccessDeniedException), "got %v", err)

	err = authorize(context.Background(), "111111111111", kbRoleArn, "rds-data:ExecuteStatement", "arn:aws:rds:us-east-1:111111111111:db:other")
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorAccessDeniedException), "got %v", err)
}

func TestRoleAuthorizer_RefusesARoleOfAnotherAccountAndAnInvalidARN(t *testing.T) {
	var resolved string
	authorize := policyauth.New(roleAllowing(&resolved, "*"), policyauth.WithRetryBase(time.Millisecond)).RoleAuthorizer()

	for name, roleArn := range map[string]string{
		"other account": "arn:aws:iam::222222222222:role/kb-role",
		"not an arn":    "kb-role",
	} {
		t.Run(name, func(t *testing.T) {
			err := authorize(context.Background(), "111111111111", roleArn, "rds-data:ExecuteStatement", kbInstance)
			require.Error(t, err)
			assert.Empty(t, resolved, "no policy is read for a role that is not the caller's")
		})
	}
}

func TestRoleAuthorizer_WithoutAnIAMServiceFailsClosed(t *testing.T) {
	t.Parallel()
	err := policyauth.New(nil).RoleAuthorizer()(context.Background(), "111111111111", kbRoleArn, "rds-data:ExecuteStatement", kbInstance)
	require.Error(t, err)
}

type fakeAssumer struct {
	calls int
	err   error
}

func (f *fakeAssumer) AssumeRoleForBedrockKnowledgeBase(_ context.Context, req stsdomain.BedrockKnowledgeBaseSessionRequest) (*sts.AssumeRoleOutput, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &sts.AssumeRoleOutput{AssumedRoleUser: &sts.AssumedRoleUser{
		Arn: aws.String("arn:aws:sts::" + req.AccountID + ":assumed-role/kb-role/" + req.SessionID),
	}}, nil
}

func TestAssumingRoleAuthorizer_RefusesARoleBedrockCannotAssume(t *testing.T) {
	t.Parallel()
	var resolved string
	assumer := &fakeAssumer{err: errors.New(awserrors.ErrorAccessDenied)}
	authorize := policyauth.New(roleAllowing(&resolved, "*"), policyauth.WithRetryBase(time.Millisecond)).AssumingRoleAuthorizer(assumer)

	err := authorize(context.Background(), "111111111111", kbRoleArn, "rds-data:ExecuteStatement", kbInstance)

	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorAccessDeniedException), "got %v", err)
	assert.Equal(t, 1, assumer.calls)
	assert.Empty(t, resolved, "no policy is read for a role that cannot be assumed")
}

func TestAssumingRoleAuthorizer_AllowsWhatTheAssumedRolePolicyAllows(t *testing.T) {
	t.Parallel()
	var resolved string
	assumer := &fakeAssumer{}
	authorize := policyauth.New(roleAllowing(&resolved, "rds-data:ExecuteStatement"), policyauth.WithRetryBase(time.Millisecond)).AssumingRoleAuthorizer(assumer)

	require.NoError(t, authorize(context.Background(), "111111111111", kbRoleArn, "rds-data:ExecuteStatement", kbInstance))
	err := authorize(context.Background(), "111111111111", kbRoleArn, "rds-data:BatchExecuteStatement", kbInstance)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorAccessDeniedException), "got %v", err)
	assert.Equal(t, 2, assumer.calls)
}

func TestAssumingRoleAuthorizer_WithoutAnAssumerDenies(t *testing.T) {
	t.Parallel()
	err := policyauth.New(nil).AssumingRoleAuthorizer(nil)(context.Background(), "111111111111", kbRoleArn, "rds-data:ExecuteStatement", kbInstance)
	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorAccessDeniedException), "got %v", err)
}

// A Deny that needs a session key must fire: the role session carries the
// principal type, so a Deny on AssumedRole stops an otherwise allowed query.
func TestRoleAuthorizers_AConditionalDenyOnThePrincipalTypeDeniesTheQuery(t *testing.T) {
	t.Parallel()
	iam := &gwfix.PolicyIAM{GetRolePoliciesFn: func(_, _ string) ([]iamdomain.PolicyDocument, error) {
		return []iamdomain.PolicyDocument{{Version: "2012-10-17", Statement: []iamdomain.Statement{
			{Effect: "Allow", Action: iamdomain.StringOrArr{"rds-data:*"}, Resource: iamdomain.StringOrArr{kbInstance}},
			{Effect: "Deny", Action: iamdomain.StringOrArr{"rds-data:ExecuteStatement"}, Resource: iamdomain.StringOrArr{kbInstance},
				Condition: map[string]map[string]iampolicy.ConditionValue{"StringEquals": {"aws:PrincipalType": {"AssumedRole"}}}},
		}}}, nil
	}}
	evaluator := policyauth.New(iam, policyauth.WithRetryBase(time.Millisecond))

	for name, authorize := range map[string]func(context.Context, string, string, string, string) error{
		"create gate": evaluator.RoleAuthorizer(),
		"per-op gate": evaluator.AssumingRoleAuthorizer(&fakeAssumer{}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := authorize(context.Background(), "111111111111", kbRoleArn, "rds-data:ExecuteStatement", kbInstance)
			require.Error(t, err)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorAccessDeniedException), "got %v", err)
			require.NoError(t, authorize(context.Background(), "111111111111", kbRoleArn, "rds-data:BatchExecuteStatement", kbInstance))
		})
	}
}
