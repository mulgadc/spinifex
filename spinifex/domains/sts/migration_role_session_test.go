// The issuer is tested against the real minting core and session store, so these
// tests swap the unexported sessions store to show a lagging replica.
//
//test:in-package — fault injection reaches STSServiceImpl.sessions
package sts

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/aws/aws-sdk-go/service/sts"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testMigrationRoleName = "migration-target"
	testMigrationJobID    = "mig-0123456789abcdef"
	testMigrationSession  = "spinifex-" + testMigrationJobID
	migrationTrustDoc     = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"migration.spinifex.com"},"Action":"sts:AssumeRole"}]}`
)

func migrationRequest(role *iam.Role, jobID string, epoch int64) MigrationSessionRequest {
	return MigrationSessionRequest{
		AccountID:   testCallerAccountID,
		RoleARN:     aws.StringValue(role.Arn),
		RoleID:      aws.StringValue(role.RoleId),
		SessionName: "spinifex-" + jobID,
		JobID:       jobID,
		ClaimEpoch:  epoch,
	}
}

func claimHeld(context.Context) error { return nil }

func TestAssumeRoleForMigration_IssuesLabelledSession(t *testing.T) {
	t.Parallel()

	svc, _ := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)

	before := time.Now().UTC()
	creds, err := svc.AssumeRoleForMigration(t.Context(), migrationRequest(role, testMigrationJobID, 3), claimHeld)
	require.NoError(t, err)

	stored, err := svc.LookupSessionCredential(aws.StringValue(creds.AccessKeyId))
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.True(t, svc.VerifySessionToken(stored, aws.StringValue(creds.SessionToken)))
	assert.Equal(t, testMigrationJobID, stored.MigrationJobID)
	assert.Equal(t, int64(3), stored.MigrationClaimEpoch)
	assert.Equal(t, aws.StringValue(role.RoleId)+":"+testMigrationSession, stored.AssumedRoleID)
	assert.Equal(t, "arn:aws:sts::"+testCallerAccountID+":assumed-role/"+testMigrationRoleName+"/"+testMigrationSession, stored.AssumedRoleARN)
	assert.Equal(t, PrincipalTypeAssumedRole, stored.PrincipalType)
	_, err = svc.VerifySessionPrincipal(stored)
	require.NoError(t, err)

	life := aws.TimeValue(creds.Expiration).Sub(before)
	assert.LessOrEqual(t, life, 15*time.Minute+time.Second)
	assert.Greater(t, life, 14*time.Minute)
}

// A role deleted and made again under the same ARN has a new RoleID, so the
// grant that recorded the old one mints nothing.
func TestAssumeRoleForMigration_RefusesReplacedRole(t *testing.T) {
	t.Parallel()

	svc, nc := newTestSetup(t)
	granted := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
	_, err := svc.iamSvc.DeleteRole(testCallerAccountID, &iam.DeleteRoleInput{RoleName: granted.RoleName})
	require.NoError(t, err)
	replaced := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
	require.NotEqual(t, aws.StringValue(granted.RoleId), aws.StringValue(replaced.RoleId))

	creds, err := svc.AssumeRoleForMigration(t.Context(), migrationRequest(granted, testMigrationJobID, 1), claimHeld)
	assert.Nil(t, creds)
	assertErrorCode(t, err, awserrors.ErrorAccessDenied)
	assert.Zero(t, sessionCount(t, svc, nc))
}

func TestAssumeRoleForMigration_RefusesRoleOfAnotherAccount(t *testing.T) {
	t.Parallel()

	svc, nc := newTestSetup(t)
	putTestAccount(t, nc, testCrossAccountID, iamdomain.AccountStatusActive)
	foreign := createRoleInAccount(t, svc, testCrossAccountID, testMigrationRoleName, migrationTrustDoc)

	creds, err := svc.AssumeRoleForMigration(t.Context(), migrationRequest(foreign, testMigrationJobID, 1), claimHeld)
	assert.Nil(t, creds)
	assertErrorCode(t, err, awserrors.ErrorAccessDenied)
	assert.Zero(t, sessionCount(t, svc, nc))
}

func TestAssumeRoleForMigration_RefusesInactiveAccount(t *testing.T) {
	t.Parallel()

	for _, st := range notActiveStates {
		t.Run(st.name, func(t *testing.T) {
			t.Parallel()

			svc, nc := newTestSetup(t)
			role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
			putTestAccount(t, nc, testCallerAccountID, st.status)

			creds, err := svc.AssumeRoleForMigration(t.Context(), migrationRequest(role, testMigrationJobID, 1), claimHeld)
			assert.Nil(t, creds)
			assertErrorCode(t, err, awserrors.ErrorAccessDenied)
			assert.Zero(t, sessionCount(t, svc, nc))
		})
	}
}

// A lost claim or a sealed account seen after the mint releases nothing and
// leaves no session behind.
func TestAssumeRoleForMigration_RefusedCheckLeavesNoSession(t *testing.T) {
	t.Parallel()

	svc, nc := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
	sealed := errors.New("account is sealed")
	var stored int
	check := func(context.Context) error {
		stored = sessionCount(t, svc, nc)
		return sealed
	}

	creds, err := svc.AssumeRoleForMigration(t.Context(), migrationRequest(role, testMigrationJobID, 1), check)
	assert.Nil(t, creds)
	require.ErrorIs(t, err, sealed)
	assert.Equal(t, 1, stored, "the check runs after the session is stored")
	assert.Zero(t, sessionCount(t, svc, nc))
}

// Each mint reads the trust again, so a trust that stops admitting the service
// refuses the next renewal.
func TestAssumeRoleForMigration_RefusesWhenTrustNoLongerAdmitsService(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, trust string }{
		{"ec2 only", trustPolicyAllowingEC2Service()},
		{"lambda only", lambdaTrustPolicyDoc},
		{"user only", trustPolicyAllowingUser(testCallerARN())},
		{"service for another action", trustDoc(
			`{"Effect":"Allow","Principal":{"Service":"migration.spinifex.com"},"Action":"sts:TagSession"}`)},
		{"explicit deny", trustDoc(
			`{"Effect":"Allow","Principal":{"Service":"migration.spinifex.com"},"Action":"sts:AssumeRole"}`,
			`{"Effect":"Deny","Principal":{"Service":"migration.spinifex.com"},"Action":"sts:AssumeRole"}`)},
		{"other source account", trustDoc(
			`{"Effect":"Allow","Principal":{"Service":"migration.spinifex.com"},"Action":"sts:AssumeRole","Condition":{"StringEquals":{"aws:SourceAccount":"` + testCrossAccountID + `"}}}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc, nc := newTestSetup(t)
			role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
			req := migrationRequest(role, testMigrationJobID, 1)
			_, err := svc.AssumeRoleForMigration(t.Context(), req, claimHeld)
			require.NoError(t, err)

			_, err = svc.iamSvc.UpdateAssumeRolePolicy(testCallerAccountID, &iam.UpdateAssumeRolePolicyInput{
				RoleName: role.RoleName, PolicyDocument: aws.String(tc.trust),
			})
			require.NoError(t, err)
			creds, err := svc.AssumeRoleForMigration(t.Context(), req, claimHeld)
			assert.Nil(t, creds)
			assertErrorCode(t, err, awserrors.ErrorAccessDenied)
			assert.Equal(t, 1, sessionCount(t, svc, nc))
		})
	}
}

// A renewal is a new credential under the same aws:userid.
func TestAssumeRoleForMigration_RenewalKeepsUserID(t *testing.T) {
	t.Parallel()

	svc, _ := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
	req := migrationRequest(role, testMigrationJobID, 1)

	first, err := svc.AssumeRoleForMigration(t.Context(), req, claimHeld)
	require.NoError(t, err)
	req.ClaimEpoch = 2
	second, err := svc.AssumeRoleForMigration(t.Context(), req, claimHeld)
	require.NoError(t, err)
	require.NotEqual(t, aws.StringValue(first.AccessKeyId), aws.StringValue(second.AccessKeyId))

	want := aws.StringValue(role.RoleId) + ":" + testMigrationSession
	for _, c := range []*sts.Credentials{first, second} {
		stored, err := svc.LookupSessionCredential(aws.StringValue(c.AccessKeyId))
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, want, stored.AssumedRoleID)
	}
}

func TestAssumeRoleForMigration_ValidatesRequest(t *testing.T) {
	t.Parallel()

	svc, nc := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
	cases := []struct {
		name   string
		mutate func(*MigrationSessionRequest)
		code   string
	}{
		{"no account", func(r *MigrationSessionRequest) { r.AccountID = "" }, awserrors.ErrorMissingParameter},
		{"no role ARN", func(r *MigrationSessionRequest) { r.RoleARN = "" }, awserrors.ErrorMissingParameter},
		{"no role ID", func(r *MigrationSessionRequest) { r.RoleID = "" }, awserrors.ErrorMissingParameter},
		{"no session name", func(r *MigrationSessionRequest) { r.SessionName = "" }, awserrors.ErrorMissingParameter},
		{"no job", func(r *MigrationSessionRequest) { r.JobID = "" }, awserrors.ErrorMissingParameter},
		{"zero epoch", func(r *MigrationSessionRequest) { r.ClaimEpoch = 0 }, awserrors.ErrorValidationError},
		{"negative epoch", func(r *MigrationSessionRequest) { r.ClaimEpoch = -1 }, awserrors.ErrorValidationError},
		{"bad session name", func(r *MigrationSessionRequest) { r.SessionName = "a/b" }, awserrors.ErrorValidationError},
		{"bad job character", func(r *MigrationSessionRequest) { r.JobID = "mig.1" }, awserrors.ErrorValidationError},
	}
	for _, tc := range cases {
		req := migrationRequest(role, testMigrationJobID, 1)
		tc.mutate(&req)
		creds, err := svc.AssumeRoleForMigration(t.Context(), req, claimHeld)
		assert.Nil(t, creds, tc.name)
		assertErrorCode(t, err, tc.code)
	}
	creds, err := svc.AssumeRoleForMigration(t.Context(), migrationRequest(role, testMigrationJobID, 1), nil)
	assert.Nil(t, creds)
	assertErrorCode(t, err, awserrors.ErrorMissingParameter)
	assert.Zero(t, sessionCount(t, svc, nc))
}

// Revoking one epoch of one job leaves its other epochs and the other jobs on
// the same role.
func TestRevokeMigrationSessions_OnlyTheJobEpoch(t *testing.T) {
	t.Parallel()

	svc, _ := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
	mint := func(jobID string, epoch int64) string {
		c, err := svc.AssumeRoleForMigration(t.Context(), migrationRequest(role, jobID, epoch), claimHeld)
		require.NoError(t, err)
		return aws.StringValue(c.AccessKeyId)
	}
	revoked := []string{mint("mig-a", 1), mint("mig-a", 1)}
	kept := []string{mint("mig-a", 2), mint("mig-b", 1)}

	n, err := svc.RevokeMigrationSessions(t.Context(), "999999999999", "mig-a", 1)
	require.NoError(t, err)
	assert.Zero(t, n, "another account's job of the same ID")

	n, err = svc.RevokeMigrationSessions(t.Context(), testCallerAccountID, "mig-a", 1)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	for _, akid := range revoked {
		cred, err := svc.LookupSessionCredential(akid)
		require.NoError(t, err)
		assert.Nil(t, cred)
	}
	for _, akid := range kept {
		cred, err := svc.LookupSessionCredential(akid)
		require.NoError(t, err)
		assert.NotNil(t, cred)
	}

	_, err = svc.RevokeMigrationSessions(t.Context(), testCallerAccountID, "mig-a", 0)
	require.Error(t, err)
}

// laggingKV answers Get for chosen keys with an entry a replica still holds
// after the leader committed its delete.
type laggingKV struct {
	jetstream.KeyValue

	mu    sync.Mutex
	stale map[string]jetstream.KeyValueEntry
}

func (k *laggingKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.mu.Lock()
	old := k.stale[key]
	k.mu.Unlock()
	if old != nil {
		return old, nil
	}
	return k.KeyValue.Get(ctx, key)
}

// A revoke commits at the leader; a signed call that reads a lagging replica
// must still see the session as gone.
func TestRevokeMigrationSessions_LaggingReplicaDoesNotRevive(t *testing.T) {
	t.Parallel()

	svc, _ := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
	creds, err := svc.AssumeRoleForMigration(t.Context(), migrationRequest(role, testMigrationJobID, 1), claimHeld)
	require.NoError(t, err)
	akid := aws.StringValue(creds.AccessKeyId)

	kv := sessionsKV(t, svc)
	entry, err := kv.Get(t.Context(), akid)
	require.NoError(t, err)
	lag := &laggingKV{KeyValue: kv, stale: map[string]jetstream.KeyValueEntry{akid: entry}}
	svc.sessions = &kvstore.Store[SessionCredential]{Bucket: kvstore.NewOpenBucket(svc.js, lag, sessionCredentialsConfig())}

	n, err := svc.RevokeMigrationSessions(t.Context(), testCallerAccountID, testMigrationJobID, 1)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	cred, err := svc.LookupSessionCredential(akid)
	require.NoError(t, err)
	assert.Nil(t, cred)
}

// No public or other in-process path can mint a session with migration labels,
// even for a role that trusts the migration service and under its session name.
func TestMintSession_OtherPathsWriteNoMigrationLabels(t *testing.T) {
	t.Parallel()

	svc, _ := newTestSetup(t)
	caller := testCallerARN()
	var akids []string

	both := trustDoc(
		`{"Effect":"Allow","Principal":{"Service":"migration.spinifex.com"},"Action":"sts:AssumeRole"}`,
		`{"Effect":"Allow","Principal":{"AWS":"`+caller+`"},"Action":"sts:AssumeRole"}`)
	shared := createRoleInAccount(t, svc, testCallerAccountID, "shared", both)
	ar, err := svc.AssumeRole(testCallerAccountID, caller, testCallerUserName, basicAssumeRoleInput(*shared.Arn, testMigrationSession))
	require.NoError(t, err)
	akids = append(akids, aws.StringValue(ar.Credentials.AccessKeyId))

	ec2Role := createRoleInAccount(t, svc, testCallerAccountID, "inst", trustPolicyAllowingEC2Service())
	ir, err := svc.AssumeRoleForInstance(testCallerAccountID, *ec2Role.Arn, testInstanceID, defaultDurationSeconds)
	require.NoError(t, err)
	akids = append(akids, aws.StringValue(ir.Credentials.AccessKeyId))

	lambdaRole := createRoleInAccount(t, svc, testCallerAccountID, testLambdaRoleName, lambdaTrustPolicyDoc)
	lr, err := svc.AssumeRoleForLambdaEnvironment(t.Context(), lambdaEnvRequest(*lambdaRole.Arn))
	require.NoError(t, err)
	akids = append(akids, aws.StringValue(lr.Credentials.AccessKeyId))

	seedUser(t, svc, testCallerAccountID, testCallerUserName)
	gt, err := svc.GetSessionToken(testCallerAccountID, testCallerUserName, principalTypeUser,
		testCallerAccessKeyID, &sts.GetSessionTokenInput{})
	require.NoError(t, err)
	akids = append(akids, aws.StringValue(gt.Credentials.AccessKeyId))

	f := newWebIdentityFixture(t, svc, testCallerAccountID)
	wiRole := createRoleForFixture(t, svc, testCallerAccountID, "irsa-app",
		webIdentityTrustPolicy(f.federatedARN, f.issuer, "system:serviceaccount:default:my-sa"))
	wi, err := svc.AssumeRoleWithWebIdentity(&sts.AssumeRoleWithWebIdentityInput{
		RoleArn:          wiRole.Arn,
		RoleSessionName:  aws.String(testMigrationSession),
		WebIdentityToken: aws.String(f.signToken(f.defaultClaims())),
	})
	require.NoError(t, err)
	akids = append(akids, aws.StringValue(wi.Credentials.AccessKeyId))

	cs, err := svc.ContinueSession(testCallerAccountID, PrincipalTypeAssumedRole, "", *shared.Arn)
	require.NoError(t, err)
	akids = append(akids, aws.StringValue(cs.AccessKeyId))

	kv := sessionsKV(t, svc)
	for _, akid := range akids {
		entry, err := kv.Get(t.Context(), akid)
		require.NoError(t, err)
		assert.NotContains(t, string(entry.Value()), "migration_", "record %s", akid)
	}
}

// AssumeRole attributes no caller to the migration service, so a role that
// trusts only the service refuses every signed caller.
func TestAssumeRole_CannotActAsMigrationService(t *testing.T) {
	t.Parallel()

	svc, nc := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
	callers := []string{
		testCallerARN(),
		"arn:aws:sts::" + testCallerAccountID + ":assumed-role/" + testMigrationRoleName + "/" + testMigrationSession,
		"arn:aws:sts::" + testCallerAccountID + ":assumed-role/ecsInstanceRole/i-1",
	}
	for _, caller := range callers {
		out, err := svc.AssumeRole(testCallerAccountID, caller, "c", basicAssumeRoleInput(*role.Arn, testMigrationSession))
		assert.Nil(t, out, caller)
		assertErrorCode(t, err, awserrors.ErrorAccessDenied)
	}
	assert.Zero(t, sessionCount(t, svc, nc))
}

// A run revokes the keys it was given. Another session of the same job and
// epoch, another account's session and an unreadable record all stay, and a
// key that is already gone counts as revoked.
func TestRevokeMigrationSessionKeys_OnlyTheGivenKeys(t *testing.T) {
	t.Parallel()

	svc, _ := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
	mint := func() string {
		c, err := svc.AssumeRoleForMigration(t.Context(), migrationRequest(role, testMigrationJobID, 1), claimHeld)
		require.NoError(t, err)
		return aws.StringValue(c.AccessKeyId)
	}
	run := []string{mint(), mint()}
	sameEpoch := mint()

	kv := sessionsKV(t, svc)
	unrelated := newTestSessionCredential("ASIAUNRELATED0000001")
	unrelated.AccountID = "999999999999"
	require.NoError(t, putSessionCredential(t.Context(), svc.sessions, unrelated))
	_, err := kv.Put(t.Context(), "ASIAUNREADABLE000001", []byte("{not json"))
	require.NoError(t, err)

	require.NoError(t, svc.RevokeMigrationSessionKeys(t.Context(), append(slices.Clone(run), "ASIAALREADYGONE00001")))
	for _, akid := range run {
		cred, err := svc.LookupSessionCredential(akid)
		require.NoError(t, err)
		assert.Nil(t, cred)
	}
	for _, akid := range []string{sameEpoch, unrelated.AccessKeyID, "ASIAUNREADABLE000001"} {
		_, err := kv.Get(t.Context(), akid)
		require.NoError(t, err, "record %s stays", akid)
	}
	require.NoError(t, svc.RevokeMigrationSessionKeys(t.Context(), nil))
}

// failingDeleteKV fails every delete, as a store that lost its leader does.
type failingDeleteKV struct{ jetstream.KeyValue }

func (failingDeleteKV) Delete(context.Context, string, ...jetstream.KVDeleteOpt) error {
	return errors.New("no responders")
}

// A delete that fails is an error that names no key, so the run keeps its hold.
func TestRevokeMigrationSessionKeys_FailedDeleteIsAnError(t *testing.T) {
	t.Parallel()

	svc, _ := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
	c, err := svc.AssumeRoleForMigration(t.Context(), migrationRequest(role, testMigrationJobID, 1), claimHeld)
	require.NoError(t, err)
	akid := aws.StringValue(c.AccessKeyId)

	svc.sessions = &kvstore.Store[SessionCredential]{Bucket: kvstore.NewOpenBucket(svc.js, failingDeleteKV{sessionsKV(t, svc)}, sessionCredentialsConfig())}
	err = svc.RevokeMigrationSessionKeys(t.Context(), []string{akid})
	require.ErrorIs(t, err, ErrMigrationRevokeFailed)
	assert.NotContains(t, err.Error(), akid)
}

// A key that is not a session key is refused before any record is deleted.
func TestRevokeMigrationSessionKeys_RefusesANonSessionKey(t *testing.T) {
	t.Parallel()

	svc, _ := newTestSetup(t)
	role := createRoleInAccount(t, svc, testCallerAccountID, testMigrationRoleName, migrationTrustDoc)
	c, err := svc.AssumeRoleForMigration(t.Context(), migrationRequest(role, testMigrationJobID, 1), claimHeld)
	require.NoError(t, err)
	akid := aws.StringValue(c.AccessKeyId)

	for _, bad := range []string{"", "AKIAEXAMPLE000000001"} {
		require.Error(t, svc.RevokeMigrationSessionKeys(t.Context(), []string{akid, bad}))
	}
	cred, err := svc.LookupSessionCredential(akid)
	require.NoError(t, err)
	assert.NotNil(t, cred)
}
