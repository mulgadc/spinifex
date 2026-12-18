package awsgw_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	awsv1 "github.com/aws/aws-sdk-go/aws"
	v1sts "github.com/aws/aws-sdk-go/service/sts"
	"github.com/go-chi/chi/v5"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	migrationawsapi "github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/passrole"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/pipeline"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw"
)

const (
	restartAccount    = "000000000001"
	restartAssessment = "asmt-restart"
	restartConnection = "conn-restart"
	restartAddress    = "aws_instance.web"
	restartNode       = "gw-1"
	restartApplyMsg   = "Creating resources on Spinifex"
	restartDaemon     = "daemon-1"
	restartInstance   = "i-0restart"
	restartRoleID     = "AROARESTART0000000001"
	restartRoleARN    = "arn:aws:iam::" + restartAccount + ":role/migrate"
)

// staticSessions stands in for STS ContinueSession; the fake OpenTofu ignores the credentials.
type staticSessions struct{}

var _ run.LocalSessions = staticSessions{}

func (staticSessions) ContinueSession(string, string, string, string) (*v1sts.Credentials, error) {
	return &v1sts.Credentials{AccessKeyId: awsv1.String("ASIAMIGRATIONRESTART"), SecretAccessKey: awsv1.String("restart-secret"),
		SessionToken: awsv1.String("restart-token"), Expiration: awsv1.Time(time.Now().Add(time.Hour))}, nil
}

// restartFixture is the cluster state that outlives one gateway process.
type restartFixture struct {
	t       *testing.T
	ns      interface{ ClientURL() string }
	key     []byte
	env     awsgw.MigrationEnv
	store   *run.Store
	creates string
	// pid and release are the apply's process ID file and the FIFO that lets it finish.
	pid     string
	release string
}

// fakeTofu writes an OpenTofu stand-in. Its apply records one create attempt
// for restartAddress, reports the start and its process ID, and finishes the
// create only when the test writes to the release FIFO.
func fakeTofu(t *testing.T, creates, pid, release string) string {
	t.Helper()
	res := `"resource":{"addr":"` + restartAddress + `","resource_type":"aws_instance","resource_name":"web"}`
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"init|state) exit 0 ;;\n" +
		"plan)\n" +
		"  echo '{\"type\":\"planned_change\",\"change\":{" + res + ",\"action\":\"create\"}}'\n" +
		"  echo '{\"type\":\"change_summary\",\"changes\":{\"add\":1,\"change\":0,\"import\":0,\"remove\":0,\"operation\":\"plan\"}}'\n" +
		"  exit 0 ;;\n" +
		"apply)\n" +
		"  echo create >> '" + creates + "'\n" +
		"  echo '{\"type\":\"apply_start\",\"hook\":{" + res + ",\"action\":\"create\"}}'\n" +
		"  echo $$ > '" + pid + "'\n" +
		"  read go < '" + release + "'\n" +
		"  echo '{\"type\":\"apply_complete\",\"hook\":{" + res + ",\"action\":\"create\",\"id_value\":\"" + restartInstance + "\"}}'\n" +
		"  exit 0 ;;\n" +
		"esac\n" +
		"exit 2\n"
	path := filepath.Join(t.TempDir(), "tofu")
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	return path
}

func writeTestCA(t *testing.T) string {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "restart-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return path
}

func newRestartFixture(t *testing.T) *restartFixture {
	t.Helper()
	ns, nc, js := testutil.StartTestJetStream(t)
	dir := t.TempDir()
	creates, pid, release := filepath.Join(dir, "creates"), filepath.Join(dir, "pid"), filepath.Join(dir, "release")
	require.NoError(t, syscall.Mkfifo(release, 0o600))
	t.Setenv("SPINIFEX_MIGRATION_TOFU", fakeTofu(t, creates, pid, release))
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	objs := objectstore.NewMemoryObjectStore()
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	f := &restartFixture{t: t, ns: ns, key: key, creates: creates, pid: pid, release: release,
		store: &run.Store{KV: kv, Objects: objs, Bucket: "spinifex-platform"},
		env: awsgw.MigrationEnv{NATS: nc, STS: staticSessions{}, NodeID: restartNode, Region: gwfix.Region,
			GatewayURL: "https://127.0.0.1:1", S3URL: "https://127.0.0.1:2", CAPath: writeTestCA(t),
			WorkDir: t.TempDir(), Objects: objs, Bucket: "spinifex-platform",
			Roster:      capability.Roster{Gateways: []string{restartNode}, Daemons: []string{restartNode}},
			RecordReady: func() error { return nil }, DaemonApply: true, Roles: restartRoles{},
			Trust: func(_, _ string) (string, error) { return restartRoleID, nil }}}
	// Every roster process stays ready across the gateway restart.
	for _, role := range []string{migrationv1.RoleGateway, migrationv1.RoleDaemon} {
		sub, err := capability.Serve(nc, role, restartNode, func() []string { return nil })
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}
	require.NoError(t, nc.Flush())
	require.NoError(t, (&connect.KVStore{KV: kv}).Create(t.Context(), connect.Record{ConnectionID: restartConnection,
		AccountID: restartAccount, Name: "restart", Status: connect.StatusActive, Region: gwfix.Region,
		DiscoveryRoleARN: "arn:aws:iam::111122223333:role/discovery", DataRoleARN: "arn:aws:iam::111122223333:role/data"}))
	require.NoError(t, f.store.PutAssessment(t.Context(), &run.Assessment{AssessmentID: restartAssessment, AccountID: restartAccount,
		ConnectionID: restartConnection, Status: run.StatusSucceeded, Map: &discover.Map{},
		Summary: &discover.Summary{Verdict: discover.VerdictReady}, Sizes: &run.JobSizes{RecordBytes: 1, ProjectBytes: 1}}))
	return f
}

// createAttempts counts the creates that reached the destination stand-in.
func (f *restartFixture) createAttempts() int {
	raw, err := os.ReadFile(f.creates)
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "create\n")
}

// migrationGateway is one gateway process: its migration wiring and its signed pipeline.
type migrationGateway struct {
	deps   migrationawsapi.Deps
	app    http.Handler
	cancel context.CancelFunc
	nc     *nats.Conn
}

// start composes a gateway with its own cluster connection, as a new process does.
func (f *restartFixture) start() *migrationGateway {
	t := f.t
	nc, err := nats.Connect(f.ns.ClientURL())
	require.NoError(t, err)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	env := f.env
	env.NATS = nc
	deps, regs := awsgw.MigrationSetupForTest(ctx, js, f.key, env)
	require.NotNil(t, deps.Jobs, "the migration jobs are wired")

	encrypted, err := iamdomain.EncryptSecret(gwfix.SecretKey, gwfix.MasterKey)
	require.NoError(t, err)
	gw := withVerifier(gwfix.WithDeps(&pipeline.Config{DisableLogging: true, Region: gwfix.Region}, gwfix.Deps{NATS: nc,
		IAM: &gwfix.PolicyIAM{IAM: gwfix.IAM{MasterKey: gwfix.MasterKey, AccessKeys: map[string]*iamdomain.AccessKey{
			gwfix.AccessKey: {AccessKeyID: gwfix.AccessKey, SecretAccessKey: encrypted, UserName: "alice",
				AccountID: restartAccount, Status: "Active"}}},
			GetUserPoliciesFn: func(_, _ string) ([]iamdomain.PolicyDocument, error) { return allowAllECRDocs(), nil }}}))
	b := dispatch.NewBuilder()
	for _, r := range regs {
		require.NoError(t, b.Register(r))
	}
	gw.Services = b.Build()
	r := chi.NewRouter()
	r.Use(gw.SigV4AuthMiddleware())
	r.HandleFunc("/*", gw.Request)
	g := &migrationGateway{deps: deps, app: r, cancel: cancel, nc: nc}
	t.Cleanup(func() { g.stop() })
	return g
}

// stop runs the gateway stop path, then ends the process context and connection.
func (g *migrationGateway) stop() {
	awsgw.DrainMigrationsForTest(g.deps, 30*time.Second)
	g.cancel()
	g.nc.Close()
}

// call sends one SigV4-signed spinifex-migration request.
func (g *migrationGateway) call(t *testing.T, action string, in any) (int, map[string]any) {
	t.Helper()
	code, out, err := g.send(t, action, in)
	require.NoError(t, err)
	return code, out
}

func (g *migrationGateway) send(t *testing.T, action string, in any) (int, map[string]any, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return 0, nil, err
	}
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	req.Host = "localhost:9999"
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "SpinifexMigration."+action)
	gwfix.SignRequestAs(t, req, body, gwfix.AccessKey, gwfix.SecretKey, migrationawsapi.ServiceName, time.Now().UTC())
	resp := doRequest(g.app, req)
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	err = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out, err
}

// describe reads one migration through signed DescribeMigrations. It returns
// nil unless the answer names exactly that job.
func (g *migrationGateway) describe(t *testing.T, id string) map[string]any {
	code, out, err := g.send(t, "DescribeMigrations", map[string]any{"MigrationIds": []string{id}})
	if err != nil || code != http.StatusOK {
		return nil
	}
	migs, _ := out["Migrations"].([]any)
	if len(migs) != 1 {
		return nil
	}
	m, _ := migs[0].(map[string]any)
	if m["MigrationId"] != id {
		return nil
	}
	return m
}

// copyDone writes the executor's copied transition for a job with nothing to copy.
func (f *restartFixture) copyDone(id string) {
	_, err := f.store.UpdateMigration(f.t.Context(), restartAccount, id, func(m *run.Migration) error {
		m.CopyState, m.PlanStored, m.Progress = run.CopyCopied, true, 60
		m.CopyResults = &generate.CopyResults{RootAMI: map[string]string{}, Volumes: map[string]string{}}
		return nil
	})
	require.NoError(f.t, err)
}

// restartRoles resolves every role of the test account as one existing role.
type restartRoles struct{}

var _ passrole.Resolver = restartRoles{}

func (restartRoles) ResolveRole(_, roleARN string) (passrole.Role, error) {
	return passrole.Role{ARN: roleARN, Name: "migrate", ID: restartRoleID}, nil
}

// daemonSessions issues one static passed-role session after the claim check.
type daemonSessions struct{}

var _ run.RoleSessions = daemonSessions{}

func (daemonSessions) IssueRoleSession(ctx context.Context, _ string, _ run.RoleBinding, _ string, _ int64, check func(context.Context) error) (*v1sts.Credentials, error) {
	if err := check(ctx); err != nil {
		return nil, err
	}
	return &v1sts.Credentials{AccessKeyId: awsv1.String("ASIADAEMONRESTART"), SecretAccessKey: awsv1.String("daemon-secret"),
		SessionToken: awsv1.String("daemon-token"), Expiration: awsv1.Time(time.Now().Add(time.Hour))}, nil
}

func (daemonSessions) RevokeRoleSessions(context.Context, string, string, int64) error { return nil }

// execWorkers run each command of a run as a real child of the fake OpenTofu
// in one directory, and prove each stop.
type execWorkers struct{ root string }

var _ run.ApplyWorkers = execWorkers{}

func (w execWorkers) Open(runID string, h run.WorkerHooks) run.Worker {
	return &execWorker{dir: filepath.Join(w.root, runID), runID: runID, hooks: h}
}

type execWorker struct {
	dir   string
	runID string
	hooks run.WorkerHooks
}

func (w *execWorker) RunWorker(ctx context.Context, job run.WorkerJob) (run.WorkerResult, error) {
	if _, err := w.hooks.Issue(ctx); err != nil {
		return run.WorkerResult{}, err
	}
	for name, body := range job.Files {
		path := filepath.Join(w.dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return run.WorkerResult{}, err
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return run.WorkerResult{}, err
		}
	}
	err := (&run.ExecRunner{Path: os.Getenv("SPINIFEX_MIGRATION_TOFU"), StopWait: time.Second}).Run(ctx, w.dir, nil, job.Line, job.Args...)
	res := run.WorkerResult{Lock: []byte("version = \"6.0.0\"\n"), Stop: &run.QuiescentReceipt{RunID: w.runID,
		ConnsJoined: true, UnitStopped: true, CgroupEmpty: true, StoppedAt: time.Now().UnixMilli()}}
	if rerr := w.hooks.Revoke(context.WithoutCancel(ctx), nil); rerr != nil {
		return res, errors.Join(err, rerr)
	}
	if err != nil {
		return res, err
	}
	exit := 0
	res.Exit = &exit
	switch job.Args[0] {
	case "plan":
		sum := sha256.Sum256([]byte("plan-" + w.runID))
		res.PlanDigest = hex.EncodeToString(sum[:])
	case "apply":
		res.State = []byte(`{"version":4,"terraform_version":"1.9.0","serial":1,"lineage":"restart-lineage","outputs":{},` +
			`"resources":[{"mode":"managed","type":"aws_instance","name":"web","instances":[{"attributes":{"id":"` + restartInstance + `"}}]}]}`)
	}
	return res, nil
}

// startDaemon runs a daemon executor with apply on the cluster of f until the test ends.
func (f *restartFixture) startDaemon() {
	t := f.t
	nc, err := nats.Connect(f.ns.ClientURL())
	require.NoError(t, err)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	seal, err := run.SealFromMasterKey(f.key)
	require.NoError(t, err)
	ex := &run.Executor{Store: &run.Store{KV: kv, Objects: f.store.Objects, Bucket: f.store.Bucket},
		Admissions: &accounttermination.Gate{NC: nc, JS: js, KV: kv, Bucket: connect.Bucket, Node: restartDaemon,
			Instance: accounttermination.NewInstance(), Role: migrationv1.RoleDaemon},
		Roles: daemonSessions{}, Seal: seal, Workers: execWorkers{root: t.TempDir()},
		WorkDirs: &run.DaemonWorkDirs{Root: t.TempDir(), Clean: func(context.Context, string) error { return nil }},
		Generate: func(*run.Assessment, string, string) (*generate.Project, error) {
			return &generate.Project{Files: map[string][]byte{"main.tf": []byte("# restart\n")},
				Resources: []generate.Planned{{Address: restartAddress, Kind: "Instance"}}}, nil
		},
		NodeID: restartDaemon, Region: gwfix.Region, FlushEvery: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); ex.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
		nc.Close()
	})
}

// releaseApply lets the apply child finish its create.
func (f *restartFixture) releaseApply() {
	w, err := os.OpenFile(f.release, os.O_WRONLY, 0)
	require.NoError(f.t, err)
	_, err = w.WriteString("go\n")
	require.NoError(f.t, err)
	require.NoError(f.t, w.Close())
}

// applyPID is the process ID of the apply child, or 0 before it wrote it.
func (f *restartFixture) applyPID() int {
	raw, err := os.ReadFile(f.pid)
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid
}

// recordRevision is the revision of the job record and of its retry permit.
func (f *restartFixture) recordRevision(id string) (uint64, uint64) {
	m, err := f.store.KV.Get(f.t.Context(), "mig."+restartAccount+"."+id)
	require.NoError(f.t, err)
	p, err := f.store.KV.Get(f.t.Context(), "mretry."+restartAccount+"."+id)
	require.NoError(f.t, err)
	return m.Revision(), p.Revision()
}

// TestMigrationGatewayRestartLeavesTheDaemonApplyInFlight starts a role job
// through signed dispatch, restarts the gateway while the daemon's create of
// an instance is in flight, and reads the same job through the new gateway.
func TestMigrationGatewayRestartLeavesTheDaemonApplyInFlight(t *testing.T) {
	for _, tc := range []struct {
		name string
		// stop ends the first gateway; a lost process also loses its connection first.
		stop func(g *migrationGateway)
	}{
		{name: "drained stop", stop: func(g *migrationGateway) { g.stop() }},
		{name: "lost process", stop: func(g *migrationGateway) { g.nc.Close(); g.stop() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestartFixture(t)
			first := f.start()

			code, out := first.call(t, "StartMigration", map[string]any{"AssessmentId": restartAssessment,
				"ClientToken": "restart-1", "ServiceRoleArn": restartRoleARN})
			require.Equal(t, http.StatusOK, code, "StartMigration: %v", out)
			id, _ := out["MigrationId"].(string)
			require.NotEmpty(t, id)
			f.copyDone(id)
			f.startDaemon()

			require.Eventually(t, func() bool { return f.createAttempts() == 1 && f.applyPID() > 0 }, 10*time.Second, 10*time.Millisecond,
				"the daemon apply reaches the create of %s", restartAddress)
			var claimed *run.Migration
			require.Eventually(t, func() bool {
				m, err := f.store.GetMigration(t.Context(), restartAccount, id)
				claimed = m
				return err == nil && slices.Contains(m.Started, restartAddress)
			}, 10*time.Second, 10*time.Millisecond, "the record shows the create of %s in flight", restartAddress)
			require.Equal(t, run.ApplyClaimed, claimed.ApplyState)
			require.Equal(t, run.ApplyNodeDaemon, claimed.ApplyNode)
			require.Equal(t, restartDaemon, claimed.ClaimNode)
			require.Eventually(t, func() bool {
				m := first.describe(t, id)
				return m != nil && m["Status"] == run.StatusRunning && m["Phase"] == run.PhaseApply && m["StatusMessage"] == restartApplyMsg
			}, 10*time.Second, 10*time.Millisecond, "signed DescribeMigrations shows the apply in flight")

			tc.stop(first)
			second := f.start()

			after := second.describe(t, id)
			require.NotNil(t, after, "the restarted gateway reads the same job")
			assert.Equal(t, run.StatusRunning, after["Status"])
			assert.Equal(t, run.PhaseApply, after["Phase"])
			assert.Equal(t, restartApplyMsg, after["StatusMessage"])
			rec, err := f.store.GetMigration(t.Context(), restartAccount, id)
			require.NoError(t, err)
			assert.Equal(t, run.ApplyClaimed, rec.ApplyState, "the restart neither fails nor ends the apply")
			assert.Equal(t, claimed.ClaimNode, rec.ClaimNode)
			assert.Equal(t, claimed.ClaimEpoch, rec.ClaimEpoch)
			assert.Equal(t, claimed.ApplyGen, rec.ApplyGen)
			assert.NoError(t, syscall.Kill(f.applyPID(), 0), "the apply child outlives the gateway")
			assert.Equal(t, 1, f.createAttempts())

			recRev, permitRev := f.recordRevision(id)
			code, out = second.call(t, "RetryMigration", map[string]any{"MigrationId": id})
			assert.Equal(t, http.StatusBadRequest, code, "a retry of a running apply is refused: %v", out)
			gotRec, gotPermit := f.recordRevision(id)
			assert.Equal(t, recRev, gotRec, "the refused retry writes no record")
			assert.Equal(t, permitRev, gotPermit, "the refused retry writes no permit")

			f.releaseApply()
			require.Eventually(t, func() bool {
				m := second.describe(t, id)
				return m != nil && m["Status"] == run.StatusSucceeded
			}, 10*time.Second, 10*time.Millisecond, "the daemon finishes the same job")
			done, err := f.store.GetMigration(t.Context(), restartAccount, id)
			require.NoError(t, err)
			assert.Equal(t, run.ApplyDone, done.ApplyState)
			assert.Equal(t, claimed.ClaimEpoch, done.ClaimEpoch)
			require.NotNil(t, done.Checkpoint)
			require.NotNil(t, done.Intent)
			assert.Equal(t, run.IntentSettled, done.Intent.State)
			assert.Equal(t, 1, f.createAttempts(), "the create ran once")
		})
	}
}

// A gateway admits the starts and retries of role jobs, and its cleanup asks
// every daemon, only when daemon apply is on.
func TestTheGatewayAdmitsRoleJobsOnlyWithDaemonApply(t *testing.T) {
	f := newRestartFixture(t)
	js, err := jetstream.New(f.env.NATS)
	require.NoError(t, err)
	for _, on := range []bool{false, true} {
		env := f.env
		env.DaemonApply = on
		deps, _ := awsgw.MigrationSetupForTest(t.Context(), js, f.key, env)
		jobs, ok := deps.Jobs.(*run.Service)
		require.True(t, ok)
		require.NotNil(t, jobs.RoleStarts)
		assert.Equal(t, on, jobs.RoleStarts(), "role starts with daemon apply %v", on)
		assert.Equal(t, on, awsgw.GatewayCleanupConfigForTest(deps, env).DaemonApply)
	}
}

// The gateway takes daemon apply from its node config: on only when both
// migration settings are on.
func TestTheGatewayTakesDaemonApplyFromItsNodeConfig(t *testing.T) {
	f := newRestartFixture(t)
	js, err := jetstream.New(f.env.NATS)
	require.NoError(t, err)
	for _, tc := range []struct{ enabled, daemonApply, want bool }{
		{false, false, false}, {false, true, false}, {true, false, false}, {true, true, true},
	} {
		cfg := &config.ClusterConfig{Node: "n1", Nodes: map[string]config.Config{"n1": {
			Migration: config.MigrationConfig{Enabled: tc.enabled, DaemonApply: tc.daemonApply}}}}
		node := awsgw.MigrationNodeEnvForTest(cfg)
		assert.Equal(t, tc.want, node.DaemonApply, "enabled %v, daemon_apply %v", tc.enabled, tc.daemonApply)

		env := f.env
		env.DaemonApply = node.DaemonApply
		deps, _ := awsgw.MigrationSetupForTest(t.Context(), js, f.key, env)
		jobs, ok := deps.Jobs.(*run.Service)
		require.True(t, ok)
		assert.Equal(t, tc.want, jobs.RoleStarts(), "enabled %v, daemon_apply %v", tc.enabled, tc.daemonApply)
	}
}

// countingSessions is staticSessions that counts each session it continues.
type countingSessions struct{ n *atomic.Int32 }

var _ run.LocalSessions = countingSessions{}

func (c countingSessions) ContinueSession(a, b, d, e string) (*v1sts.Credentials, error) {
	c.n.Add(1)
	return staticSessions{}.ContinueSession(a, b, d, e)
}

// A signed StartAssessment starts a job with the caller's session whether
// daemon apply is on or off.
func TestASignedAssessmentStartsWithEitherDaemonApplySetting(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprintf("daemon apply %v", on), func(t *testing.T) {
			f := newRestartFixture(t)
			var continued atomic.Int32
			f.env.DaemonApply, f.env.STS = on, countingSessions{n: &continued}
			g := f.start()

			code, out := g.call(t, "StartAssessment", map[string]any{"ConnectionId": restartConnection, "ClientToken": "assess-1"})
			require.Equal(t, http.StatusOK, code, "StartAssessment: %v", out)
			id, _ := out["AssessmentId"].(string)
			require.True(t, strings.HasPrefix(id, "asmt-"), "assessment ID %q", id)
			a, err := f.store.GetAssessment(t.Context(), restartAccount, id)
			require.NoError(t, err)
			assert.Equal(t, restartConnection, a.ConnectionID)
			assert.Equal(t, int32(1), continued.Load(), "the assessment runs with the caller's continued session")
		})
	}
}
