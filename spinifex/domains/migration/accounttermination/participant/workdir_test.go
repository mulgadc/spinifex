package participant

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
)

// workDirCluster is gateways gw-a and gw-b, each serving its own work
// directory, with the account sealed for op-1 at fence 2.
type workDirCluster struct {
	nc    *nats.Conn
	dirs  map[string]string
	fan   *WorkDirs
	owner *accounttermination.Sealer
}

func newWorkDirCluster(t *testing.T, gateways ...string) *workDirCluster {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	sealer := &accounttermination.Sealer{KV: kv, JS: js, Bucket: connect.Bucket,
		Ready: func(context.Context) bool { return true }, Accounts: terminating{op: "op-1", fence: 2}}
	_, err = sealer.Seal(t.Context(), account, "op-1", 2)
	require.NoError(t, err)
	c := &workDirCluster{nc: nc, dirs: map[string]string{}, owner: sealer,
		fan: &WorkDirs{NC: nc, Gateways: gateways, Wait: time.Second, RetireWait: time.Second, Grace: 20 * time.Millisecond}}
	root := t.TempDir()
	for _, gw := range []string{"gw-a", "gw-b"} {
		c.dirs[gw] = filepath.Join(root, gw)
		c.serve(t, gw, &run.Service{Seals: sealer, Config: run.Config{WorkDir: c.dirs[gw]}})
	}
	return c
}

func (c *workDirCluster) serve(t *testing.T, node string, local run.WorkDirOwners) {
	t.Helper()
	stop, err := ServeWorkDir(c.nc, migrationv1.RoleGateway, node, local)
	require.NoError(t, err)
	t.Cleanup(stop)
}

func (c *workDirCluster) mkdir(t *testing.T, node string, parts ...string) string {
	t.Helper()
	p := filepath.Join(append([]string{c.dirs[node], account}, parts...)...)
	require.NoError(t, os.MkdirAll(p, 0o700))
	return p
}

func TestAWorkDirOnTheSecondGatewayIsFoundAndRetired(t *testing.T) {
	c := newWorkDirCluster(t, "gw-a", "gw-b")
	present, err := c.fan.WorkDirPresent(t.Context(), account)
	require.NoError(t, err)
	assert.False(t, present, "a gateway that never had a work directory answers absent")

	dir := c.mkdir(t, "gw-b", "mig-1")
	present, err = c.fan.WorkDirPresent(t.Context(), account)
	require.NoError(t, err)
	assert.True(t, present)

	require.NoError(t, c.fan.RetireWorkDir(t.Context(), account, "op-1", 2))
	_, err = os.Stat(filepath.Dir(dir))
	require.ErrorIs(t, err, os.ErrNotExist)
	present, err = c.fan.WorkDirPresent(t.Context(), account)
	require.NoError(t, err)
	assert.False(t, present)
}

func TestASilentGatewayLeavesTheWorkDirUnknown(t *testing.T) {
	c := newWorkDirCluster(t, "gw-a", "gw-b", "gw-c")
	dir := c.mkdir(t, "gw-a", "mig-1")
	_, err := c.fan.WorkDirPresent(t.Context(), account)
	require.ErrorIs(t, err, ErrWorkDirUnanswered)
	// Each answering gateway proves the authority and removes its own; the
	// silent one keeps the pass from reading clean.
	err = c.fan.RetireWorkDir(t.Context(), account, "op-1", 2)
	require.ErrorIs(t, err, ErrWorkDirUnanswered)
	assert.NoDirExists(t, dir)
}

func TestAnUnknownRosterIsAnError(t *testing.T) {
	c := newWorkDirCluster(t)
	_, err := c.fan.WorkDirPresent(t.Context(), account)
	require.ErrorIs(t, err, ErrWorkDirUnanswered)
}

func TestADuplicateGatewayLeavesTheWorkDirUnknown(t *testing.T) {
	c := newWorkDirCluster(t, "gw-a", "gw-b")
	c.serve(t, "gw-b", &run.Service{Seals: c.owner, Config: run.Config{WorkDir: c.dirs["gw-b"]}})
	_, err := c.fan.WorkDirPresent(t.Context(), account)
	require.ErrorIs(t, err, ErrWorkDirUnanswered)
}

func TestAForeignReplyLeavesTheWorkDirUnknown(t *testing.T) {
	c := newWorkDirCluster(t, "gw-a", "gw-c")
	sub, err := c.nc.Subscribe(migrationv1.WorkDirSubject(migrationv1.RoleGateway, "gw-c", migrationv1.WorkDirActionPresent), func(msg *nats.Msg) {
		var req migrationv1.WorkDirRequest
		_ = json.Unmarshal(msg.Data, &req)
		data, _ := json.Marshal(migrationv1.WorkDirReply{Node: "gw-a", Role: migrationv1.RoleGateway, AccountID: req.AccountID,
			ContractVersion: migrationv1.WorkDirContractVersion, State: migrationv1.WorkDirAbsent, CorrelationRef: req.CorrelationRef})
		out := nats.NewMsg("")
		out.Data = data
		out.Header.Set(natsmsg.NodeIDHeader, "gw-c")
		_ = msg.RespondMsg(out)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	_, err = c.fan.WorkDirPresent(t.Context(), account)
	require.ErrorIs(t, err, ErrWorkDirUnanswered)
}

func TestAnUnreadableWorkDirIsAnError(t *testing.T) {
	c := newWorkDirCluster(t, "gw-a", "gw-b")
	c.serve(t, "gw-c", &run.Service{Seals: c.owner})
	c.fan.Gateways = []string{"gw-a", "gw-c"}
	_, err := c.fan.WorkDirPresent(t.Context(), account)
	require.ErrorIs(t, err, ErrWorkDirUnanswered)
}

func TestARetireWithoutTheSealOrFenceRemovesNothing(t *testing.T) {
	c := newWorkDirCluster(t, "gw-a", "gw-b")
	dir := c.mkdir(t, "gw-a", "mig-1")

	err := c.fan.RetireWorkDir(t.Context(), account, "op-1", 1)
	require.ErrorIs(t, err, accounttermination.ErrUnknown, "a stale fence")
	assert.DirExists(t, dir)
	err = c.fan.RetireWorkDir(t.Context(), account, "op-2", 3)
	require.ErrorIs(t, err, accounttermination.ErrUnknown, "another operation")
	assert.DirExists(t, dir)

	// An account that was never sealed has no proof to give.
	const unsealed = "000000000002"
	other := filepath.Join(c.dirs["gw-a"], unsealed, "mig-1")
	require.NoError(t, os.MkdirAll(other, 0o700))
	err = c.fan.RetireWorkDir(t.Context(), unsealed, "op-1", 2)
	require.ErrorIs(t, err, accounttermination.ErrUnknown)
	assert.DirExists(t, other)
}

func TestARetireRemovesNothingOutsideTheMigrationDirectories(t *testing.T) {
	c := newWorkDirCluster(t, "gw-a", "gw-b")
	dir := c.mkdir(t, "gw-a", "mig-1")
	stray := c.mkdir(t, "gw-a", "not-a-migration")
	err := c.fan.RetireWorkDir(t.Context(), account, "op-1", 2)
	require.Error(t, err)
	require.NotErrorIs(t, err, accounttermination.ErrUnknown)
	assert.DirExists(t, dir)
	assert.DirExists(t, stray)
}

// stuckDir blocks each read until its context ends, unlike a real os.Lstat.
type stuckDir struct{}

func (stuckDir) WorkDirPresent(ctx context.Context, _ string) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

func (stuckDir) RetireWorkDir(ctx context.Context, _, _ string, _ uint64) error {
	<-ctx.Done()
	return ctx.Err()
}

// A read that stops at its context answers failed inside the requester's
// wait. A real hung mount does not stop, so it gives no reply; the requester
// reads that silence as incomplete too.
func TestAHungGatewayAnswersBeforeTheRequesterGivesUp(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	stop, err := ServeWorkDir(nc, migrationv1.RoleGateway, "gw-a", stuckDir{})
	require.NoError(t, err)
	t.Cleanup(stop)
	_, err = (&WorkDirs{NC: nc, Gateways: []string{"gw-a"}}).WorkDirPresent(t.Context(), account)
	require.ErrorIs(t, err, ErrWorkDirUnanswered)
	assert.Contains(t, err.Error(), "cannot read its work directory")
}

// A daemon's run marker is found and retired through the daemon route, with
// its worker state cleaned first; a silent daemon leaves the pass unknown.
func TestTheFanOutAsksEveryDaemonAndFailsClosed(t *testing.T) {
	c := newWorkDirCluster(t, "gw-a", "gw-b")
	const runID = "0123456789abcdef"
	var cleaned []string
	root := t.TempDir()
	stop, err := ServeWorkDir(c.nc, migrationv1.RoleDaemon, "dm-a", &run.DaemonWorkDirs{Root: root, Seals: c.owner,
		Clean: func(_ context.Context, id string) error { cleaned = append(cleaned, id); return nil }})
	require.NoError(t, err)
	t.Cleanup(stop)
	runs := filepath.Join(root, account, "mig-1", "runs")
	require.NoError(t, os.MkdirAll(runs, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(runs, runID), nil, 0o600))

	present, err := c.fan.WorkDirPresent(t.Context(), account)
	require.NoError(t, err)
	assert.False(t, present, "a fan-out with no daemons does not see the daemon directory")

	c.fan.Daemons = []string{"dm-a"}
	present, err = c.fan.WorkDirPresent(t.Context(), account)
	require.NoError(t, err)
	assert.True(t, present)
	require.NoError(t, c.fan.RetireWorkDir(t.Context(), account, "op-1", 2))
	assert.Equal(t, []string{runID}, cleaned)
	assert.NoDirExists(t, filepath.Join(root, account))

	c.fan.Daemons = []string{"dm-a", "dm-b"}
	_, err = c.fan.WorkDirPresent(t.Context(), account)
	require.ErrorIs(t, err, ErrWorkDirUnanswered)
	assert.Contains(t, err.Error(), "daemon dm-b")
	require.ErrorIs(t, c.fan.RetireWorkDir(t.Context(), account, "op-1", 2), ErrWorkDirUnanswered)
}

// A daemon of an earlier build that answers with an older contract version,
// or that answers on the gateway route only, is not an answer.
func TestAnOldDaemonAnswerFailsClosed(t *testing.T) {
	c := newWorkDirCluster(t, "gw-a", "gw-b")
	sub, err := c.nc.Subscribe(migrationv1.WorkDirSubject(migrationv1.RoleDaemon, "dm-a", migrationv1.WorkDirActionPresent), func(msg *nats.Msg) {
		var req migrationv1.WorkDirRequest
		_ = json.Unmarshal(msg.Data, &req)
		data, _ := json.Marshal(migrationv1.WorkDirReply{Node: "dm-a", Role: migrationv1.RoleDaemon, AccountID: req.AccountID,
			ContractVersion: migrationv1.WorkDirContractVersion - 1, State: migrationv1.WorkDirAbsent, CorrelationRef: req.CorrelationRef})
		out := nats.NewMsg("")
		out.Data = data
		out.Header.Set(natsmsg.NodeIDHeader, "dm-a")
		_ = msg.RespondMsg(out)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	c.fan.Daemons = []string{"dm-a"}
	_, err = c.fan.WorkDirPresent(t.Context(), account)
	require.ErrorIs(t, err, ErrWorkDirUnanswered)
	assert.Contains(t, err.Error(), "old version")

	c.serve(t, "dm-b", &run.Service{Seals: c.owner, Config: run.Config{WorkDir: t.TempDir()}})
	c.fan.Daemons = []string{"dm-b"}
	_, err = c.fan.WorkDirPresent(t.Context(), account)
	require.ErrorIs(t, err, ErrWorkDirUnanswered, "a gateway-role answer does not stand for a daemon")
}
