package migrationcleanup

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination/participant"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAccount = "123456789012"

type cluster struct {
	nc *nats.Conn
	js jetstream.JetStream
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	return &cluster{nc: nc, js: js}
}

func (c *cluster) config(role, workDir string) Config {
	return Config{NC: c.nc, JS: c.js, Role: role, Node: "node-1",
		Roster:  capability.Roster{Gateways: []string{"node-1"}, Daemons: []string{"node-1"}},
		Objects: objectstore.NewMemoryObjectStore(), Bucket: "platform", WorkDir: workDir}
}

func (c *cluster) start(t *testing.T, role, workDir string) *Cleanup {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cl, err := Start(ctx, c.config(role, workDir))
	require.NoError(t, err)
	t.Cleanup(func() { cancel(); cl.Stop() })
	return cl
}

func (c *cluster) askWorkDir(t *testing.T, action string, req migrationv1.WorkDirRequest) migrationv1.WorkDirReply {
	t.Helper()
	data, err := json.Marshal(req)
	require.NoError(t, err)
	msg, err := c.nc.Request(migrationv1.WorkDirSubject(migrationv1.RoleGateway, "node-1", action), data, 5*time.Second)
	require.NoError(t, err)
	var reply migrationv1.WorkDirReply
	require.NoError(t, json.Unmarshal(msg.Data, &reply))
	return reply
}

// A cluster that never enabled migration creates the bucket at startup and
// proves every cleanup route and loop, and no process writes presence.
func TestEveryDisabledProcessStartsTheCleanup(t *testing.T) {
	c := newCluster(t)
	gw := c.start(t, migrationv1.RoleGateway, t.TempDir())
	daemon := c.start(t, migrationv1.RoleDaemon, "")

	kv, err := c.js.KeyValue(t.Context(), connect.Bucket)
	require.NoError(t, err, "the migration bucket exists after startup")
	keys, err := kv.Keys(t.Context())
	if err != nil {
		require.ErrorIs(t, err, jetstream.ErrNoKeysFound)
	}
	assert.Empty(t, keys, "a disabled process writes no presence")

	assert.True(t, gw.Routes())
	assert.False(t, gw.Loop(), "a gateway runs no copy executor")
	assert.True(t, daemon.Routes())
	assert.True(t, daemon.Loop())
	assert.Empty(t, Wiring(func() *Cleanup { return gw }, false, nil, nil).Missing(migrationv1.RoleGateway))
	assert.Empty(t, Wiring(func() *Cleanup { return daemon }, false, nil, nil).Missing(migrationv1.RoleDaemon))
}

// Without a started cleanup a process proves no participant, route or loop.
func TestAProcessWithoutTheCleanupIsNotReady(t *testing.T) {
	none := func() *Cleanup { return nil }
	assert.Equal(t, []string{migrationv1.MissingParticipantComposition},
		Wiring(none, false, nil, nil).Missing(migrationv1.RoleGateway))
	assert.Equal(t, []string{migrationv1.MissingParticipantRoutes, migrationv1.MissingCleanupLoop},
		Wiring(none, false, nil, nil).Missing(migrationv1.RoleDaemon))
	assert.Contains(t, Wiring(none, true, nil, nil).Missing(migrationv1.RoleDaemon), migrationv1.MissingOwnerWiring,
		"an enabled process still needs its owner wiring")
}

// A stopped cleanup, or one whose context ended, no longer proves its routes
// or its loop.
func TestAStoppedCleanupIsNotReady(t *testing.T) {
	c := newCluster(t)
	gw := c.start(t, migrationv1.RoleGateway, t.TempDir())
	gw.Stop()
	assert.False(t, gw.Routes())

	ctx, cancel := context.WithCancel(t.Context())
	daemon, err := Start(ctx, c.config(migrationv1.RoleDaemon, ""))
	require.NoError(t, err)
	t.Cleanup(daemon.Stop)
	cancel()
	assert.Eventually(t, func() bool { return !daemon.Loop() }, 5*time.Second, 10*time.Millisecond)
}

// Run hands over the started cleanup and stops it when its context ends.
func TestRunStopsTheCleanupWithItsContext(t *testing.T) {
	c := newCluster(t)
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan *Cleanup, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, c.config(migrationv1.RoleGateway, t.TempDir()), time.Millisecond, func(cl *Cleanup) { started <- cl })
	}()
	cl := <-started
	assert.True(t, cl.Routes())
	cancel()
	<-done
	assert.False(t, cl.Routes())
}

// A gateway with no work path cannot prove that no directory exists at an
// earlier path, so it answers failed and removes nothing.
func TestAGatewayWithNoWorkPathAnswersFailed(t *testing.T) {
	c := newCluster(t)
	c.start(t, migrationv1.RoleGateway, "")
	for _, action := range []string{migrationv1.WorkDirActionPresent, migrationv1.WorkDirActionRetire} {
		reply := c.askWorkDir(t, action, migrationv1.WorkDirRequest{Node: "node-1", Role: migrationv1.RoleGateway,
			AccountID: testAccount, OperationID: "op-1", Fence: 1, CorrelationRef: "ref-" + action})
		assert.Equal(t, migrationv1.WorkDirFailed, reply.State, action)
		assert.Equal(t, migrationv1.WorkDirReasonStoreError, reply.Reason, action)
	}
	_, err := (&participant.WorkDirs{NC: c.nc, Gateways: []string{"node-1"}}).WorkDirPresent(t.Context(), testAccount)
	assert.Error(t, err)
}

// terminating is IAM for an account that one deletion owns.
type terminating struct{ operationID string }

func (a terminating) AccountTermination(context.Context, string) (string, string, uint64, error) {
	return iamdomain.AccountStatusTerminating, a.operationID, 1, nil
}

// An enabled gateway's job service answers for its own work path and removes
// it only with the cleanup's seal proof: a stale fence removes nothing.
func TestAnEnabledGatewayServesItsJobDirectory(t *testing.T) {
	c := newCluster(t)
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, testAccount, "mig-1"), 0o700))
	cfg := c.config(migrationv1.RoleGateway, "")
	kv, err := connect.OpenBucket(t.Context(), cfg.JS)
	require.NoError(t, err)
	sealer := NewSealer(cfg.NC, cfg.JS, kv, cfg.Roster)
	sealer.Accounts = terminating{operationID: "op-1"}
	jobs := &run.Service{NodeID: "node-1", Seals: sealer, Config: run.Config{WorkDir: dir}}
	cfg.WorkDirOwner = jobs
	cl, err := Start(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(cl.Stop)

	assert.Same(t, sealer, jobs.Seals, "the start leaves the owner's seal proof")
	present, err := (&participant.WorkDirs{NC: c.nc, Gateways: []string{"node-1"}}).WorkDirPresent(t.Context(), testAccount)
	require.NoError(t, err)
	assert.True(t, present)

	mark, err := json.Marshal(accounttermination.Mark{AccountID: testAccount, OperationID: "op-1", Fence: 1})
	require.NoError(t, err)
	for _, key := range []string{accounttermination.ObligationKey(testAccount), accounttermination.SealKey(testAccount)} {
		_, err = cl.KV.Put(t.Context(), key, mark)
		require.NoError(t, err)
	}
	retire := func(fence uint64) migrationv1.WorkDirReply {
		return c.askWorkDir(t, migrationv1.WorkDirActionRetire, migrationv1.WorkDirRequest{Node: "node-1", Role: migrationv1.RoleGateway,
			AccountID: testAccount, OperationID: "op-1", Fence: fence, CorrelationRef: "ref-retire"})
	}

	assert.Equal(t, migrationv1.WorkDirFailed, retire(2).State, "a stale fence")
	assert.DirExists(t, filepath.Join(dir, testAccount, "mig-1"), "a stale fence removes nothing")

	assert.Equal(t, migrationv1.WorkDirAbsent, retire(1).State)
	assert.NoDirExists(t, filepath.Join(dir, testAccount))
}

func TestStartRefusesAnIncompleteConfig(t *testing.T) {
	c := newCluster(t)
	for name, mutate := range map[string]func(*Config){
		"no connection": func(cfg *Config) { cfg.NC = nil },
		"unknown role":  func(cfg *Config) { cfg.Role = "worker" },
		"no node":       func(cfg *Config) { cfg.Node = "" },
		"no bucket":     func(cfg *Config) { cfg.Bucket = "" },
		"no objects":    func(cfg *Config) { cfg.Objects = nil },
	} {
		cfg := c.config(migrationv1.RoleGateway, t.TempDir())
		mutate(&cfg)
		_, err := Start(t.Context(), cfg)
		assert.Error(t, err, name)
	}
}

func cfgKV(t *testing.T, cfg Config) jetstream.KeyValue {
	t.Helper()
	kv, err := connect.OpenBucket(t.Context(), cfg.JS)
	require.NoError(t, err)
	return kv
}

// retireHost is a gateway on node-1 that serves its job directory and holds
// the seal of op-1 at fence 1, as the host of a retirement sees it.
func retireHost(t *testing.T, c *cluster) (Config, string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, testAccount, "mig-1"), 0o700))
	cfg := c.config(migrationv1.RoleGateway, "")
	kv, err := connect.OpenBucket(t.Context(), cfg.JS)
	require.NoError(t, err)
	sealer := NewSealer(cfg.NC, cfg.JS, kv, cfg.Roster)
	sealer.Accounts = terminating{operationID: "op-1"}
	cfg.WorkDirOwner = &run.Service{NodeID: "node-1", Seals: sealer, Config: run.Config{WorkDir: dir}}
	cl, err := Start(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(cl.Stop)
	mark, err := json.Marshal(accounttermination.Mark{AccountID: testAccount, OperationID: "op-1", Fence: 1})
	require.NoError(t, err)
	for _, key := range []string{accounttermination.ObligationKey(testAccount), accounttermination.SealKey(testAccount)} {
		_, err = cl.KV.Put(t.Context(), key, mark)
		require.NoError(t, err)
	}
	cfg.Roster = capability.Roster{Gateways: []string{"node-1"}, Daemons: []string{"old-1"}}
	return cfg, dir
}

// With daemon apply off, a daemon of an earlier build that serves no daemon
// route does not hold the retirement of the gateway directories.
func TestAnOldDaemonDoesNotHoldARetirementWhileDaemonApplyIsOff(t *testing.T) {
	c := newCluster(t)
	cfg, dir := retireHost(t, c)
	w := workDirOwners(cfg)
	assert.Nil(t, w.Daemons)
	require.NoError(t, w.RetireWorkDir(t.Context(), testAccount, "op-1", 1))
	assert.NoDirExists(t, filepath.Join(dir, testAccount))
}

// With daemon apply on, a daemon that does not answer holds the retirement,
// and a started daemon cleans its run state before its directory goes.
func TestAMissingDaemonHoldsARetirementWhileDaemonApplyIsOn(t *testing.T) {
	c := newCluster(t)
	cfg, dir := retireHost(t, c)
	cfg.DaemonApply = true
	err := workDirOwners(cfg).RetireWorkDir(t.Context(), testAccount, "op-1", 1)
	require.ErrorIs(t, err, participant.ErrWorkDirUnanswered)
	assert.Contains(t, err.Error(), "daemon old-1")

	root := t.TempDir()
	const runID = "0123456789abcdef"
	runs := filepath.Join(root, testAccount, "mig-1", "runs")
	require.NoError(t, os.MkdirAll(runs, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(runs, runID), nil, 0o600))
	cleaned := make(chan string, 1)
	dcfg := c.config(migrationv1.RoleDaemon, "")
	dcfg.Node = "node-2"
	sealer := NewSealer(dcfg.NC, dcfg.JS, cfgKV(t, dcfg), dcfg.Roster)
	sealer.Accounts = terminating{operationID: "op-1"}
	dcfg.DaemonWorkDirs = &run.DaemonWorkDirs{Root: root, Seals: sealer,
		Clean: func(_ context.Context, id string) error { cleaned <- id; return nil }}
	ctx, cancel := context.WithCancel(t.Context())
	dl, err := Start(ctx, dcfg)
	require.NoError(t, err)
	t.Cleanup(func() { cancel(); dl.Stop() })

	cfg.Roster.Daemons = []string{"node-2"}
	require.NoError(t, workDirOwners(cfg).RetireWorkDir(t.Context(), testAccount, "op-1", 1))
	assert.Equal(t, runID, <-cleaned)
	assert.NoDirExists(t, filepath.Join(root, testAccount))
	assert.NoDirExists(t, filepath.Join(dir, testAccount))
}

// A daemon's cleanup serves the work directories that it is given, not a
// copy, so the executor that holds the same object shares its lock and its
// seal proof.
func TestTheDaemonCleanupServesTheGivenWorkDirs(t *testing.T) {
	c := newCluster(t)
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, testAccount, "mig-1"), 0o700))
	dirs := &run.DaemonWorkDirs{Root: root, Clean: func(context.Context, string) error { return nil }}
	dcfg := c.config(migrationv1.RoleDaemon, "")
	dcfg.DaemonWorkDirs = dirs
	ctx, cancel := context.WithCancel(t.Context())
	dl, err := Start(ctx, dcfg)
	require.NoError(t, err)
	t.Cleanup(func() { cancel(); dl.Stop() })
	dl.Sealer.Accounts = terminating{operationID: "op-1"}
	mark, err := json.Marshal(accounttermination.Mark{AccountID: testAccount, OperationID: "op-1", Fence: 1})
	require.NoError(t, err)
	for _, key := range []string{accounttermination.ObligationKey(testAccount), accounttermination.SealKey(testAccount)} {
		_, err = dl.KV.Put(t.Context(), key, mark)
		require.NoError(t, err)
	}

	require.NoError(t, dirs.RetireWorkDir(t.Context(), testAccount, "op-1", 1), "the given object has the cleanup's seal proof")
	assert.NoDirExists(t, filepath.Join(root, testAccount))
}
