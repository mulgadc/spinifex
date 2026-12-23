package awsapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	awsv1 "github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	v1sts "github.com/aws/aws-sdk-go/service/sts"
	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/passrole"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

const (
	roleAccount     = "000000000001"
	cannotAssumeMsg = "The role defined by ServiceRoleArn cannot be assumed by the migration service."
	trustsMigration = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"migration.spinifex.com"},"Action":"sts:AssumeRole"}]}`
	trustsOther     = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
)

// Identity policies of the caller.
const (
	allowAll = `{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Action":"spinifex-migration:*","Resource":"*"},
		{"Effect":"Allow","Action":"iam:PassRole","Resource":"*","Condition":{"StringEquals":{"iam:PassedToService":"migration.spinifex.com"}}}]}`
	noPassRole = `{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Action":"spinifex-migration:*","Resource":"*"}]}`
	passToOther = `{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Action":"spinifex-migration:*","Resource":"*"},
		{"Effect":"Allow","Action":"iam:PassRole","Resource":"*","Condition":{"StringEquals":{"iam:PassedToService":"other.service"}}}]}`
	noStart = `{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Action":"spinifex-migration:RetryMigration","Resource":"*"},
		{"Effect":"Allow","Action":"iam:PassRole","Resource":"*"}]}`
)

type activeConnection struct{}

func (activeConnection) Get(context.Context, string, string) (connect.Record, error) {
	return connect.Record{ConnectionID: "conn-1", AccountID: roleAccount, Status: connect.StatusActive, Region: "ap-southeast-2",
		DataRoleARN: "arn:aws:iam::1:role/data"}, nil
}

type callerSessions struct{}

func (callerSessions) ContinueSession(string, string, string, string) (*v1sts.Credentials, error) {
	return &v1sts.Credentials{AccessKeyId: awsv1.String("AKIA"), SecretAccessKey: awsv1.String("s"), SessionToken: awsv1.String("t"),
		Expiration: awsv1.Time(time.Now().Add(time.Hour))}, nil
}

// countingResolver is the real IAM resolver with a read count, an outage and
// a hook that runs between the PassRole read and the trust read.
type countingResolver struct {
	mu    sync.Mutex
	inner passrole.Resolver
	reads int
	fail  error
	after func()
}

func (r *countingResolver) ResolveRole(accountID, roleARN string) (passrole.Role, error) {
	r.mu.Lock()
	r.reads++
	fail, after := r.fail, r.after
	r.mu.Unlock()
	if fail != nil {
		return passrole.Role{}, fail
	}
	role, err := r.inner.ResolveRole(accountID, roleARN)
	if after != nil {
		after()
	}
	return role, err
}

func (r *countingResolver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

// authCall is one authorization that the request asked for.
type authCall struct {
	Action   string
	Resource string
	Keys     iampolicy.ConditionKeys
}

// roleFixture is the real handler over a real job service and a real IAM
// role store. The caller's identity policy is evaluated for each request.
type roleFixture struct {
	t          *testing.T
	kv         jetstream.KeyValue
	jobs       *run.Service
	iam        *iamdomain.IAMServiceImpl
	roles      *countingResolver
	trustFail  error
	trustReads int
	policy     string
	calls      []authCall
	roleARN    string
}

func newRoleFixture(t *testing.T) *roleFixture {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	key, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	iamSvc, err := iamdomain.NewIAMServiceImpl(t.Context(), nc, key)
	require.NoError(t, err)
	accounts, err := js.KeyValue(t.Context(), iamdomain.KVBucketAccounts)
	require.NoError(t, err)
	acct, err := json.Marshal(iamdomain.Account{AccountID: roleAccount, AccountName: "tenant", Status: iamdomain.AccountStatusActive})
	require.NoError(t, err)
	_, err = accounts.Put(t.Context(), roleAccount, acct)
	require.NoError(t, err)

	store := &run.Store{KV: kv, Objects: objectstore.NewMemoryObjectStore(), Bucket: "spinifex-platform"}
	gate := &accounttermination.Gate{NC: nc, JS: js, KV: kv, Bucket: connect.Bucket, Node: "gw-1", Instance: "inst-gw-1",
		Role: migrationv1.RoleGateway, Now: time.Now}
	f := &roleFixture{t: t, kv: kv, iam: iamSvc, policy: allowAll,
		roles: &countingResolver{inner: iamdomain.NewRoleResolver(iamSvc)},
		jobs: &run.Service{Store: store, Connections: activeConnection{}, Local: callerSessions{}, NodeID: "gw-1",
			Background: t.Context(), Config: run.Config{Region: "ap-southeast-2", WorkDir: t.TempDir()}, Admissions: gate}}
	require.NoError(t, store.PutAssessment(t.Context(), &run.Assessment{AssessmentID: "asmt-1", AccountID: roleAccount, ConnectionID: "conn-1",
		Status: run.StatusSucceeded, Map: &discover.Map{}, Summary: &discover.Summary{Verdict: discover.VerdictReady},
		Sizes: &run.JobSizes{RecordBytes: 1, ProjectBytes: 1}}))
	f.roleARN = f.createRole("migrate", trustsMigration)
	return f
}

func (f *roleFixture) createRole(name, trust string) string {
	f.t.Helper()
	out, err := f.iam.CreateRole(roleAccount, &iam.CreateRoleInput{RoleName: awsv1.String(name), Path: awsv1.String("/team/"),
		AssumeRolePolicyDocument: awsv1.String(trust)})
	require.NoError(f.t, err)
	return awsv1.StringValue(out.Role.Arn)
}

func (f *roleFixture) deleteRole(name string) {
	f.t.Helper()
	_, err := f.iam.DeleteRole(roleAccount, &iam.DeleteRoleInput{RoleName: awsv1.String(name)})
	require.NoError(f.t, err)
}

func (f *roleFixture) deps() awsapi.Deps {
	trust := stsdomain.ServiceRoleTrust(f.iam, migrationv1.ServicePrincipal)
	return awsapi.Deps{Connections: &fakeConnections{}, Jobs: f.jobs, Ready: readyNow, Roles: f.roles,
		Trust: func(accountID, roleARN string) (string, error) {
			f.trustReads++
			if f.trustFail != nil {
				return "", f.trustFail
			}
			return trust(accountID, roleARN)
		}}
}

// call runs one signed request through the real handler as the user u.
func (f *roleFixture) call(deps awsapi.Deps, action, body string) (map[string]string, error) {
	f.t.Helper()
	raw, err := f.callRaw(deps, action, body)
	if err != nil {
		return nil, err
	}
	var out map[string]string
	require.NoError(f.t, json.Unmarshal(raw, &out))
	return out, nil
}

// callRaw is call with the response body as it is.
func (f *roleFixture) callRaw(deps awsapi.Deps, action, body string) ([]byte, error) {
	f.t.Helper()
	var doc iampolicy.PolicyDocument
	require.NoError(f.t, json.Unmarshal([]byte(f.policy), &doc))
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set("X-Amz-Target", "SpinifexMigration."+action)
	w := httptest.NewRecorder()
	err := awsapi.NewRegistration(deps).Dispatch(w, dispatch.Invocation{
		Request: r, AccountID: roleAccount, Service: awsapi.ServiceName, Region: "ap-southeast-2",
		Authorize: func(service, act string, resources []string, keys iampolicy.ConditionKeys) error {
			for _, res := range resources {
				f.calls = append(f.calls, authCall{Action: service + ":" + act, Resource: res, Keys: keys})
				if iampolicy.EvaluateWithKeys(service+":"+act, res, []iampolicy.PolicyDocument{doc}, keys) != iampolicy.Allow {
					return awserrors.Errorf(awserrors.ErrorAccessDenied, "User: u is not authorized to perform: %s:%s on resource: %s", service, act, res)
				}
			}
			return nil
		},
		Actor: func() (dispatch.Actor, error) {
			return dispatch.Actor{AccountID: roleAccount, PrincipalType: "user", UserName: "u",
				PrincipalARN: "arn:aws:iam::" + roleAccount + ":user/u"}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return w.Body.Bytes(), nil
}

func (f *roleFixture) start(body string) (string, error) {
	f.t.Helper()
	out, err := f.call(f.deps(), "StartMigration", body)
	return out["MigrationId"], err
}

func startBody(token, roleARN string) string {
	b, _ := json.Marshal(map[string]string{"AssessmentId": "asmt-1", "ClientToken": token, "ServiceRoleArn": roleARN})
	return string(b)
}

// jobKeys is every job token, record, status and index key with its revision.
func (f *roleFixture) jobKeys() map[string]uint64 {
	f.t.Helper()
	out := map[string]uint64{}
	for _, filter := range []string{"jobtoken.>", "mig.>", "msum.>", "jobidx.>", "mretry.>"} {
		lister, err := f.kv.ListKeysFiltered(f.t.Context(), filter)
		require.NoError(f.t, err)
		for k := range lister.Keys() {
			e, err := f.kv.Get(f.t.Context(), k)
			require.NoError(f.t, err)
			out[k] = e.Revision()
		}
	}
	return out
}

func requireCode(t *testing.T, err error, code, msg string) {
	t.Helper()
	got, gotMsg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok, "unresolved error %v", err)
	assert.Equal(t, code, got)
	if msg != "" {
		assert.Equal(t, msg, gotMsg)
	}
}

func requireIAMUnavailable(t *testing.T, err error) {
	t.Helper()
	requireCode(t, err, awserrors.ErrorServiceUnavailable, "The IAM service is not available; try again.")
	after, ok := awserrors.ResolveRetryAfter(err)
	require.True(t, ok)
	assert.Equal(t, 5*time.Second, after)
}

// A start with a role is admitted only when the caller may pass the role to
// the migration service and the role trusts that service.
func TestStartMigrationWithRoleBindsTheCheckedRole(t *testing.T) {
	f := newRoleFixture(t)
	id, err := f.start(startBody("tok", f.roleARN))
	require.NoError(t, err)

	m, err := f.jobs.Store.GetMigration(t.Context(), roleAccount, id)
	require.NoError(t, err)
	out, err := f.iam.GetRole(roleAccount, &iam.GetRoleInput{RoleName: awsv1.String("migrate")})
	require.NoError(t, err)
	require.NotNil(t, m.Role)
	assert.Equal(t, f.roleARN, m.Role.RoleARN)
	assert.Equal(t, awsv1.StringValue(out.Role.RoleId), m.Role.RoleID)
	assert.Nil(t, m.Principal, "the job keeps no caller session")
	assert.Contains(t, f.calls, authCall{Action: "iam:PassRole", Resource: f.roleARN,
		Keys: iampolicy.ConditionKeys{iampolicy.KeyPassedToService: migrationv1.ServicePrincipal}})
}

// Each refusal of the action, of PassRole or of the role leaves no token and
// no job.
func TestStartMigrationWithRoleRefusalsWriteNothing(t *testing.T) {
	cases := []struct {
		name   string
		policy string
		setup  func(f *roleFixture) string
		code   string
		msg    string
		reads  bool
	}{
		{name: "action denied", policy: noStart, code: awserrors.ErrorAccessDenied},
		{name: "PassRole denied", policy: noPassRole, code: awserrors.ErrorAccessDenied, reads: true},
		{name: "PassRole to another service", policy: passToOther, code: awserrors.ErrorAccessDenied, reads: true},
		{name: "role in another account", code: awserrors.ErrorValidationException, msg: cannotAssumeMsg,
			setup: func(*roleFixture) string { return "arn:aws:iam::999999999999:role/team/migrate" }},
		{name: "malformed role", code: awserrors.ErrorValidationException, msg: cannotAssumeMsg,
			setup: func(*roleFixture) string { return "arn:aws:iam::" + roleAccount + ":user/team/migrate" }},
		{name: "missing role", code: awserrors.ErrorValidationException, msg: cannotAssumeMsg, reads: true,
			setup: func(*roleFixture) string { return "arn:aws:iam::" + roleAccount + ":role/team/ghost" }},
		{name: "role that does not trust the service", code: awserrors.ErrorValidationException, msg: cannotAssumeMsg, reads: true,
			setup: func(f *roleFixture) string { return f.createRole("other", trustsOther) }},
		{name: "role made again between the reads", code: awserrors.ErrorValidationException, msg: cannotAssumeMsg, reads: true,
			setup: func(f *roleFixture) string {
				f.roles.after = func() {
					f.deleteRole("migrate")
					f.createRole("migrate", trustsMigration)
				}
				return f.roleARN
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoleFixture(t)
			if tc.policy != "" {
				f.policy = tc.policy
			}
			roleARN := f.roleARN
			if tc.setup != nil {
				roleARN = tc.setup(f)
			}
			before := f.jobKeys()

			_, err := f.start(startBody("tok", roleARN))

			requireCode(t, err, tc.code, tc.msg)
			assert.Equal(t, before, f.jobKeys(), "no token and no job")
			assert.Equal(t, tc.reads, f.roles.count() > 0, "IAM role reads")
		})
	}
}

// The PassRole check names the role and the migration service, so a policy
// that lets the caller pass roles only to another service denies the start.
func TestStartMigrationPassRoleNamesTheMigrationService(t *testing.T) {
	f := newRoleFixture(t)
	f.policy = passToOther
	_, err := f.start(startBody("tok", f.roleARN))
	requireCode(t, err, awserrors.ErrorAccessDenied, "")
	assert.Equal(t, authCall{Action: "iam:PassRole", Resource: f.roleARN,
		Keys: iampolicy.ConditionKeys{iampolicy.KeyPassedToService: "migration.spinifex.com"}}, f.calls[len(f.calls)-1])
}

// An IAM store that cannot be read gives a retryable 503 and writes nothing.
func TestStartMigrationWithRoleIAMOutage(t *testing.T) {
	for name, set := range map[string]func(f *roleFixture){
		"role read":  func(f *roleFixture) { f.roles.fail = errors.New("nats: timeout") },
		"trust read": func(f *roleFixture) { f.trustFail = errors.New("nats: timeout") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRoleFixture(t)
			set(f)
			before := f.jobKeys()
			_, err := f.start(startBody("tok", f.roleARN))
			requireIAMUnavailable(t, err)
			assert.Equal(t, before, f.jobKeys())
		})
	}
	t.Run("not wired", func(t *testing.T) {
		f := newRoleFixture(t)
		deps := f.deps()
		deps.Roles, deps.Trust = nil, nil
		before := f.jobKeys()
		_, err := f.call(deps, "StartMigration", startBody("tok", f.roleARN))
		requireIAMUnavailable(t, err)
		assert.Equal(t, before, f.jobKeys())
	})
}

// A start with a ServiceRoleArn that is not valid is refused before any IAM
// read or write.
func TestStartMigrationRefusesAnInvalidRole(t *testing.T) {
	f := newRoleFixture(t)
	before := f.jobKeys()
	long := "arn:aws:iam::" + roleAccount + ":role/" + strings.Repeat("r", 2048)
	for _, bad := range []string{"arn:aws:iam::" + roleAccount + ":role", long, "arn:aws:iam::" + roleAccount + ":role/a b"} {
		_, err := f.start(startBody("tok", bad))
		requireCode(t, err, awserrors.ErrorValidationException, "")
	}
	assert.Zero(t, f.roles.count())
	assert.Zero(t, f.trustReads)
	assert.Equal(t, before, f.jobKeys())
}

// A start with no ServiceRoleArn is refused and writes nothing.
func TestStartMigrationNeedsARole(t *testing.T) {
	f := newRoleFixture(t)
	before := f.jobKeys()
	_, err := f.start(`{"AssessmentId":"asmt-1","ClientToken":"tok"}`)
	requireCode(t, err, awserrors.ErrorValidationException, "ServiceRoleArn is required.")
	assert.Zero(t, f.roles.count())
	assert.Equal(t, before, f.jobKeys(), "a start with no role writes nothing")
}

// A replay of the same start returns the same job without an IAM read, so it
// survives a role that lost its trust and a caller that lost PassRole.
func TestStartMigrationReplayReadsNoRole(t *testing.T) {
	f := newRoleFixture(t)
	id, err := f.start(startBody("tok", f.roleARN))
	require.NoError(t, err)
	reads := f.roles.count()
	before := f.jobKeys()

	_, err = f.iam.UpdateAssumeRolePolicy(roleAccount, &iam.UpdateAssumeRolePolicyInput{RoleName: awsv1.String("migrate"),
		PolicyDocument: awsv1.String(trustsOther)})
	require.NoError(t, err)
	f.policy = noPassRole
	again, err := f.start(startBody("tok", f.roleARN))
	require.NoError(t, err)
	assert.Equal(t, id, again)
	assert.Equal(t, reads, f.roles.count(), "a replay reads no role")
	assert.Equal(t, before, f.jobKeys())
}

// A token that is bound to another start gets IdempotentParameterMismatch.
func TestStartMigrationTokenMismatch(t *testing.T) {
	const msg = "The client token is already used by a request with different parameters."
	f := newRoleFixture(t)
	_, err := f.start(startBody("tok", f.roleARN))
	require.NoError(t, err)
	// An earlier release bound the bare token to a job without a role.
	_, err = f.jobs.Store.ClaimToken(t.Context(), roleAccount, "bare", "mig-1")
	require.NoError(t, err)
	other := f.createRole("other", trustsMigration)
	before := f.jobKeys()

	_, err = f.start(startBody("tok", other))
	requireCode(t, err, awserrors.ErrorIdempotentParameterMismatch, msg)
	_, err = f.start(startBody("bare", f.roleARN))
	requireCode(t, err, awserrors.ErrorIdempotentParameterMismatch, msg)
	assert.Equal(t, before, f.jobKeys())
}

// failedRoleJob starts a job with the role and records it as a failed daemon
// apply after a complete copy, with the ready permit that the daemon writes.
func (f *roleFixture) failedRoleJob() string {
	f.t.Helper()
	id, err := f.start(startBody("tok", f.roleARN))
	require.NoError(f.t, err)
	m, err := f.jobs.Store.UpdateMigration(f.t.Context(), roleAccount, id, func(m *run.Migration) error {
		m.Status, m.Phase, m.CopyState, m.PlanStored, m.Progress = run.StatusFailed, run.PhasePlan, run.CopyCopied, true, 60
		m.CopyResults = &generate.CopyResults{RootAMI: map[string]string{}, Volumes: map[string]string{}}
		m.FinishedAt = 1000
		m.ApplyState, m.ApplyGen, m.ClaimEpoch, m.ClaimNode = run.ApplyFailed, 1, 1, "node-a"
		m.ApplyStarted, m.ApplyNode = true, run.ApplyNodeDaemon
		return nil
	})
	require.NoError(f.t, err)
	raw, err := json.Marshal(run.RetryPermit{AccountID: roleAccount, MigrationID: id, Role: *m.Role, Gen: 1,
		State: run.PermitReady, FailedEpoch: 1})
	require.NoError(f.t, err)
	_, err = f.kv.Put(f.t.Context(), "mretry."+roleAccount+"."+id, raw)
	require.NoError(f.t, err)
	return id
}

// permitState reads the state of the retry permit of a job.
func (f *roleFixture) permitState(id string) string {
	f.t.Helper()
	e, err := f.kv.Get(f.t.Context(), "mretry."+roleAccount+"."+id)
	require.NoError(f.t, err)
	var p run.RetryPermit
	require.NoError(f.t, json.Unmarshal(e.Value(), &p))
	return p.State
}

// A retry of a job with a role checks the role again. A caller that may not
// pass it, or a role made again under the same ARN, is refused and the job
// and its token do not change.
func TestRetryMigrationChecksTheRoleOfTheJob(t *testing.T) {
	retry := func(f *roleFixture, id string) error {
		_, err := f.call(f.deps(), "RetryMigration", `{"MigrationId":"`+id+`"}`)
		return err
	}
	for name, tc := range map[string]struct {
		set  func(f *roleFixture)
		code string
		msg  func(id string) string
	}{
		"Retry allowed without PassRole": {
			set: func(f *roleFixture) {
				f.policy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"spinifex-migration:RetryMigration","Resource":"*"}]}`
			},
			code: awserrors.ErrorAccessDenied,
		},
		"PassRole revoked": {set: func(f *roleFixture) { f.policy = noPassRole }, code: awserrors.ErrorAccessDenied},
		"role deleted": {
			set:  func(f *roleFixture) { f.deleteRole("migrate") },
			code: awserrors.ErrorValidationException,
			msg:  func(string) string { return cannotAssumeMsg },
		},
		"role made again under the same ARN": {
			set: func(f *roleFixture) {
				f.deleteRole("migrate")
				f.createRole("migrate", trustsMigration)
			},
			code: awserrors.ErrorValidationException,
			msg: func(id string) string {
				return "The role of migration " + id + " was replaced; start a new migration with the role."
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRoleFixture(t)
			id := f.failedRoleJob()
			tc.set(f)
			before := f.jobKeys()

			err := retry(f, id)

			msg := ""
			if tc.msg != nil {
				msg = tc.msg(id)
			}
			requireCode(t, err, tc.code, msg)
			assert.Equal(t, before, f.jobKeys(), "the job revision and its token do not change")
		})
	}

	t.Run("allowed", func(t *testing.T) {
		f := newRoleFixture(t)
		id := f.failedRoleJob()
		before := f.jobKeys()
		require.NoError(t, retry(f, id))
		assert.Contains(t, f.calls, authCall{Action: "iam:PassRole", Resource: f.roleARN,
			Keys: iampolicy.ConditionKeys{iampolicy.KeyPassedToService: migrationv1.ServicePrincipal}})
		assert.Equal(t, run.PermitRequested, f.permitState(id), "the retry is recorded for the daemon")
		after := f.jobKeys()
		delete(before, "mretry."+roleAccount+"."+id)
		delete(after, "mretry."+roleAccount+"."+id)
		assert.Equal(t, before, after, "the request writes only the permit")
	})
}

// A start must pass a role, and a start or retry with one is accepted.
func TestAStartNeedsARoleAndARoleJobRetries(t *testing.T) {
	f := newRoleFixture(t)
	id := f.failedRoleJob()
	before := f.jobKeys()
	_, err := f.start(`{"AssessmentId":"asmt-1","ClientToken":"legacy"}`)
	requireCode(t, err, awserrors.ErrorValidationException, "ServiceRoleArn is required.")
	assert.Equal(t, before, f.jobKeys(), "a start with no role writes nothing")

	started, err := f.start(startBody("tok-2", f.roleARN))
	require.NoError(t, err)
	m, err := f.jobs.Store.GetMigration(t.Context(), roleAccount, started)
	require.NoError(t, err)
	require.NotNil(t, m.Role)
	_, err = f.call(f.deps(), "RetryMigration", `{"MigrationId":"`+id+`"}`)
	require.NoError(t, err)
	assert.Equal(t, run.PermitRequested, f.permitState(id))
}

// A retry of a job that an earlier gateway started with no role is refused
// with a message that names ServiceRoleArn, and writes nothing. The job
// stays readable.
func TestRetryOfAJobWithNoRoleIsRefusedAndTheJobStaysReadable(t *testing.T) {
	f := newRoleFixture(t)
	const id = "mig-0123456789abcdef"
	require.NoError(t, f.jobs.Store.CreateMigration(t.Context(), &run.Migration{MigrationID: id, AccountID: roleAccount,
		AssessmentID: "asmt-1", ConnectionID: "conn-1", Status: run.StatusFailed, Phase: run.PhaseApply, FinishedAt: 1000,
		CopyState: run.CopyCopied, PlanStored: true, Progress: 60, ApplyNode: "gw-1", ApplyToken: "apply-token", ApplyStarted: true,
		Principal: &run.Principal{AccountID: roleAccount, PrincipalType: "user", UserName: "u"},
		Applied:   []run.AppliedResource{{Address: "aws_vpc.main", Kind: "aws_vpc", Name: "main", Action: "create", State: "applied"}}}))
	m, err := f.jobs.Store.GetMigration(t.Context(), roleAccount, id)
	require.NoError(t, err)
	require.NoError(t, f.jobs.Store.PutResults(t.Context(), m, 5))
	before := f.jobKeys()

	_, err = f.call(f.deps(), "RetryMigration", `{"MigrationId":"`+id+`"}`)
	requireCode(t, err, awserrors.ErrorValidationException,
		"Migration "+id+" was started without a ServiceRoleArn and cannot be retried; start a new migration with a ServiceRoleArn.")
	assert.Zero(t, f.roles.count(), "the refusal reads no role")
	assert.Equal(t, before, f.jobKeys(), "the refused retry writes nothing")

	raw, err := f.callRaw(f.deps(), "DescribeMigrations", `{"MigrationIds":["`+id+`"]}`)
	require.NoError(t, err)
	var described struct {
		Migrations []map[string]any `json:"Migrations"`
	}
	require.NoError(t, json.Unmarshal(raw, &described))
	require.Len(t, described.Migrations, 1)
	assert.Equal(t, id, described.Migrations[0]["MigrationId"])
	assert.Equal(t, run.StatusFailed, described.Migrations[0]["Status"])

	raw, err = f.callRaw(f.deps(), "GetMigrationResults", `{"MigrationId":"`+id+`"}`)
	require.NoError(t, err)
	var results struct {
		Applied []map[string]any `json:"Applied"`
	}
	require.NoError(t, json.Unmarshal(raw, &results))
	require.Len(t, results.Applied, 1)
	assert.Equal(t, "aws_vpc.main", results.Applied[0]["Address"])
}
