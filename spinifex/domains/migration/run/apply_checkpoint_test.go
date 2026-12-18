package run

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
)

const (
	planVPC     = `{"type":"planned_change","change":{"resource":{"addr":"aws_vpc.a","resource_type":"aws_vpc","resource_name":"a"},"action":"create"}}`
	startVPC    = `{"type":"apply_start","hook":{"resource":{"addr":"aws_vpc.a","resource_type":"aws_vpc","resource_name":"a"},"action":"create"}}`
	erroredVPC  = `{"type":"apply_errored","hook":{"resource":{"addr":"aws_vpc.a","resource_type":"aws_vpc","resource_name":"a"},"action":"create"}}`
	completeVPC = `{"type":"apply_complete","hook":{"resource":{"addr":"aws_vpc.a","resource_type":"aws_vpc","resource_name":"a"},"action":"create","id_value":"vpc-1"}}`
	noIDVPC     = `{"type":"apply_complete","hook":{"resource":{"addr":"aws_vpc.a","resource_type":"aws_vpc","resource_name":"a"},"action":"create"}}`
)

// vpcSteps plans one VPC create and gives the apply the lines of apply.
func vpcSteps(apply ...string) func(ctx context.Context, fw *fakeWorker, job WorkerJob) error {
	return func(ctx context.Context, fw *fakeWorker, job WorkerJob) error {
		if err := fw.live(ctx); err != nil {
			return err
		}
		switch job.Args[0] {
		case "plan":
			job.Line(planVPC)
			job.Line(planSummary)
		case "apply":
			for _, l := range apply {
				job.Line(l)
			}
		}
		return nil
	}
}

func markerOf(e *Executor, runID string) string {
	return filepath.Join(e.WorkDirs.jobDir(testAccount, testMigID), daemonRunsDir, runID)
}

// The record holds the open intent, and its sealed object opens with its
// digest, before the apply command starts.
func TestAnIntentIsOpenAndDurableBeforeTheApplyCommandStarts(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	copiedRoleJob(h)
	var at *Migration
	plain := vpcSteps(startVPC, completeVPC)
	w.step = func(ctx context.Context, fw *fakeWorker, job WorkerJob) error {
		if job.Args[0] == "apply" {
			at = h.record()
			assert.Equal(t, testPlanDigest, job.PlanDigest, "the apply runs the plan the intent names")
		}
		return plain(ctx, fw, job)
	}

	scanAndJoin(t.Context(), e)

	require.NotNil(t, at)
	require.NotNil(t, at.Intent)
	assert.Equal(t, IntentOpen, at.Intent.State)
	assert.Equal(t, w.runs[0], at.Intent.RunID)
	raw, err := h.store.getPrivate(t.Context(), e.Seal, at.Intent.Key, at.Intent.Digest, maxIntentBytes)
	require.NoError(t, err)
	in, err := decodeIntent(raw)
	require.NoError(t, err)
	assert.Equal(t, ApplyIntent{AccountID: testAccount, MigrationID: testMigID, Gen: 1, Epoch: 1, RunID: w.runs[0],
		PlanDigest: testPlanDigest, Creates: []string{"aws_vpc.a"}}, *in)
}

// A plan with no digest opens no intent and starts no apply.
func TestAPlanWithNoDigestStartsNoApply(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	copiedRoleJob(h)
	w.result = func(job WorkerJob, res *WorkerResult) { res.PlanDigest = "" }

	scanAndJoin(t.Context(), e)

	m := h.record()
	assert.Equal(t, []string{"init", "plan"}, w.commands())
	assert.Equal(t, ApplyFailed, m.ApplyState)
	assert.Nil(t, m.Intent)
	assert.Equal(t, w.runs, w.cleanedRuns(), "a run with no effect is cleaned")
}

// A quiescent apply commits one checkpoint with its receipt and the ledger of
// the same write, settles the intent, and then cleans the run.
func TestAQuiescentApplyCommitsOneCheckpointAndCleansTheRun(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	copiedRoleJob(h)
	w.step = vpcSteps(startVPC, completeVPC)
	var atClean *Migration
	w.onClean = func(string) { atClean = h.record() }

	scanAndJoin(t.Context(), e)

	m := h.record()
	require.NotNil(t, m.Checkpoint)
	cp := m.Checkpoint
	state := testState(1)
	assert.Equal(t, ApplyDone, m.ApplyState)
	assert.Equal(t, IntentSettled, m.Intent.State)
	assert.Equal(t, digestOf(state), cp.Digest)
	assert.Equal(t, checkpointKey(testAccount, testMigID, 1, 1, cp.Digest), cp.Key)
	assert.Equal(t, int64(len(state)), cp.Size)
	assert.Equal(t, "3f1c2a4e-0000-4000-8000-000000000001", cp.Lineage)
	assert.Equal(t, int64(1), cp.Serial)
	assert.Equal(t, "1.9.0", cp.TofuVersion)
	assert.Equal(t, "5.0.0", cp.ProviderVersion)
	assert.Equal(t, digestOf([]byte(testLock)), cp.LockDigest)
	ledger, err := ledgerDigest(m)
	require.NoError(t, err)
	assert.Equal(t, ledger, cp.LedgerDigest, "the ledger digest is of the record that holds the pointer")
	assert.Equal(t, QuiescentReceipt{RunID: w.runs[0], Node: "node-a", Epoch: 1, Gen: 1, ConnsJoined: true,
		UnitStopped: true, CgroupEmpty: true, Revoked: 1, KeysDigest: digestOf(nil), StoppedAt: 1}, cp.Receipt)
	got, err := h.store.getPrivate(t.Context(), e.Seal, cp.Key, cp.Digest, MaxStateBytes)
	require.NoError(t, err)
	assert.Equal(t, state, got)

	require.NotNil(t, atClean)
	assert.NotNil(t, atClean.Checkpoint, "the clean comes after the checkpoint commit")
	assert.Equal(t, w.runs, w.cleanedRuns())
	assert.NoFileExists(t, markerOf(e, w.runs[0]))
}

// A create that was committed but whose reply was lost leaves no ID. The
// job is held with its intent open, and the run keeps its worker state and
// its marker, so the account's work directory is still present.
func TestACommittedCreateWithALostReplyHoldsTheJob(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	adm := &countingAdmitter{Gate: h.daemonGate("node-a")}
	e.Admissions = adm
	copiedRoleJob(h)
	w.step = func(ctx context.Context, fw *fakeWorker, job WorkerJob) error {
		if err := vpcSteps(startVPC, erroredVPC)(ctx, fw, job); err != nil {
			return err
		}
		if job.Args[0] == "apply" {
			return errors.New("tofu apply: exit status 1: connection reset")
		}
		return nil
	}

	scanAndJoin(t.Context(), e)

	m := h.record()
	assert.Empty(t, m.Started, "apply_errored ended the start")
	assert.Equal(t, ApplyHeld, m.ApplyState)
	assert.Equal(t, StatusRunning, m.Status)
	assert.Contains(t, m.StatusMessage, "aws_vpc.a has no recorded ID")
	require.NotNil(t, m.Intent)
	assert.Equal(t, IntentOpen, m.Intent.State)
	assert.Nil(t, m.Checkpoint)
	assert.Empty(t, w.cleanedRuns())
	assert.FileExists(t, markerOf(e, w.runs[0]))
	assert.Equal(t, int64(1), adm.released.Load(), "a proven stop releases the admission")
	present, err := e.WorkDirs.WorkDirPresent(t.Context(), testAccount)
	require.NoError(t, err)
	assert.True(t, present, "the account's work directory check is not clean")
}

// An apply that is not quiescent holds the job and keeps the run's worker
// state. Only a proven stop releases the admission.
func TestAnApplyThatIsNotQuiescentHolds(t *testing.T) {
	for name, tc := range map[string]struct {
		apply   []string
		result  func(res *WorkerResult)
		reason  string
		release bool
	}{
		"an unknown exit":         {apply: []string{startVPC, completeVPC}, result: func(r *WorkerResult) { r.Exit = nil }, reason: "exit is not known", release: true},
		"a start that never ends": {apply: []string{startVPC}, reason: "started and did not end", release: true},
		"a create with no ID":     {apply: []string{startVPC, noIDVPC}, reason: "has no recorded ID", release: true},
		"no state":                {apply: []string{startVPC, completeVPC}, result: func(r *WorkerResult) { r.State = nil }, reason: "no valid state", release: true},
		"a bad state":             {apply: []string{startVPC, completeVPC}, result: func(r *WorkerResult) { r.State = []byte(`{"version":3}`) }, reason: "no valid state", release: true},
		"no lock file":            {apply: []string{startVPC, completeVPC}, result: func(r *WorkerResult) { r.Lock = nil }, reason: "no lock file", release: true},
		"a stop not proven":       {apply: []string{startVPC, completeVPC}, result: func(r *WorkerResult) { r.Stop = nil }, reason: "stop is not proven"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			e, w := applyExecutor(t, h, "node-a")
			adm := &countingAdmitter{Gate: h.daemonGate("node-a")}
			e.Admissions = adm
			copiedRoleJob(h)
			w.step = vpcSteps(tc.apply...)
			if tc.result != nil {
				w.result = func(job WorkerJob, res *WorkerResult) {
					if job.Args[0] == "apply" {
						tc.result(res)
					}
				}
			}

			scanAndJoin(t.Context(), e)

			m := h.record()
			assert.Equal(t, ApplyHeld, m.ApplyState)
			assert.Contains(t, m.StatusMessage, tc.reason)
			require.NotNil(t, m.Intent)
			assert.Equal(t, IntentOpen, m.Intent.State)
			assert.Nil(t, m.Checkpoint)
			assert.Empty(t, w.cleanedRuns())
			assert.FileExists(t, markerOf(e, w.runs[0]))
			if tc.release {
				assert.Equal(t, int64(1), adm.released.Load())
			} else {
				assert.Zero(t, adm.released.Load())
			}
		})
	}
}

// settledTask is an apply task of node-a, epoch 1, with an open intent and
// a quiescent result, as the end of a run leaves it.
func settledTask(t *testing.T, h *harness, e *Executor, mutate func(*Migration)) (*applyTask, *WorkerResult) {
	t.Helper()
	in, _ := testPointers(testAccount, testMigID)
	copiedRoleJob(h, func(m *Migration) {
		m.ApplyState, m.ApplyGen, m.ClaimNode, m.ClaimEpoch = ApplyClaimed, 1, "node-a", 1
		m.ApplyNode, m.ApplyStarted, m.Phase, m.Intent = ApplyNodeDaemon, true, PhaseApply, in
		m.LeaseExpiresAt = ms(h.clock.Now().Add(leaseDuration))
	}, mutate)
	ctx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(nil) })
	task := &applyTask{e: e, base: t.Context(), ctx: ctx, cancel: cancel, accountID: testAccount, id: testMigID,
		node: "node-a", epoch: 1, gen: 1, role: applyRole, m: h.record(), runID: testRunID,
		dir: e.WorkDirs.jobDir(testAccount, testMigID), intent: in}
	code := 0
	res := &WorkerResult{Exit: &code, State: testState(1), Lock: []byte(testLock),
		Stop: &QuiescentReceipt{RunID: testRunID, ConnsJoined: true, UnitStopped: true, CgroupEmpty: true, KeysDigest: digestOf(nil), StoppedAt: 1}}
	return task, res
}

// Only the epoch that holds the claim and the open intent moves the
// checkpoint pointer. Any other write leaves the record as it was.
func TestOnlyTheClaimHolderMovesTheCheckpointPointer(t *testing.T) {
	for name, mutate := range map[string]func(*Migration){
		"a newer epoch":        func(m *Migration) { m.ClaimEpoch = 2 },
		"another node":         func(m *Migration) { m.ClaimNode = "node-b" },
		"another open intent":  func(m *Migration) { m.Intent.RunID = "fedcba9876543210" },
		"a settled intent":     func(m *Migration) { m.Intent.State = IntentSettled },
		"a start in the store": func(m *Migration) { m.Started = []string{"aws_vpc.a"} },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			e, w := applyExecutor(t, h, "node-a")
			task, res := settledTask(t, h, e, func(*Migration) {})
			_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
				mutate(m)
				return nil
			})
			require.NoError(t, err)
			if name == "a start in the store" {
				task.update(func(m *Migration) { m.Started = []string{"aws_vpc.a"} })
			}
			before := h.record()

			task.settle(t.Context(), nil, nil, res, nil)

			m := h.record()
			assert.Nil(t, m.Checkpoint, "no pointer moves")
			assert.Equal(t, before.Intent, m.Intent)
			assert.Empty(t, w.cleanedRuns())
		})
	}
	t.Run("the holder", func(t *testing.T) {
		h := newHarness(t)
		e, w := applyExecutor(t, h, "node-a")
		task, res := settledTask(t, h, e, func(*Migration) {})
		require.True(t, task.settle(t.Context(), nil, nil, res, nil))
		m := h.record()
		require.NotNil(t, m.Checkpoint)
		assert.Equal(t, IntentSettled, m.Intent.State)
		assert.Equal(t, []string{testRunID}, w.cleanedRuns())
	})
}

// A record with an open intent refuses a second one, and nothing is applied.
func TestASecondIntentIsRefusedWhileOneIsOpen(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	task, _ := settledTask(t, h, e, func(*Migration) {})
	task.intent, task.resources = nil, 1
	task.runner = &WorkerRunner{Worker: &fakeWorker{f: w}}
	task.runner.plan = testPlanDigest
	before := h.record().Intent

	err := task.openIntent(t.Context(), map[string]string{"aws_vpc.a": "create"})

	require.ErrorIs(t, err, errIntentOpen)
	assert.Equal(t, before, h.record().Intent)
	assert.Nil(t, task.intent)

	_, err = h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.Intent.State = IntentSettled
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, task.openIntent(t.Context(), map[string]string{"aws_vpc.a": "create"}))
	assert.Equal(t, IntentOpen, h.record().Intent.State)
	assert.NotEqual(t, hexOf('a'), h.record().Intent.Digest, "a new intent replaces the settled one")
}

// After a crash between the checkpoint commit and the clean, the scan
// cleans the run that the checkpoint covers. It leaves other runs alone.
func TestTheScanCleansARunThatACheckpointCovers(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	in, cp := testPointers(testAccount, testMigID)
	in.State = IntentSettled
	cp.Receipt.Node = "node-a"
	copiedRoleJob(h, func(m *Migration) {
		m.ApplyState, m.ApplyGen, m.ClaimNode, m.ClaimEpoch, m.Status = ApplyDone, 1, "node-a", 1, StatusSucceeded
		m.ApplyNode, m.ApplyStarted, m.Phase, m.Intent, m.Checkpoint = ApplyNodeDaemon, true, PhaseComplete, in, cp
	})
	dir := e.WorkDirs.jobDir(testAccount, testMigID)
	other := "fedcba9876543210"
	require.NoError(t, writeMarker(dir, testRunID))
	require.NoError(t, writeMarker(dir, other))

	require.True(t, e.WorkDirs.enter(dir))
	scanAndJoin(t.Context(), e)
	assert.Empty(t, w.cleanedRuns(), "a directory in use is not cleaned")
	e.WorkDirs.leave(dir)

	scanAndJoin(t.Context(), e)

	assert.Equal(t, []string{testRunID}, w.cleanedRuns())
	assert.NoFileExists(t, filepath.Join(dir, daemonRunsDir, testRunID))
	assert.FileExists(t, filepath.Join(dir, daemonRunsDir, other), "a run that no checkpoint covers stays")

	h2 := newHarness(t)
	e2, w2 := applyExecutor(t, h2, "node-b")
	copiedRoleJob(h2, func(m *Migration) {
		m.ApplyState, m.ApplyGen, m.ClaimNode, m.ClaimEpoch, m.Status = ApplyDone, 1, "node-a", 1, StatusSucceeded
		m.ApplyNode, m.ApplyStarted, m.Phase, m.Intent, m.Checkpoint = ApplyNodeDaemon, true, PhaseComplete, in, cp
	})
	require.NoError(t, writeMarker(e2.WorkDirs.jobDir(testAccount, testMigID), testRunID))
	scanAndJoin(t.Context(), e2)
	assert.Empty(t, w2.cleanedRuns(), "a node cleans only its own runs")
}

// A clean that fails keeps the run marker, so the work directory check
// still sees the run.
func TestAFailedCleanKeepsTheRunMarker(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	copiedRoleJob(h)
	w.cleanErr = errors.New("the helper refused")

	scanAndJoin(t.Context(), e)

	assert.Equal(t, ApplyDone, h.record().ApplyState)
	assert.FileExists(t, markerOf(e, w.runs[0]))
	present, err := e.WorkDirs.WorkDirPresent(t.Context(), testAccount)
	require.NoError(t, err)
	assert.True(t, present)
}

// The daemon work directory check refuses an entry that is not a project
// or a run marker, and the retirement cleans each run before it removes the
// directory. A failed clean removes nothing more.
func TestADaemonRetireCleansEachRunBeforeItsDirectory(t *testing.T) {
	h := newHarness(t)
	drain := h.drainer()
	require.NoError(t, h.seal("op-1", 3))
	var cleaned []string
	var cleanErr error
	d := &DaemonWorkDirs{Root: t.TempDir(), Seals: drain.Sealer, Clean: func(_ context.Context, id string) error {
		if cleanErr != nil {
			return cleanErr
		}
		cleaned = append(cleaned, id)
		return nil
	}}
	dir := d.jobDir(testAccount, testMigID)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, daemonProjectDir), 0o700))
	require.NoError(t, writeMarker(dir, testRunID))
	otherDir := d.jobDir(otherAccount, testMigID)
	require.NoError(t, writeMarker(otherDir, "fedcba9876543210"))

	present, err := d.WorkDirPresent(t.Context(), testAccount)
	require.NoError(t, err)
	assert.True(t, present)

	for name, bad := range map[string]string{
		"an unknown entry":  filepath.Join(dir, "state"),
		"a bad marker name": filepath.Join(dir, daemonRunsDir, "XYZ"),
	} {
		require.NoError(t, os.WriteFile(bad, nil, 0o600))
		_, err := d.WorkDirPresent(t.Context(), testAccount)
		require.Error(t, err, name)
		require.Error(t, d.RetireWorkDir(t.Context(), testAccount, "op-1", 3), name)
		assert.Empty(t, cleaned, name)
		require.NoError(t, os.Remove(bad))
	}

	require.ErrorIs(t, d.RetireWorkDir(t.Context(), testAccount, "op-1", 2), accounttermination.ErrOperationMismatch)
	assert.Empty(t, cleaned, "nothing is cleaned without the operation and fence")

	cleanErr = errors.New("the helper refused")
	require.Error(t, d.RetireWorkDir(t.Context(), testAccount, "op-1", 3))
	assert.FileExists(t, filepath.Join(dir, daemonRunsDir, testRunID), "a failed clean keeps the marker and the directory")

	cleanErr = nil
	require.NoError(t, d.RetireWorkDir(t.Context(), testAccount, "op-1", 3))
	assert.Equal(t, []string{testRunID}, cleaned)
	assert.NoDirExists(t, filepath.Join(d.Root, testAccount))
	assert.FileExists(t, filepath.Join(otherDir, daemonRunsDir, "fedcba9876543210"), "another account is untouched")
	present, err = d.WorkDirPresent(t.Context(), testAccount)
	require.NoError(t, err)
	assert.False(t, present)
}

// A seal proof given later keeps the directory lock of the apply runs, so a
// retire refuses a directory that a run uses; a set Seals is kept.
func TestAProofGivenLaterKeepsTheRunLock(t *testing.T) {
	h := newHarness(t)
	drain := h.drainer()
	require.NoError(t, h.seal("op-1", 3))
	d := &DaemonWorkDirs{Root: t.TempDir(), Clean: func(context.Context, string) error { return nil }}
	dir := d.jobDir(testAccount, testMigID)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, daemonProjectDir), 0o700))
	require.True(t, d.enter(dir))
	d.ProveWith(drain.Sealer)

	require.ErrorContains(t, d.RetireWorkDir(t.Context(), testAccount, "op-1", 3), "a run of this process uses")
	assert.DirExists(t, dir)
	d.leave(dir)
	require.NoError(t, d.RetireWorkDir(t.Context(), testAccount, "op-1", 3))
	assert.NoDirExists(t, filepath.Join(d.Root, testAccount))

	set := &DaemonWorkDirs{Root: t.TempDir(), Seals: refuseSeals{}}
	require.NoError(t, os.MkdirAll(set.jobDir(testAccount, testMigID), 0o700))
	set.ProveWith(drain.Sealer)
	require.ErrorContains(t, set.RetireWorkDir(t.Context(), testAccount, "op-1", 3), "refused")
}

// refuseSeals proves no account deletion.
type refuseSeals struct{}

var _ SealProver = refuseSeals{}

func (refuseSeals) Proven(context.Context, string, string, uint64) error {
	return errors.New("refused")
}

// uncertainKV answers the first write that opens an intent with a timeout.
// When landed is set, a write first stores the record that landed changes,
// like a reply lost on the bus after the store took the write.
type uncertainKV struct {
	jetstream.KeyValue

	landed func(*Migration)
	fired  atomic.Bool
}

func (u *uncertainKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	var m Migration
	if json.Unmarshal(value, &m) != nil || m.Intent == nil || m.Intent.State != IntentOpen || !u.fired.CompareAndSwap(false, true) {
		return u.KeyValue.Update(ctx, key, value, last)
	}
	if u.landed != nil {
		u.landed(&m)
		raw, err := json.Marshal(&m)
		if err != nil {
			return 0, err
		}
		if _, err := u.KeyValue.Update(ctx, key, raw, last); err != nil {
			return 0, err
		}
	}
	return 0, nats.ErrTimeout
}

// A timeout on the intent write reads the record back: the apply starts only
// when the record holds this intent under this claim.
func TestAnUncertainIntentWriteIsReadBackBeforeApply(t *testing.T) {
	for name, tc := range map[string]struct {
		landed func(*Migration)
		apply  bool
	}{
		"the write landed":     {landed: func(*Migration) {}, apply: true},
		"the write was lost":   {},
		"another intent is in": {landed: func(m *Migration) { m.Intent.Digest = hexOf('b') }},
		"the claim moved":      {landed: func(m *Migration) { m.ClaimEpoch++ }},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			e, w := applyExecutor(t, h, "node-a")
			kv := &uncertainKV{KeyValue: h.kv, landed: tc.landed}
			s := *h.store
			s.KV = kv
			e.Store = &s
			copiedRoleJob(h)
			w.step = vpcSteps(startVPC, completeVPC)

			scanAndJoin(t.Context(), e)

			require.True(t, kv.fired.Load(), "the intent write timed out")
			m := h.record()
			if tc.apply {
				assert.Equal(t, []string{"init", "plan", "apply"}, w.commands())
				assert.Equal(t, ApplyDone, m.ApplyState)
				require.NotNil(t, m.Intent)
				assert.Equal(t, IntentSettled, m.Intent.State)
				return
			}
			assert.Equal(t, []string{"init", "plan"}, w.commands(), "no apply command starts")
			assert.Nil(t, m.Checkpoint)
			if tc.landed == nil {
				assert.Equal(t, ApplyFailed, m.ApplyState, "nothing was changed, so the job fails and is not held")
				assert.Nil(t, m.Intent)
				assert.Equal(t, w.runs, w.cleanedRuns(), "a run with no effect is cleaned")
			}
		})
	}
}
