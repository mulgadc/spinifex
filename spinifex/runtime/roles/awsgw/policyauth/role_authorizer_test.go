package policyauth_test

import (
	"context"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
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
	t.Parallel()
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
