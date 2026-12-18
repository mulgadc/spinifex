package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	ekscluster "github.com/mulgadc/spinifex/spinifex/domains/eks/cluster"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newMigrationRoleSessions is the daemon's adapter on a real IAM and STS, with
// an active account and a role in it. trusted names the service the role trusts.
func newMigrationRoleSessions(t *testing.T, trusted string) (migrationRoleSessions, *stsdomain.STSServiceImpl, string, run.RoleBinding) {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	masterKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	iamSvc, err := iamdomain.NewIAMServiceImpl(t.Context(), nc, masterKey)
	require.NoError(t, err)
	sts, err := stsdomain.NewSTSServiceImpl(t.Context(), nc, iamSvc, masterKey, ekscluster.NewOIDCJWKSReader(js))
	require.NoError(t, err)
	acct, err := iamSvc.CreateAccount("tenant")
	require.NoError(t, err)
	out, err := iamSvc.CreateRole(acct.AccountID, &iam.CreateRoleInput{RoleName: aws.String("migration-target"),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"` +
			trusted + `"},"Action":"sts:AssumeRole"}]}`)})
	require.NoError(t, err)
	role := run.RoleBinding{RoleARN: aws.StringValue(out.Role.Arn), RoleID: aws.StringValue(out.Role.RoleId), SessionName: "spinifex-mig-a"}
	return migrationRoleSessions{sts: sts}, sts, acct.AccountID, role
}

func held(context.Context) error { return nil }

func TestMigrationRoleSessionsIssueAndRevokeOneEpoch(t *testing.T) {
	roles, sts, acct, role := newMigrationRoleSessions(t, migrationv1.ServicePrincipal)

	first, err := roles.IssueRoleSession(t.Context(), acct, role, "mig-a", 1, held)
	require.NoError(t, err)
	second, err := roles.IssueRoleSession(t.Context(), acct, role, "mig-a", 2, held)
	require.NoError(t, err)

	stored, err := sts.LookupSessionCredential(aws.StringValue(first.AccessKeyId))
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "mig-a", stored.MigrationJobID)
	assert.Equal(t, int64(1), stored.MigrationClaimEpoch)
	assert.Equal(t, role.RoleID+":"+role.SessionName, stored.AssumedRoleID)

	require.NoError(t, roles.RevokeRoleSessions(t.Context(), acct, "mig-a", 1))
	gone, err := sts.LookupSessionCredential(aws.StringValue(first.AccessKeyId))
	require.NoError(t, err)
	assert.Nil(t, gone, "the revoked epoch's session no longer authenticates")
	kept, err := sts.LookupSessionCredential(aws.StringValue(second.AccessKeyId))
	require.NoError(t, err)
	assert.NotNil(t, kept, "another epoch keeps its session")
}

// A refusal by the check comes back unchanged, so the copy can tell a lost
// claim from a refused role, and no session is left.
func TestMigrationRoleSessionsReturnTheCheckError(t *testing.T) {
	roles, sts, acct, role := newMigrationRoleSessions(t, migrationv1.ServicePrincipal)
	lost := errors.New("the claim moved")

	_, err := roles.IssueRoleSession(t.Context(), acct, role, "mig-a", 1, func(context.Context) error { return lost })
	require.ErrorIs(t, err, lost)
	assert.NotErrorIs(t, err, run.ErrRoleRefused)
	n, err := sts.RevokeMigrationSessions(t.Context(), acct, "mig-a", 1)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestMigrationRoleSessionsMarkARefusedRole(t *testing.T) {
	roles, _, acct, role := newMigrationRoleSessions(t, "ec2.amazonaws.com")

	_, err := roles.IssueRoleSession(t.Context(), acct, role, "mig-a", 1, held)
	require.ErrorIs(t, err, run.ErrRoleRefused)
}

// A revoke by key removes the sessions it names and keeps another session of
// the same job and epoch, which a revoke by label would remove.
func TestMigrationRoleSessionsRevokeByKey(t *testing.T) {
	roles, sts, acct, role := newMigrationRoleSessions(t, migrationv1.ServicePrincipal)

	first, err := roles.IssueRoleSession(t.Context(), acct, role, "mig-a", 1, held)
	require.NoError(t, err)
	second, err := roles.IssueRoleSession(t.Context(), acct, role, "mig-a", 1, held)
	require.NoError(t, err)

	require.NoError(t, roles.RevokeRoleSessionKeys(t.Context(), []string{aws.StringValue(first.AccessKeyId)}))
	gone, err := sts.LookupSessionCredential(aws.StringValue(first.AccessKeyId))
	require.NoError(t, err)
	assert.Nil(t, gone)
	kept, err := sts.LookupSessionCredential(aws.StringValue(second.AccessKeyId))
	require.NoError(t, err)
	assert.NotNil(t, kept)
}
