package run

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
)

// stuckKV is a bucket whose deletes fail, like a release that lost the bus.
type stuckKV struct{ jetstream.KeyValue }

func (stuckKV) Delete(context.Context, string, ...jetstream.KVDeleteOpt) error {
	return errors.New("bus unreachable")
}

// iam sets the IAM owner of testAccount.
func (h *harness) iam(op string, fence uint64) {
	h.t.Helper()
	accounts, err := h.js.CreateOrUpdateKeyValue(h.t.Context(), jetstream.KeyValueConfig{Bucket: iamdomain.KVBucketAccounts})
	require.NoError(h.t, err)
	raw, err := json.Marshal(iamdomain.Account{AccountID: testAccount, Status: iamdomain.AccountStatusTerminating,
		TerminationOp: &iamdomain.TerminationOp{OperationID: op, Fence: fence}})
	require.NoError(h.t, err)
	_, err = accounts.Put(h.t.Context(), testAccount, raw)
	require.NoError(h.t, err)
}

func (h *harness) drainer() *AccountDrain {
	return &AccountDrain{Store: h.store, Now: h.clock.Now,
		Sealer: &accounttermination.Sealer{KV: h.kv, Accounts: accounttermination.IAMAccounts{Reader: iamdomain.NewAccountStatusReader(h.js)}},
		Census: &accounttermination.Census{JS: h.js, KV: h.kv, Bucket: connect.Bucket, Window: 30 * time.Second, Now: h.clock.Now}}
}

func (h *harness) drain() DrainReport {
	h.t.Helper()
	r, err := h.drainer().Drain(h.t.Context(), testAccount, "op-1", 3)
	require.NoError(h.t, err)
	return r
}

func (h *harness) migration(account, id string, mutate func(*Migration)) {
	h.t.Helper()
	m := &Migration{MigrationID: id, AccountID: account, AssessmentID: "asmt-1", ConnectionID: "conn-1",
		Status: StatusRunning, Phase: PhaseCopy, CopyState: CopyRequested, Applied: []AppliedResource{}}
	if mutate != nil {
		mutate(m)
	}
	require.NoError(h.t, h.store.CreateMigration(h.t.Context(), m))
}

func (h *harness) marked(account, id string) bool {
	h.t.Helper()
	m, err := h.store.GetMigration(h.t.Context(), account, id)
	require.NoError(h.t, err)
	return m.DeleteRequested
}

func (h *harness) process(node, instance, role string) *accounttermination.Gate {
	return &accounttermination.Gate{NC: h.nc, JS: h.js, KV: h.kv, Bucket: connect.Bucket, Node: node, Instance: instance,
		Role: role, Now: h.clock.Now}
}

func reasons(r DrainReport) map[string]string {
	out := map[string]string{}
	for _, b := range r.Blocked {
		out[b.Key] = b.Reason
	}
	return out
}

// Without the owner's proven seal and current IAM fence the drain changes
// nothing.
func TestADrainChangesNothingWithoutTheProvenSeal(t *testing.T) {
	h := newHarness(t)
	h.request()
	d := h.drainer()
	_, err := d.Drain(t.Context(), testAccount, "op-1", 3)
	require.Error(t, err, "no seal")

	require.NoError(t, h.seal("op-1", 3))
	_, err = d.Drain(t.Context(), testAccount, "op-1", 2)
	require.ErrorIs(t, err, accounttermination.ErrOperationMismatch)
	_, err = d.Drain(t.Context(), testAccount, "op-2", 3)
	require.ErrorIs(t, err, accounttermination.ErrOperationMismatch)
	h.iam("op-1", 4)
	_, err = d.Drain(t.Context(), testAccount, "op-1", 3)
	require.ErrorIs(t, err, accounttermination.ErrOperationMismatch, "IAM moved to a later fence")
	assert.False(t, h.marked(testAccount, testMigID))
}

// The drain marks every record of the account, reports the copies that may
// still write, and is done once the executors stop and close them.
func TestADrainMarksEveryRecordAndWaitsForTheCopies(t *testing.T) {
	h := newHarness(t)
	h.migration(testAccount, "mig-req", nil)
	h.migration(testAccount, "mig-live", func(m *Migration) {
		m.CopyState, m.ClaimNode, m.ClaimEpoch, m.PlanStored = CopyCopying, "node-a", 1, true
		m.LeaseExpiresAt = h.clock.Now().Add(leaseDuration).UnixMilli()
	})
	h.migration(testAccount, "mig-open", func(m *Migration) {
		m.CopyState, m.Status = CopyFailed, StatusFailed
		m.Volumes = []VolumeCopy{{SourceVolumeID: "vol-src1", TargetVolumeID: "vol-t1", ExportNode: "node-a", ExportOpen: true}}
	})
	h.migration(otherAccount, "mig-other", nil)
	require.NoError(t, h.seal("op-1", 3))

	r := h.drain()
	assert.False(t, r.Done)
	assert.Equal(t, 3, r.Marked)
	assert.Equal(t, map[string]string{
		migrationKey(testAccount, "mig-live"): BlockCopyRunning,
		migrationKey(testAccount, "mig-open"): BlockExportUnclosed,
	}, reasons(r))
	assert.False(t, h.marked(otherAccount, "mig-other"), "another account is not marked")

	ex := h.executor("node-b")
	ex.Scan(t.Context())
	req, err := h.store.GetMigration(t.Context(), testAccount, "mig-req")
	require.NoError(t, err)
	assert.Equal(t, CopyRequested, req.CopyState, "a marked request is never claimed")
	assert.Equal(t, 0, h.vols.createdCount())
	r = h.drain()
	assert.Equal(t, map[string]string{migrationKey(testAccount, "mig-live"): BlockCopyRunning}, reasons(r),
		"the terminal copy's export closed on confirmation")

	h.expire()
	ex.Scan(t.Context())
	r = h.drain()
	assert.True(t, r.Done, "blocked: %v", r.Blocked)
	assert.Zero(t, r.Marked)
	live, err := h.store.GetMigration(t.Context(), testAccount, "mig-live")
	require.NoError(t, err)
	assert.Equal(t, CopyFailed, live.CopyState)
}

// The drain tells live work, a failed release and a same-node restart apart
// by the process records, and keeps what it cannot prove.
func TestADrainClassifiesAdmissionsByTheirProcess(t *testing.T) {
	h := newHarness(t)
	old := h.process("node-a", "inst-old", migrationv1.RoleDaemon)
	old.KV = stuckKV{h.kv}
	_, err := old.Admit(t.Context(), testAccount, "copy")
	require.NoError(t, err)
	require.NoError(t, old.Beat(t.Context(), false))
	h.clock.Advance(time.Minute)

	live := h.process("gw-1", "inst-gw-1", migrationv1.RoleGateway)
	live.Sessions = func() []string { return []string{testAccount} }
	releaseLive, err := live.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	require.NoError(t, live.Beat(t.Context(), false))

	released := h.process("gw-2", "inst-gw-2", migrationv1.RoleGateway)
	released.KV = stuckKV{h.kv}
	release, err := released.Admit(t.Context(), testAccount, "write-results")
	require.NoError(t, err)
	release()
	require.NoError(t, released.Beat(t.Context(), false))

	lost := h.process("gw-3", "inst-gw-3", migrationv1.RoleGateway)
	lost.KV = stuckKV{h.kv}
	_, err = lost.Admit(t.Context(), testAccount, "start-migration")
	require.NoError(t, err)

	require.NoError(t, h.process("node-a", "inst-new", migrationv1.RoleDaemon).Beat(t.Context(), false))
	require.NoError(t, h.seal("op-1", 3))

	r := h.drain()
	assert.False(t, r.Done)
	assert.Equal(t, 2, r.Cleared, "the released and the replaced admission")
	got := reasons(r)
	assert.Len(t, got, 3)
	assert.Contains(t, got, accounttermination.PresenceKey("gw-1", "inst-gw-1"))
	assert.Equal(t, BlockSessionHeld, got[accounttermination.PresenceKey("gw-1", "inst-gw-1")])
	var draining, unknown int
	for k, why := range got {
		switch why {
		case BlockDraining:
			assert.Contains(t, k, ".gw-1.inst-gw-1.apply-")
			draining++
		case BlockOwnerUnknown:
			assert.Contains(t, k, ".gw-3.inst-gw-3.start-migration-")
			unknown++
		}
	}
	assert.Equal(t, 1, draining)
	assert.Equal(t, 1, unknown)
	assert.Len(t, h.keys(accounttermination.AdmissionFilter(testAccount)), 2)

	releaseLive()
	live.Sessions = func() []string { return nil }
	require.NoError(t, live.Beat(t.Context(), false))
	r = h.drain()
	assert.Len(t, r.Blocked, 1)
	assert.Equal(t, BlockOwnerUnknown, r.Blocked[0].Reason, "an owner that may still write is kept")

	require.NoError(t, h.process("gw-3", "inst-gw-3b", migrationv1.RoleGateway).Beat(t.Context(), false))
	r = h.drain()
	assert.True(t, r.Done, "blocked: %v", r.Blocked)
	assert.Equal(t, 1, r.Cleared)
	assert.Empty(t, h.keys(accounttermination.AdmissionFilter(testAccount)))
}

// A copy that stalled across the seal holds the drain until it sees the
// delete request, stops and releases its admission.
func TestADrainWaitsForAStalledCopy(t *testing.T) {
	h := newHarness(t)
	h.request()
	ex := h.executor("node-a")
	stall := &stallVolumes{fakeVolumes: h.vols, entered: make(chan struct{}), release: make(chan struct{})}
	ex.Volumes = stall
	gate := ex.Admissions.(*accounttermination.Gate)
	done := make(chan struct{})
	go func() { defer close(done); ex.Scan(t.Context()) }()
	<-stall.entered
	require.NoError(t, gate.Beat(t.Context(), false))
	require.NoError(t, h.seal("op-1", 3))

	r := h.drain()
	assert.False(t, r.Done)
	assert.Equal(t, 1, r.Marked)
	got := reasons(r)
	assert.Equal(t, BlockCopyRunning, got[migrationKey(testAccount, testMigID)])
	assert.Len(t, got, 2, "the copy's record and its admission")

	close(stall.release)
	<-done
	m := h.record()
	assert.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, msgDeleteStopped, m.StatusMessage)
	require.NoError(t, gate.Beat(t.Context(), false))
	r = h.drain()
	assert.True(t, r.Done, "blocked: %v", r.Blocked)
}

// An apply that runs across the seal holds the drain until the gateway stops
// it for the account.
func TestADrainWaitsForAStoppedApply(t *testing.T) {
	applying := make(chan struct{})
	tf := &fnTofu{fn: func(ctx context.Context, _ string, handle func(string), args []string) error {
		switch args[0] {
		case "plan":
			handle(cleanPlan)
		case "apply":
			close(applying)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}}
	h, svc, _ := partialApplyFixture(t, nil, false, tf)
	gate := svc.Admissions.(*accounttermination.Gate)
	require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID))
	<-applying
	require.NoError(t, gate.Beat(t.Context(), false))
	require.NoError(t, h.seal("op-1", 3))

	r := h.drain()
	require.Len(t, r.Blocked, 1)
	assert.Equal(t, BlockDraining, r.Blocked[0].Reason)

	svc.StopAccount(testAccount)
	m := waitFor(t, h, "the apply ends", func(m *Migration) bool { return m.Status != StatusRunning })
	assert.Equal(t, msgAccountClosed, m.StatusMessage)
	assert.True(t, m.DeleteRequested, "the apply's end keeps the delete request")
	require.Eventually(t, func() bool { return len(h.keys(accounttermination.AdmissionFilter(testAccount))) == 0 },
		10*time.Second, 10*time.Millisecond)
	require.NoError(t, gate.Beat(t.Context(), false))
	r = h.drain()
	assert.True(t, r.Done, "blocked: %v", r.Blocked)
}

// A record that cannot be read holds the drain.
func TestAnUnreadableRecordHoldsTheDrain(t *testing.T) {
	h := newHarness(t)
	_, err := h.kv.Put(t.Context(), migrationKey(testAccount, "mig-bad"), []byte("not json"))
	require.NoError(t, err)
	require.NoError(t, h.seal("op-1", 3))
	r := h.drain()
	assert.Equal(t, map[string]string{migrationKey(testAccount, "mig-bad"): BlockUnreadable}, reasons(r))
}
