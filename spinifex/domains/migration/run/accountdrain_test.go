package run

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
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
		Sealer: &accounttermination.Sealer{KV: h.kv, JS: h.js, Bucket: connect.Bucket,
			Accounts: iamAccounts{Reader: iamdomain.NewAccountStatusReader(h.js)}},
		Census: &accounttermination.Census{JS: h.js, KV: h.kv, Bucket: connect.Bucket, Window: 30 * time.Second, Now: h.clock.Now}}
}

// evicted records that each process dropped the account's sessions at the
// current seal.
func (h *harness) evicted(gates ...*accounttermination.Gate) {
	h.t.Helper()
	e, err := h.kv.Get(h.t.Context(), accounttermination.SealKey(testAccount))
	require.NoError(h.t, err)
	for _, g := range gates {
		require.NoError(h.t, g.Evicted(h.t.Context(), testAccount, e.Revision()))
	}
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
	t.Parallel()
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

// The drain marks every record of the account and reports the copies that
// may still write. A stop close ends a copy whose holder is gone; an open
// export stays open, as no close of it can be proven.
func TestADrainMarksEveryRecordAndWaitsForTheCopies(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.migration(testAccount, "mig-req", nil)
	h.migration(testAccount, "mig-live", func(m *Migration) {
		m.CopyState, m.ClaimNode, m.ClaimEpoch, m.PlanStored = CopyCopying, "node-a", 1, true
		m.LeaseExpiresAt = h.clock.Now().Add(leaseDuration).UnixMilli()
	})
	h.migration(testAccount, "mig-open", func(m *Migration) {
		m.CopyState, m.Status = CopyFailed, StatusFailed
		m.Volumes = []VolumeCopy{{SourceVolumeID: "vol-src1", TargetVolumeID: "vol-t1", ExportNode: "node-a", ExportOpen: true, PublishDone: true}}
	})
	h.migration(otherAccount, "mig-other", nil)
	require.NoError(t, h.seal("op-1", 3))
	statusRev := func() uint64 {
		e, err := h.kv.Get(t.Context(), migrationStatusKey(testAccount, "mig-req"))
		require.NoError(t, err)
		return e.Revision()
	}
	before := statusRev()

	r := h.drain()
	assert.False(t, r.Done)
	assert.Equal(t, 3, r.Marked)
	assert.Equal(t, before, statusRev(), "the mark writes no status")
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

	h.expire()
	r = h.drain()
	assert.Equal(t, BlockStopPending, reasons(r)[migrationKey(testAccount, "mig-live")], "a stale copy is not done until a stop close ends it")
	ex.Scan(t.Context())
	r = h.drain()
	assert.False(t, r.Done)
	assert.Zero(t, r.Marked)
	assert.Equal(t, map[string]string{migrationKey(testAccount, "mig-open"): BlockExportUnclosed}, reasons(r))
	assert.Empty(t, h.unpublished(), "no close is sent for an export that the record cannot prove closed")
	live, err := h.store.GetMigration(t.Context(), testAccount, "mig-live")
	require.NoError(t, err)
	assert.Equal(t, CopyFailed, live.CopyState)
	assert.Empty(t, live.ClaimNode)
}

// The drain tells live work, a failed release and a lost process apart by
// each process's own records, and keeps what it cannot prove. A later run
// on the same node proves nothing about an earlier one.
func TestADrainClassifiesAdmissionsByTheirProcess(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	old := h.process("node-a", "inst-old", migrationv1.RoleDaemon)
	old.KV = stuckKV{h.kv}
	releaseOld, err := old.Admit(t.Context(), testAccount, "copy")
	require.NoError(t, err)
	lost := h.process("gw-3", "inst-gw-3", migrationv1.RoleGateway)
	lost.KV = stuckKV{h.kv}
	releaseLost, err := lost.Admit(t.Context(), testAccount, "start-migration")
	require.NoError(t, err)
	live := h.process("gw-1", "inst-gw-1", migrationv1.RoleGateway)
	releaseLive, err := live.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	released := h.process("gw-2", "inst-gw-2", migrationv1.RoleGateway)
	released.KV = stuckKV{h.kv}
	release, err := released.Admit(t.Context(), testAccount, "write-results")
	require.NoError(t, err)
	release()
	require.NoError(t, h.seal("op-1", 3))
	h.evicted(old, lost)
	h.clock.Advance(time.Minute)

	require.NoError(t, live.Beat(t.Context()))
	h.evicted(released)
	next := h.process("node-a", "inst-new", migrationv1.RoleDaemon)
	require.NoError(t, next.Beat(t.Context()))
	h.evicted(next)

	r := h.drain()
	assert.False(t, r.Done)
	assert.Equal(t, 1, r.Cleared, "only the released admission")
	got := reasons(r)
	assert.Len(t, got, 4)
	assert.Equal(t, BlockSessionHeld, got[accounttermination.PresenceKey("gw-1", "inst-gw-1")], "no eviction shown yet")
	var draining, unknown int
	for k, why := range got {
		switch why {
		case BlockDraining:
			assert.Contains(t, k, ".gw-1.inst-gw-1.apply-")
			draining++
		case BlockOwnerUnknown:
			assert.Regexp(t, `\.(node-a\.inst-old\.copy|gw-3\.inst-gw-3\.start-migration)-`, k)
			unknown++
		}
	}
	assert.Equal(t, 1, draining)
	assert.Equal(t, 2, unknown, "a later run on node-a does not retire the old run")
	assert.Len(t, h.keys(accounttermination.AdmissionFilter(testAccount)), 3)

	releaseLive()
	h.evicted(live)
	r = h.drain()
	assert.Len(t, r.Blocked, 2)
	for _, b := range r.Blocked {
		assert.Equal(t, BlockOwnerUnknown, b.Reason, "an owner that may still write is kept")
	}

	releaseOld()
	releaseLost()
	require.NoError(t, old.Beat(t.Context()))
	require.NoError(t, lost.Beat(t.Context()))
	r = h.drain()
	assert.True(t, r.Done, "blocked: %v", r.Blocked)
	assert.Equal(t, 2, r.Cleared)
	assert.Empty(t, h.keys(accounttermination.AdmissionFilter(testAccount)))
}

// A record whose payload names another account or migration, or that has no
// copy obligation, is reported and never written.
func TestADrainWritesNoRecordOfAnotherShape(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.migration(testAccount, "mig-legacy", func(m *Migration) { m.CopyState = "" })
	raw, err := json.Marshal(Migration{MigrationID: "mig-wrong", AccountID: otherAccount, CopyState: CopyRequested, Status: StatusRunning})
	require.NoError(t, err)
	_, err = h.kv.Put(t.Context(), migrationKey(testAccount, "mig-wrong"), raw)
	require.NoError(t, err)
	revs := map[string]uint64{}
	for _, id := range []string{"mig-legacy", "mig-wrong"} {
		e, err := h.kv.Get(t.Context(), migrationKey(testAccount, id))
		require.NoError(t, err)
		revs[id] = e.Revision()
	}
	require.NoError(t, h.seal("op-1", 3))

	r := h.drain()
	assert.Equal(t, map[string]string{
		migrationKey(testAccount, "mig-legacy"): BlockRecordShape,
		migrationKey(testAccount, "mig-wrong"):  BlockRecordShape,
	}, reasons(r))
	for id, rev := range revs {
		e, err := h.kv.Get(t.Context(), migrationKey(testAccount, id))
		require.NoError(t, err)
		assert.Equal(t, rev, e.Revision(), "%s is not written", id)
	}
	_, err = h.store.GetMigrationStatus(t.Context(), otherAccount, "mig-wrong")
	require.ErrorIs(t, err, ErrNotFound, "no status is written for the payload's account")
}

// fenceMove reports the owner at fence 3 for its first calls, then at 4,
// like a takeover by a later fence of the same operation during a pass.
type fenceMove struct {
	calls atomic.Int32
	after int32
}

func (f *fenceMove) AccountTermination(context.Context, string) (string, string, uint64, error) {
	if f.calls.Add(1) > f.after {
		return "TERMINATING", "op-1", 4, nil
	}
	return "TERMINATING", "op-1", 3, nil
}

// A fence that moves during a pass stops it before its next write, and the
// pass is never Done.
func TestADrainStopsWhenTheFenceMovesDuringAPass(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.migration(testAccount, "mig-a", nil)
	h.migration(testAccount, "mig-b", nil)
	g := h.gate("gw-1")
	g.KV = stuckKV{h.kv}
	release, err := g.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	release()
	require.NoError(t, h.seal("op-1", 3))
	h.evicted(g)

	d := h.drainer()
	d.Sealer.Accounts = &fenceMove{after: 2}
	_, err = d.Drain(t.Context(), testAccount, "op-1", 3)
	require.ErrorIs(t, err, accounttermination.ErrOperationMismatch)
	assert.True(t, h.marked(testAccount, "mig-a"))
	assert.False(t, h.marked(testAccount, "mig-b"), "no write after the fence moved")
	assert.Len(t, h.keys(accounttermination.AdmissionFilter(testAccount)), 1, "nothing is cleared")

	d.Sealer.Accounts = &fenceMove{after: 4}
	_, err = d.Drain(t.Context(), testAccount, "op-1", 3)
	require.ErrorIs(t, err, accounttermination.ErrOperationMismatch, "a move before the result is not Done")
	assert.Empty(t, h.keys(accounttermination.AdmissionFilter(testAccount)), "the clear came before the move")
}

// An open export whose publish has no answer, a legacy one included, holds
// the drain, and no stop-close takes the record.
func TestAnUnansweredPublishHoldsTheDrain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.migration(testAccount, testMigID, func(m *Migration) {
		m.CopyState, m.ClaimNode, m.ClaimEpoch, m.PlanStored = CopyCopying, "node-old", 4, true
		m.LeaseExpiresAt = h.clock.Now().Add(-time.Hour).UnixMilli()
		m.Volumes = []VolumeCopy{{SourceVolumeID: "vol-src1", TargetVolumeID: "vol-t1", ExportNode: "node-old", ExportOpen: true}}
	})
	require.NoError(t, h.seal("op-1", 3))
	r := h.drain()
	assert.Equal(t, map[string]string{migrationKey(testAccount, testMigID): BlockPublishUnknown}, reasons(r))

	h.expire()
	h.executor("node-b").Scan(t.Context())
	m := h.record()
	assert.Empty(t, h.unpublished())
	assert.Equal(t, int64(4), m.ClaimEpoch, "the record is not claimed")
	assert.True(t, m.Volumes[0].ExportOpen)
	assert.Equal(t, CopyCopying, m.CopyState)
	assert.False(t, h.drain().Done)
}

// A copy that stalled across the seal holds the drain until it sees the
// delete request, stops and releases its admission.
func TestADrainWaitsForAStalledCopy(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	ex := h.executor("node-a")
	stall := &stallVolumes{fakeVolumes: h.vols, entered: make(chan struct{}), release: make(chan struct{})}
	ex.Volumes = stall
	gate := ex.Admissions.(*accounttermination.Gate)
	done := make(chan struct{})
	go func() { defer close(done); ex.Scan(t.Context()) }()
	<-stall.entered
	require.NoError(t, h.seal("op-1", 3))
	h.evicted(gate)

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
	require.NoError(t, gate.Beat(t.Context()))
	r = h.drain()
	assert.True(t, r.Done, "blocked: %v", r.Blocked)
}

// An apply that runs across the seal holds the drain until the gateway stops
// it for the account.
func TestADrainWaitsForAStoppedApply(t *testing.T) {
	t.Parallel()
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
	require.NoError(t, h.seal("op-1", 3))
	h.evicted(gate)

	r := h.drain()
	require.Len(t, r.Blocked, 1)
	assert.Equal(t, BlockDraining, r.Blocked[0].Reason)

	svc.StopAccount(testAccount)
	m := waitFor(t, h, "the apply ends", func(m *Migration) bool { return m.Status != StatusRunning })
	assert.Equal(t, msgAccountClosed, m.StatusMessage)
	assert.True(t, m.DeleteRequested, "the apply's end keeps the delete request")
	require.Eventually(t, func() bool { return len(h.keys(accounttermination.AdmissionFilter(testAccount))) == 0 },
		10*time.Second, 10*time.Millisecond)
	require.NoError(t, gate.Beat(t.Context()))
	r = h.drain()
	assert.True(t, r.Done, "blocked: %v", r.Blocked)
}

// A record that cannot be read holds the drain.
func TestAnUnreadableRecordHoldsTheDrain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, err := h.kv.Put(t.Context(), migrationKey(testAccount, "mig-bad"), []byte("not json"))
	require.NoError(t, err)
	require.NoError(t, h.seal("op-1", 3))
	r := h.drain()
	assert.Equal(t, map[string]string{migrationKey(testAccount, "mig-bad"): BlockUnreadable}, reasons(r))
}

// A node that answers the copy's close with no export torn down does not
// close it: the record keeps the export open and the drain stays blocked,
// also after the claim expires and another executor scans.
func TestACloseWithNoExportTornDownKeepsTheDrainBlocked(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	h.exp.failNode["node-a"] = errors.New("node node-a reported no export of volume vol-1 to close")
	h.executor("node-a").Scan(t.Context())

	m := h.record()
	require.True(t, m.exportOpen(), m.StatusMessage)
	assert.Contains(t, m.StatusMessage, "no export")

	require.NoError(t, h.seal("op-1", 3))
	r := h.drain()
	assert.False(t, r.Done)
	assert.Equal(t, BlockExportUnclosed, reasons(r)[migrationKey(testAccount, testMigID)])

	h.expire()
	h.executor("node-b").Scan(t.Context())
	r = h.drain()
	assert.False(t, r.Done)
	assert.Equal(t, BlockExportUnclosed, reasons(r)[migrationKey(testAccount, testMigID)])
	assert.True(t, h.record().exportOpen())
}

// A record that the base release wrote has an open export and no publish
// answer field. The upgraded executors do not close or claim it: the volume
// stays retained with its export open, and the account deletion stays blocked.
func TestABaseFormatOpenExportStaysRetainedAfterTheUpgrade(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, err := h.kv.Put(t.Context(), migrationKey(testAccount, testMigID), []byte(`{"migrationId":"`+testMigID+`","accountId":"`+testAccount+
		`","assessmentId":"asmt-1","connectionId":"conn-1","status":"running","phase":"copy","copyState":"copying","claimNode":"node-old",`+
		`"claimEpoch":4,"planStored":true,"leaseExpiresAt":1,"applied":[],`+
		`"volumes":[{"sourceVolumeId":"vol-src1","targetVolumeId":"vol-t1","exportNode":"node-old","exportOpen":true,"step":"copying"}]}`))
	require.NoError(t, err)
	m := h.record()
	require.True(t, m.Volumes[0].ExportOpen, "the base record decodes with its export open")
	require.False(t, m.Volumes[0].PublishDone)
	require.Equal(t, CopyCopying, m.CopyState)
	require.Equal(t, "node-old", m.ClaimNode)
	require.Equal(t, "vol-t1", m.Volumes[0].TargetVolumeID)

	require.NoError(t, h.seal("op-1", 3))
	assert.Equal(t, map[string]string{migrationKey(testAccount, testMigID): BlockPublishUnknown}, reasons(h.drain()))
	h.expire()
	h.executor("node-old").Scan(t.Context())
	cleanup := h.executor("node-b")
	cleanup.CleanupOnly = true
	cleanup.Scan(t.Context())

	m = h.record()
	assert.True(t, m.DeleteRequested)
	assert.True(t, m.Volumes[0].ExportOpen, "the export stays open on the record")
	assert.Equal(t, int64(4), m.ClaimEpoch, "no executor claims or closes the record")
	assert.Empty(t, h.unpublished(), "no executor unpublishes an export it cannot prove")
	assert.False(t, h.drain().Done)
	drain := h.drainer()
	gw := &Service{Store: h.store, NodeID: "gw-a", Seals: drain.Sealer, Config: Config{WorkDir: t.TempDir()}}
	rep, err := (&AccountRetire{Drain: drain, WorkDirs: owners{gw}}).Retire(t.Context(), testAccount, "op-1", 3)
	require.NoError(t, err)
	assert.False(t, rep.Clean, "the account deletion stays blocked")
	_, err = h.store.GetMigration(t.Context(), testAccount, testMigID)
	assert.NoError(t, err, "the record stays")
}
