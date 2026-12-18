package awsgw_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	stsawsapi "github.com/mulgadc/spinifex/spinifex/domains/sts/awsapi"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/pipeline"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/credverify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const migrationRoleTrust = `{"Effect":"Allow","Principal":{"Service":"` + migrationv1.ServicePrincipal + `"},"Action":"sts:AssumeRole"}`

// createMigrationRole makes a role that trusts the migration service and any
// extra trust statements, with policy as its one inline policy.
func (e *cbEnv) createMigrationRole(t *testing.T, name, policy string, extraTrust ...string) *iam.Role {
	t.Helper()
	trust := `{"Version":"2012-10-17","Statement":[` + migrationRoleTrust
	for _, s := range extraTrust {
		trust += "," + s
	}
	out, err := e.iam.CreateRole(e.accountID, &iam.CreateRoleInput{
		RoleName: aws.String(name), AssumeRolePolicyDocument: aws.String(trust + "]}"),
	})
	require.NoError(t, err)
	_, err = e.iam.PutRolePolicy(e.accountID, &iam.PutRolePolicyInput{
		RoleName: aws.String(name), PolicyName: aws.String("p"), PolicyDocument: aws.String(policy),
	})
	require.NoError(t, err)
	return out.Role
}

func (e *cbEnv) migrationSession(t *testing.T, role *iam.Role, jobID string, epoch int64) cbCreds {
	t.Helper()
	c, err := e.sts.AssumeRoleForMigration(t.Context(), stsdomain.MigrationSessionRequest{
		AccountID:   e.accountID,
		RoleARN:     aws.StringValue(role.Arn),
		RoleID:      aws.StringValue(role.RoleId),
		SessionName: "spinifex-" + jobID,
		JobID:       jobID,
		ClaimEpoch:  epoch,
	}, func(context.Context) error { return nil })
	require.NoError(t, err)
	return cbCreds{akid: aws.StringValue(c.AccessKeyId), secret: aws.StringValue(c.SecretAccessKey), token: aws.StringValue(c.SessionToken)}
}

const listUsersPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"iam:ListUsers","Resource":"*"}]}`

// A revoked job epoch fails its next signed call, while another job's session
// on the same role keeps working.
func TestMigrationRoleSession_RevokedEpochFailsSignedCall(t *testing.T) {
	t.Parallel()
	e := newCBEnv(t, cbEnvOpts{})
	role := e.createMigrationRole(t, "migration-target", listUsersPolicy)
	revoked := e.migrationSession(t, role, "mig-a", 1)
	other := e.migrationSession(t, role, "mig-b", 1)

	for _, c := range []cbCreds{revoked, other} {
		rec := e.request(t, e.h, c, "iam", cbForm("ListUsers"))
		require.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	}

	n, err := e.sts.RevokeMigrationSessions(t.Context(), e.accountID, "mig-a", 1)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	got := cbOutcomeOf(e.request(t, e.h, revoked, "iam", cbForm("ListUsers")))
	assert.Equal(t, http.StatusForbidden, got.status)
	assert.Equal(t, awserrors.ErrorInvalidClientTokenId, got.code)
	got = cbOutcomeOf(e.request(t, e.h, revoked, "sts", cbForm("GetCallerIdentity")))
	assert.Equal(t, awserrors.ErrorInvalidClientTokenId, got.code)

	rec := e.request(t, e.h, other, "iam", cbForm("ListUsers"))
	assert.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
}

// A Deny on one job's aws:userid holds for every renewal of its session, and
// does not reach another job on the same role.
func TestMigrationRoleSession_UserIDDenySurvivesRenewal(t *testing.T) {
	t.Parallel()
	e := newCBEnv(t, cbEnvOpts{})
	role := e.createMigrationRole(t, "migration-target", listUsersPolicy)
	denied := aws.StringValue(role.RoleId) + ":spinifex-mig-a"
	_, err := e.iam.PutRolePolicy(e.accountID, &iam.PutRolePolicyInput{
		RoleName: role.RoleName, PolicyName: aws.String("deny-a"),
		PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"iam:ListUsers","Resource":"*",` +
			`"Condition":{"StringEquals":{"aws:userid":"` + denied + `"}}}]}`),
	})
	require.NoError(t, err)

	for epoch := int64(1); epoch <= 2; epoch++ {
		renewed := e.migrationSession(t, role, "mig-a", epoch)
		got := cbOutcomeOf(e.request(t, e.h, renewed, "iam", cbForm("ListUsers")))
		assert.Equal(t, awserrors.ErrorAccessDenied, got.code, "epoch %d", epoch)
		id := e.callerIdentity(t, renewed)
		require.Equalf(t, http.StatusOK, id.Code, "body: %s", id.Body.String())
		assert.Equal(t, denied, cbXML(id.Body.String(), "UserId"))
	}

	rec := e.request(t, e.h, e.migrationSession(t, role, "mig-b", 1), "iam", cbForm("ListUsers"))
	assert.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
}

// A signed AssumeRole cannot act as the migration service, and a session it
// mints under a job's session name carries no job label for revocation.
func TestMigrationRoleSession_PublicSTSCannotAcquireAttribution(t *testing.T) {
	t.Parallel()
	e := newCBEnv(t, cbEnvOpts{})
	e.putUserPolicy(t, "alice", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Resource":"*"}]}`)

	serviceOnly := e.createMigrationRole(t, "service-only", listUsersPolicy)
	got := cbOutcomeOf(e.request(t, e.h, e.alice, "sts",
		cbForm("AssumeRole", "RoleArn", aws.StringValue(serviceOnly.Arn), "RoleSessionName", "spinifex-mig-a")))
	assert.Equal(t, http.StatusForbidden, got.status)
	assert.Equal(t, awserrors.ErrorAccessDenied, got.code)

	shared := e.createMigrationRole(t, "shared", listUsersPolicy,
		`{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::`+e.accountID+`:user/alice"},"Action":"sts:AssumeRole"}`)
	public := e.assumeRole(t, aws.StringValue(shared.Arn), "spinifex-mig-a")
	token := e.getSessionToken(t, e.alice)
	job := e.migrationSession(t, shared, "mig-a", 1)

	for _, c := range []cbCreds{public, token} {
		cred, err := e.sts.LookupSessionCredential(c.akid)
		require.NoError(t, err)
		require.NotNil(t, cred)
		assert.Empty(t, cred.MigrationJobID)
		assert.Zero(t, cred.MigrationClaimEpoch)
	}

	n, err := e.sts.RevokeMigrationSessions(t.Context(), e.accountID, "mig-a", 1)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, awserrors.ErrorInvalidClientTokenId, cbOutcomeOf(e.callerIdentity(t, job)).code)
	for _, c := range []cbCreds{public, token} {
		rec := e.callerIdentity(t, c)
		assert.Equalf(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	}
}

// gatewayWithEC2 is the env's gateway with EC2 registered as well.
func (e *cbEnv) gatewayWithEC2() http.Handler {
	gw := gwfix.WithDeps(&pipeline.Config{DisableLogging: true, Region: gwfix.Region, Credentials: credverify.New(e.counter, e.sts)},
		gwfix.Deps{NATS: e.nc, Nodes: 1, IAM: e.counter, STS: e.sts})
	withCapabilities(gw)
	gw.PreAuth = append(gw.PreAuth, stsawsapi.NewPreAuth(stsawsapi.Deps{STS: e.sts, IAM: e.counter}))
	withServices(gw, iamRegistration(gw), stsRegistration(gw), ec2Registration(gw))
	return gw.SetupRoutes()
}

const createVolumePolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:CreateVolume","Resource":"*"}]}`

// The copy proves that a job's role may create its target volume with a
// signed CreateVolume dry run before it makes the volume in process. The
// answer follows the role's policy, and a revoked session cannot ask.
func TestMigrationRoleSession_CreateVolumeDryRunFollowsTheRolePolicy(t *testing.T) {
	t.Parallel()
	e := newCBEnv(t, cbEnvOpts{})
	h := e.gatewayWithEC2()
	dryRun := cbForm("CreateVolume", "AvailabilityZone", gwfix.Region+"a", "Size", "1", "VolumeType", "gp3", "DryRun", "true")

	allowed := e.migrationSession(t, e.createMigrationRole(t, "copy-target", createVolumePolicy), "mig-a", 1)
	got := cbOutcomeOf(e.request(t, h, allowed, "ec2", dryRun))
	assert.Equal(t, awserrors.ErrorDryRunOperation, got.code)

	denied := e.migrationSession(t, e.createMigrationRole(t, "copy-target-no-ec2", listUsersPolicy), "mig-b", 1)
	got = cbOutcomeOf(e.request(t, h, denied, "ec2", dryRun))
	assert.Equal(t, awserrors.ErrorUnauthorizedOperation, got.code)

	_, err := e.sts.RevokeMigrationSessions(t.Context(), e.accountID, "mig-a", 1)
	require.NoError(t, err)
	got = cbOutcomeOf(e.request(t, h, allowed, "ec2", dryRun))
	assert.Equal(t, http.StatusForbidden, got.status)
	assert.Equal(t, awserrors.ErrorInvalidClientTokenId, got.code)
}
