package admin

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	operatorv1 "github.com/mulgadc/spinifex/contracts/operator/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	accountteardown "github.com/mulgadc/spinifex/spinifex/operator/accountlifecycle"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationcleanup"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// migrationProcess is one gateway or daemon process with its own connection,
// so a kill drops its routes without a graceful stop.
type migrationProcess struct {
	nc      *nats.Conn
	cancel  context.CancelFunc
	cleanup *migrationcleanup.Cleanup
	gate    *accounttermination.Gate
}

// exit stops the process gracefully: an enabled one records its exit.
func (p *migrationProcess) exit(t *testing.T) {
	t.Helper()
	if p.gate != nil {
		require.NoError(t, p.gate.Exit(t.Context(), nil))
	}
	p.cleanup.Stop()
	p.cancel()
	p.nc.Close()
}

// kill ends the process with no stop and no exit record.
func (p *migrationProcess) kill() {
	p.cancel()
	p.nc.Close()
}

// migrationCluster runs real migration processes on the deletion test's bus.
type migrationCluster struct {
	url     string
	js      jetstream.JetStream
	roster  capability.Roster
	enabled bool
	// enabledOn, when set, names the processes that enable migration.
	enabledOn map[string]bool
	// noBaseDir names the daemon nodes that start with no base_dir.
	noBaseDir map[string]bool
	workDir   map[string]string
	procs     map[string]*migrationProcess
	objects   objectstore.ObjectStore
}

func newMigrationCluster(gateways []string, enabled bool) *migrationCluster {
	return &migrationCluster{roster: capability.Roster{Gateways: gateways, Daemons: []string{"node-1"}},
		enabled: enabled, workDir: map[string]string{}, procs: map[string]*migrationProcess{},
		objects: objectstore.NewMemoryObjectStore()}
}

// serve is the deletion fixture's migration hook: it starts every process.
func (m *migrationCluster) serve(t *testing.T, nc *nats.Conn, js jetstream.JetStream) {
	t.Helper()
	m.url, m.js = nc.ConnectedUrl(), js
	for _, node := range m.roster.Gateways {
		m.workDir[node] = t.TempDir()
		m.start(t, migrationv1.RoleGateway, node)
	}
	for _, node := range m.roster.Daemons {
		m.start(t, migrationv1.RoleDaemon, node)
	}
}

// daemonRoot is the apply work root of the daemon of node; a restart keeps it.
func (m *migrationCluster) daemonRoot(t *testing.T, node string) string {
	key := migrationv1.RoleDaemon + "/" + node
	if m.workDir[key] == "" {
		m.workDir[key] = t.TempDir()
	}
	return m.workDir[key]
}

func (m *migrationCluster) enabledFor(role, node string) bool {
	if m.enabledOn != nil {
		return m.enabledOn[role+"/"+node]
	}
	return m.enabled
}

// start runs one process as its startup does: the cleanup and the capability
// answer whatever the setting is, and the presence gate only when enabled.
func (m *migrationCluster) start(t *testing.T, role, node string) *migrationProcess {
	t.Helper()
	nc, err := nats.Connect(m.url)
	require.NoError(t, err)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	p := &migrationProcess{nc: nc, cancel: cancel}
	t.Cleanup(func() { cancel(); nc.Close() })
	cfg := migrationcleanup.Config{NC: nc, JS: js, Role: role, Node: node,
		Roster: m.roster, Objects: m.objects, Bucket: "platform", WorkDir: m.workDir[node], SweepInterval: 50 * time.Millisecond}
	if role == migrationv1.RoleDaemon && !m.noBaseDir[node] {
		// A daemon with a base_dir has its apply work root, as its startup sets one.
		cfg.DaemonWorkDirs = &run.DaemonWorkDirs{Root: m.daemonRoot(t, node)}
	}
	p.cleanup, err = migrationcleanup.Start(ctx, cfg)
	require.NoError(t, err)
	enabled := m.enabledFor(role, node)
	if enabled {
		p.gate = &accounttermination.Gate{NC: nc, JS: js, KV: p.cleanup.KV, Bucket: connect.Bucket,
			Node: node, Instance: accounttermination.NewInstance(), Role: role}
		p.gate.Follow(ctx, func(string) {})
	}
	installed := func() bool { return true }
	_, err = capability.Serve(nc, role, node,
		migrationcleanup.Wiring(func() *migrationcleanup.Cleanup { return p.cleanup }, enabled, installed, installed).For(role))
	require.NoError(t, err)
	require.NoError(t, nc.Flush())
	m.procs[role+"/"+node] = p
	return p
}

// restart stops the process gracefully, or kills it, and starts it again.
func (m *migrationCluster) restart(t *testing.T, role, node string, kill bool) {
	t.Helper()
	if p := m.procs[role+"/"+node]; kill {
		p.kill()
	} else {
		p.exit(t)
	}
	m.start(t, role, node)
}

func (m *migrationCluster) presence(t *testing.T) []string {
	t.Helper()
	kv, err := m.js.KeyValue(t.Context(), connect.Bucket)
	require.NoError(t, err, "the migration bucket exists after startup")
	keys, err := kv.ListKeysFiltered(t.Context(), "live.>")
	require.NoError(t, err)
	var out []string
	for k := range keys.Keys() {
		out = append(out, k)
	}
	return out
}

// baseDeletion is the base result: a deletion whose migration participant is
// a stub that always reports clean, so no migration process takes part.
func baseDeletion(t *testing.T) *accountDeletionJob {
	t.Helper()
	gw := newDeleteAccountGateway(t)
	account := newTenantAccount(t, gw, "tenant@example.com")
	_, err := gw.deleteAccount(t.Context(), deleteAccountBody(t, account.AccountID, "tenant@example.com", deleteClientToken))
	require.NoError(t, err)
	return awaitState(t, gw, account.AccountID, operatorv1.DeletionStateCompleted)
}

// deleteOn runs a signed deletion of a new tenant and returns its end state.
func deleteOn(t *testing.T, gw Deps, account string) *accountDeletionJob {
	t.Helper()
	_, err := gw.deleteAccount(t.Context(), deleteAccountBody(t, account, "tenant@example.com", deleteClientToken))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return describeDeletion(t, gw, account).State != operatorv1.DeletionStateRunning
	}, 60*time.Second, 10*time.Millisecond)
	return describeDeletion(t, gw, account)
}

func assertBaseResult(t *testing.T, gw Deps, base, job *accountDeletionJob, account string) {
	t.Helper()
	require.Equal(t, operatorv1.DeletionStateCompleted, job.State, job.Error)
	assert.Equal(t, base.Error, job.Error)
	assert.Equal(t, timeless(base.Stages), timeless(job.Stages))
	_, err := gw.IAM.GetAccount(account)
	assert.Error(t, err, "the account record is gone")
}

// timeless is the stage results without their elapsed times.
func timeless(stages []accountteardown.StageResult) []accountteardown.StageResult {
	out := slices.Clone(stages)
	for i := range out {
		out[i].Elapsed = ""
	}
	return out
}

// drainBudget lets a blocked participant end its drain in a test.
func drainBudget(d time.Duration) accountteardown.ClusterOption {
	return func(e *accountteardown.Engine) {
		for i := range e.Participants {
			e.Participants[i].Declaration.DrainBudget = d
		}
	}
}

// A cluster on which no process enables migration deletes an account as the
// base does, also after a gateway restarts gracefully or is killed without an
// exit and started again, and no process writes presence.
func TestAnAllDisabledClusterDeletesAsTheBase(t *testing.T) {
	t.Parallel()
	base := baseDeletion(t)
	for name, before := range map[string]func(*testing.T, *migrationCluster){
		"started":           func(*testing.T, *migrationCluster) {},
		"gateway restarted": func(t *testing.T, m *migrationCluster) { m.restart(t, migrationv1.RoleGateway, "node-1", false) },
		"gateway killed":    func(t *testing.T, m *migrationCluster) { m.restart(t, migrationv1.RoleGateway, "node-1", true) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMigrationCluster([]string{"node-1"}, false)
			gw := newDeleteAccountCluster(t, m.serve)
			before(t, m)
			account := newTenantAccount(t, gw, "tenant@example.com")
			assertBaseResult(t, gw, base, deleteOn(t, gw, account.AccountID), account.AccountID)
			assert.Empty(t, m.presence(t), "a disabled process writes no presence")
		})
	}
}

// With migration enabled everywhere, an account that never used it deletes
// as the base does: each process evicts the sealed account.
func TestAnEnabledClusterDeletesAProvedEmptyAccountAsTheBase(t *testing.T) {
	t.Parallel()
	base := baseDeletion(t)
	m := newMigrationCluster([]string{"node-1"}, true)
	gw := newDeleteAccountCluster(t, m.serve)
	account := newTenantAccount(t, gw, "tenant@example.com")
	assertBaseResult(t, gw, base, deleteOn(t, gw, account.AccountID), account.AccountID)
	assert.Len(t, m.presence(t), 2, "each enabled process writes its presence")
}

// A daemon with no base_dir never applies, so it holds no work directory and
// does not hold the deletion.
func TestADaemonWithNoBaseDirDoesNotHoldTheDeletion(t *testing.T) {
	base := baseDeletion(t)
	m := newMigrationCluster([]string{"node-1"}, true)
	m.noBaseDir = map[string]bool{"node-1": true}
	gw := newDeleteAccountCluster(t, m.serve)
	account := newTenantAccount(t, gw, "tenant@example.com")
	assertBaseResult(t, gw, base, deleteOn(t, gw, account.AccountID), account.AccountID)
}

// A cluster with mixed settings deletes an account that never used migration
// as the base does, and only the enabled processes write presence.
func TestAMixedSettingsClusterDeletesAProvedEmptyAccountAsTheBase(t *testing.T) {
	t.Parallel()
	base := baseDeletion(t)
	m := newMigrationCluster([]string{"node-1", "node-2"}, false)
	m.roster.Daemons = []string{"node-1", "node-3"}
	m.enabledOn = map[string]bool{migrationv1.RoleGateway + "/node-1": true, migrationv1.RoleDaemon + "/node-1": true}
	gw := newDeleteAccountCluster(t, m.serve)
	account := newTenantAccount(t, gw, "tenant@example.com")
	assertBaseResult(t, gw, base, deleteOn(t, gw, account.AccountID), account.AccountID)
	presence := m.presence(t)
	assert.Len(t, presence, 2, "each enabled process writes its presence")
	for _, key := range presence {
		assert.True(t, strings.HasPrefix(key, "live.node-1."), "a disabled process wrote %s", key)
	}
}

// A work directory on a gateway-only node with migration disabled is removed
// through the seal and fence before the deletion completes, also after that
// gateway restarts gracefully.
func TestADisabledGatewaysWorkDirectoryIsRetiredBeforeTheDeletionCompletes(t *testing.T) {
	t.Parallel()
	base := baseDeletion(t)
	m := newMigrationCluster([]string{"node-1", "node-2"}, false)
	gw := newDeleteAccountCluster(t, m.serve)
	account := newTenantAccount(t, gw, "tenant@example.com")
	dir := filepath.Join(m.workDir["node-2"], account.AccountID, "mig-1")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	m.restart(t, migrationv1.RoleGateway, "node-2", false)

	assertBaseResult(t, gw, base, deleteOn(t, gw, account.AccountID), account.AccountID)
	assert.NoDirExists(t, filepath.Join(m.workDir["node-2"], account.AccountID))
	assert.Empty(t, m.presence(t))
}

// An account with migration data deletes as the base does: the command seals
// it and returns, a daemon's sweeper retires the data and resolves the
// obligation, and the engine's final read is clean. Only the seal stays.
func TestAnAccountWithMigrationDataDeletesThroughTheSweep(t *testing.T) {
	t.Parallel()
	base := baseDeletion(t)
	m := newMigrationCluster([]string{"node-1"}, true)
	gw := newDeleteAccountCluster(t, m.serve)
	account := newTenantAccount(t, gw, "tenant@example.com")
	kv, err := m.js.KeyValue(t.Context(), connect.Bucket)
	require.NoError(t, err)
	require.NoError(t, (&connect.KVStore{KV: kv}).Create(t.Context(), connect.Record{ConnectionID: "conn-1",
		AccountID: account.AccountID, Name: "c", Status: connect.StatusActive}))
	store := &run.Store{KV: kv, Objects: m.objects, Bucket: "platform"}
	require.NoError(t, store.PutProject(t.Context(), account.AccountID, "mig-1", map[string][]byte{"main.tf": []byte("x")}))
	artifacts := func() int {
		out, err := m.objects.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String("platform"), Prefix: aws.String("migration/" + account.AccountID + "/")})
		require.NoError(t, err)
		return len(out.Contents)
	}
	require.Positive(t, artifacts())
	dir := filepath.Join(m.workDir["node-1"], account.AccountID, "mig-1")
	require.NoError(t, os.MkdirAll(dir, 0o700))

	assertBaseResult(t, gw, base, deleteOn(t, gw, account.AccountID), account.AccountID)
	keys, err := kv.ListKeysFiltered(t.Context(), "*."+account.AccountID+".>", "*."+account.AccountID)
	require.NoError(t, err)
	var left []string
	for k := range keys.Keys() {
		left = append(left, k)
	}
	assert.Equal(t, []string{accounttermination.SealKey(account.AccountID)}, left, "only the seal stays")
	assert.Zero(t, artifacts(), "the artifacts are gone")
	assert.NoDirExists(t, filepath.Join(m.workDir["node-1"], account.AccountID))
}

// With no migration terminate responder the participant blocks: the account
// stays TERMINATING and no legacy stage runs.
func TestNoMigrationResponderKeepsTheAccountTerminating(t *testing.T) {
	t.Parallel()
	gw := newDeleteAccountCluster(t, func(*testing.T, *nats.Conn, jetstream.JetStream) {})
	gw.teardownOptions = append(gw.teardownOptions, drainBudget(2*time.Second))
	account := newTenantAccount(t, gw, "tenant@example.com")

	job := deleteOn(t, gw, account.AccountID)
	assert.Equal(t, operatorv1.DeletionStateFailed, job.State)
	assert.Empty(t, job.Stages, "no legacy stage runs")
	stored, err := gw.IAM.GetAccount(account.AccountID)
	require.NoError(t, err)
	assert.Equal(t, "TERMINATING", stored.Status)
}

// A copy whose export was open at the delete, with no proof that it closed,
// blocks the participant: the record keeps its open export, the account stays
// TERMINATING and no legacy stage runs.
func TestAnOpenExportBlocksTheDeletion(t *testing.T) {
	t.Parallel()
	m := newMigrationCluster([]string{"node-1"}, false)
	gw := newDeleteAccountCluster(t, m.serve)
	gw.teardownOptions = append(gw.teardownOptions, drainBudget(2*time.Second))
	account := newTenantAccount(t, gw, "tenant@example.com")
	kv, err := m.js.KeyValue(t.Context(), connect.Bucket)
	require.NoError(t, err)
	store := &run.Store{KV: kv, Objects: m.objects, Bucket: "platform"}
	require.NoError(t, store.CreateMigration(t.Context(), &run.Migration{MigrationID: "mig-1", AccountID: account.AccountID,
		AssessmentID: "asmt-1", ConnectionID: "conn-1", Status: run.StatusRunning, Phase: run.PhaseCopy,
		CopyState: run.CopyCopying, ClaimNode: "node-old", ClaimEpoch: 4, PlanStored: true, ApplyNode: "node-1",
		LeaseExpiresAt: time.Now().Add(-time.Hour).UnixMilli(),
		Principal:      &run.Principal{AccountID: account.AccountID, PrincipalType: "user", UserName: "u"}, Applied: []run.AppliedResource{},
		Volumes: []run.VolumeCopy{{SourceVolumeID: "vol-src1", TargetVolumeID: "vol-t1", ExportNode: "node-old",
			ExportOpen: true, PublishDone: true, Step: run.StepRetained}}}))

	job := deleteOn(t, gw, account.AccountID)
	assert.Equal(t, operatorv1.DeletionStateFailed, job.State)
	assert.Empty(t, job.Stages, "no legacy stage runs")
	stored, err := gw.IAM.GetAccount(account.AccountID)
	require.NoError(t, err)
	assert.Equal(t, "TERMINATING", stored.Status)
	rec, err := store.GetMigration(t.Context(), account.AccountID, "mig-1")
	require.NoError(t, err)
	assert.True(t, rec.Volumes[0].ExportOpen, "the export stays open")
	assert.True(t, rec.DeleteRequested)
}
