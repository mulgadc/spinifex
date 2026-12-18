package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

const planSummary = `{"type":"change_summary","changes":{"add":1,"remove":0,"operation":"plan"}}`

// fakeWorkers opens fake workers and records each run.
type fakeWorkers struct {
	mu    sync.Mutex
	runs  []string
	args  []string
	lives int
	// step replaces the standard command when it is set.
	step func(ctx context.Context, w *fakeWorker, job WorkerJob) error
	// result changes the result of a command when it is set.
	result func(job WorkerJob, res *WorkerResult)
	// cleaned are the runs whose worker state was cleaned; cleanErr fails each clean.
	cleaned  []string
	cleanErr error
	onClean  func(runID string)
}

func (f *fakeWorkers) clean(_ context.Context, runID string) error {
	f.mu.Lock()
	on, err := f.onClean, f.cleanErr
	f.mu.Unlock()
	if on != nil {
		on(runID)
	}
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleaned = append(f.cleaned, runID)
	return nil
}

func (f *fakeWorkers) cleanedRuns() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cleaned)
}

const testLock = `provider "registry.opentofu.org/hashicorp/aws" {
  version = "5.0.0"
}
`

// testPlanDigest is the digest of the plan file that the fake worker reports.
var testPlanDigest = digestOf([]byte("tfplan"))

// resultOf is what the launcher returns: the exit, the state, the lock file,
// the plan digest after a plan and a receipt after a proven stop.
func (f *fakeWorkers) resultOf(runID string, job WorkerJob, err error) WorkerResult {
	code := 0
	if err != nil {
		code = 1
	}
	res := WorkerResult{Exit: &code, State: testState(1), Lock: []byte(testLock)}
	if job.Args[0] == "plan" && err == nil {
		res.PlanDigest = testPlanDigest
	}
	if !errors.Is(err, ErrWorkersRemain) && !errors.Is(err, ErrRevokeFailed) {
		res.Stop = &QuiescentReceipt{RunID: runID, ConnsJoined: true, UnitStopped: true, CgroupEmpty: true,
			Revoked: 1, KeysDigest: digestOf(nil), StoppedAt: 1}
	}
	f.mu.Lock()
	mut := f.result
	f.mu.Unlock()
	if mut != nil {
		mut(job, &res)
	}
	return res
}

var _ ApplyWorkers = (*fakeWorkers)(nil)

func (f *fakeWorkers) Open(runID string, h WorkerHooks) Worker {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, runID)
	return &fakeWorker{f: f, h: h, runID: runID}
}

func (f *fakeWorkers) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.args)
}

func (f *fakeWorkers) opened() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runs)
}

type fakeWorker struct {
	f     *fakeWorkers
	h     WorkerHooks
	runID string
}

func (w *fakeWorker) RunWorker(ctx context.Context, job WorkerJob) (WorkerResult, error) {
	w.f.mu.Lock()
	w.f.args = append(w.f.args, job.Args[0])
	step := w.f.step
	w.f.mu.Unlock()
	var err error
	if step != nil {
		err = step(ctx, w, job)
	} else {
		err = w.standard(ctx, job)
	}
	return w.f.resultOf(w.runID, job, err), err
}

// standard is the launcher's order: a claim check, a session, the command,
// and the revoke of every key that the command got.
func (w *fakeWorker) standard(ctx context.Context, job WorkerJob) error {
	if err := w.live(ctx); err != nil {
		return err
	}
	c, err := w.h.Issue(ctx)
	if err != nil {
		return err
	}
	if job.Args[0] == "plan" {
		job.Line(planSummary)
	}
	return w.h.Revoke(ctx, []string{c.AccessKeyID})
}

func (w *fakeWorker) live(ctx context.Context) error {
	w.f.mu.Lock()
	w.f.lives++
	w.f.mu.Unlock()
	return w.h.Live(ctx)
}

// keyRoles is the issuer that revokes by key.
type keyRoles struct {
	*fakeRoles

	mu      sync.Mutex
	byKey   [][]string
	blockOn chan struct{}
	entered chan struct{}
}

var _ RoleSessionKeys = (*keyRoles)(nil)

func (k *keyRoles) RevokeRoleSessionKeys(_ context.Context, keys []string) error {
	if k.entered != nil {
		close(k.entered)
		<-k.blockOn
	}
	k.mu.Lock()
	k.byKey = append(k.byKey, slices.Clone(keys))
	k.mu.Unlock()
	k.fakeRoles.mu.Lock()
	defer k.fakeRoles.mu.Unlock()
	for _, key := range keys {
		if s := k.sessions[key]; s != nil {
			s.live = false
		}
	}
	return nil
}

// countingAdmitter counts the apply admissions it gives and their releases.
// The results writes take their own admissions, which it does not count.
type countingAdmitter struct {
	*accounttermination.Gate

	admitted atomic.Int64
	released atomic.Int64
}

func (c *countingAdmitter) Admit(ctx context.Context, accountID, action string) (accounttermination.Release, error) {
	r, err := c.Gate.Admit(ctx, accountID, action)
	if err != nil || action != "apply" {
		return r, err
	}
	c.admitted.Add(1)
	return func() { c.released.Add(1); r() }, nil
}

var applyRole = RoleBinding{RoleARN: testRole.RoleARN, RoleID: testRoleID, SessionName: roleSessionName(testMigID)}

// copiedRoleJob records a job with a role whose copy is done, as the
// materialised start and the copy leave it.
func copiedRoleJob(h *harness, mutate ...func(*Migration)) {
	h.request(append([]func(*Migration){func(m *Migration) {
		role := applyRole
		m.Role, m.Principal, m.ApplyNode = &role, nil, ""
		m.CopyState, m.PlanStored, m.Progress = CopyCopied, true, 60
		m.CopyResults = &generate.CopyResults{RootAMI: map[string]string{}, Volumes: map[string]string{}}
	}}, mutate...)...)
}

// applyExecutor is the executor of node with fake workers and a work directory.
func applyExecutor(t *testing.T, h *harness, node string) (*Executor, *fakeWorkers) {
	t.Helper()
	if h.roles == nil {
		h.roles = newFakeRoles(h.clock)
	}
	e := h.executor(node)
	w := &fakeWorkers{}
	e.Workers, e.Seal = w, testAEAD(t)
	e.WorkDirs = &DaemonWorkDirs{Root: t.TempDir(), Clean: w.clean}
	return e, w
}

// scanAndJoin runs one scan and waits for every apply that it started.
func scanAndJoin(ctx context.Context, e *Executor) {
	e.Scan(ctx)
	e.applies.Wait()
}

// revisions returns the revision of the record and of its status.
func (h *harness) revisions() (uint64, uint64) {
	h.t.Helper()
	rec, err := h.kv.Get(h.t.Context(), migrationKey(testAccount, testMigID))
	require.NoError(h.t, err)
	st, err := h.kv.Get(h.t.Context(), migrationStatusKey(testAccount, testMigID))
	require.NoError(h.t, err)
	return rec.Revision(), st.Revision()
}

// A copied job with a role is claimed by the daemon, and the apply runs in
// a worker with a claim check before each command and credential.
func TestTheDaemonClaimsAndAppliesACopiedRoleJob(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	copiedRoleJob(h)

	scanAndJoin(t.Context(), e)

	m := h.record()
	assert.Equal(t, StatusSucceeded, m.Status)
	assert.Equal(t, ApplyDone, m.ApplyState)
	assert.Equal(t, PhaseComplete, m.Phase)
	assert.Equal(t, int64(1), m.ApplyGen)
	assert.Equal(t, int64(1), m.ClaimEpoch)
	assert.Equal(t, "node-a", m.ClaimNode)
	assert.Equal(t, ApplyNodeDaemon, m.ApplyNode)
	assert.True(t, m.ApplyStarted)
	assert.Equal(t, []string{"init", "plan", "apply"}, w.commands())
	assert.Equal(t, 1, w.opened(), "one worker serves every command of the run")
	assert.Equal(t, 3, h.roles.givenOut(), "each command got its own session")
	files, err := h.store.ReadProjectFile(t.Context(), testAccount, testMigID, "copy-results.auto.tfvars.json", "")
	require.NoError(t, err)
	assert.NotEmpty(t, files)
	left, err := os.ReadDir(e.WorkDirs.Root)
	require.NoError(t, err)
	assert.Empty(t, left, "the run removes its project directory and its cleaned marker")
	assert.Equal(t, w.runs, w.cleanedRuns(), "the worker state of the run is cleaned")
	require.NotNil(t, m.Checkpoint)
	require.NotNil(t, m.Intent)
	assert.Equal(t, IntentSettled, m.Intent.State)
}

// A job without a role, a job whose copy is not done, and a deleted job are
// not claimed for apply, and an executor without workers claims nothing.
func TestOnlyACopiedRoleJobIsClaimedForApply(t *testing.T) {
	cases := map[string]func(*harness){
		"no role": func(h *harness) { copiedRecord(h) },
		"copy not done": func(h *harness) {
			copiedRoleJob(h, func(m *Migration) {
				m.CopyState, m.ClaimNode, m.ClaimEpoch = CopyCopying, "node-b", 1
				m.LeaseExpiresAt = ms(h.clock.Now().Add(leaseDuration))
			})
		},
		"delete requested": func(h *harness) { copiedRoleJob(h, func(m *Migration) { m.DeleteRequested = true }) },
		"already applying": func(h *harness) { copiedRoleJob(h, func(m *Migration) { m.Phase = PhasePlan }) },
		"failed":           func(h *harness) { copiedRoleJob(h, func(m *Migration) { m.Status = StatusFailed }) },
	}
	for name, add := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			e, w := applyExecutor(t, h, "node-a")
			add(h)
			before, _ := h.revisions()
			scanAndJoin(t.Context(), e)
			after, _ := h.revisions()
			assert.Equal(t, before, after)
			assert.Zero(t, w.opened())
		})
	}
	t.Run("no workers", func(t *testing.T) {
		h := newHarness(t)
		e, _ := applyExecutor(t, h, "node-a")
		e.Workers = nil
		copiedRoleJob(h)
		scanAndJoin(t.Context(), e)
		assert.Empty(t, h.record().ApplyState)
	})
}

// After the claim moves, the old epoch starts no command, gets no session
// and writes no record or status revision.
func TestAnOldApplyEpochStartsNoCommandIssuesNoSessionAndWritesNothing(t *testing.T) {
	h := newHarness(t)
	e, w := applyExecutor(t, h, "node-a")
	copiedRoleJob(h)
	atInit, moved := make(chan struct{}), make(chan struct{})
	var liveErr, issueErr error
	w.step = func(ctx context.Context, fw *fakeWorker, job WorkerJob) error {
		if job.Args[0] != "init" {
			return fw.standard(ctx, job)
		}
		close(atInit)
		<-moved
		liveErr = fw.live(ctx)
		_, issueErr = fw.h.Issue(ctx)
		return nil
	}

	e.Scan(t.Context())
	<-atInit
	_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(m *Migration) error {
		m.ClaimNode, m.ClaimEpoch = "node-b", m.ClaimEpoch+1
		return nil
	})
	require.NoError(t, err)
	rec, st := h.revisions()
	close(moved)
	e.applies.Wait()

	require.ErrorIs(t, liveErr, errLostClaim)
	require.ErrorIs(t, issueErr, errLostClaim)
	assert.Equal(t, []string{"init"}, w.commands(), "no command starts after the claim moved")
	assert.Zero(t, h.roles.givenOut(), "no session is released to the old epoch")
	gotRec, gotSt := h.revisions()
	assert.Equal(t, rec, gotRec, "the old epoch writes no record revision")
	assert.Equal(t, st, gotSt, "the old epoch writes no status revision")
	assert.Equal(t, ApplyClaimed, h.record().ApplyState)
}

// A seal or a claim loss during a renewal releases no new session, and the
// end of the run waits for the revoke of the key that the run got.
func TestACancelDuringRenewalReleasesNoCredentialAndRevokesTheKey(t *testing.T) {
	cases := map[string]func(h *harness){
		"seal": func(h *harness) {
			_, err := h.kv.Put(h.t.Context(), accounttermination.SealKey(testAccount), []byte("{}"))
			require.NoError(h.t, err)
		},
		"claim loss": func(h *harness) {
			_, err := h.store.UpdateMigration(h.t.Context(), testAccount, testMigID, func(m *Migration) error {
				m.ClaimNode, m.ClaimEpoch = "node-b", m.ClaimEpoch+1
				return nil
			})
			require.NoError(h.t, err)
		},
	}
	for name, cancelBy := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.roles = newFakeRoles(h.clock)
			roles := &keyRoles{fakeRoles: h.roles, blockOn: make(chan struct{}), entered: make(chan struct{})}
			e, w := applyExecutor(t, h, "node-a")
			e.Roles = roles
			copiedRoleJob(h)
			inCheck, cancelled := make(chan struct{}), make(chan struct{})
			var first, renewal error
			var key string
			w.step = func(ctx context.Context, fw *fakeWorker, _ WorkerJob) error {
				c, err := fw.h.Issue(ctx)
				first, key = err, c.AccessKeyID
				h.roles.set(func(f *fakeRoles) {
					f.beforeCheck = func() {
						close(inCheck)
						<-cancelled
					}
				})
				_, renewal = fw.h.Issue(ctx)
				return fw.h.Revoke(ctx, []string{key})
			}

			e.Scan(t.Context())
			<-inCheck
			cancelBy(h)
			close(cancelled)
			<-roles.entered
			assert.Equal(t, ApplyClaimed, h.record().ApplyState, "the end waits for the revoke")
			close(roles.blockOn)
			e.applies.Wait()

			require.NoError(t, first)
			require.Error(t, renewal)
			assert.Equal(t, 1, h.roles.givenOut(), "the renewal released no session")
			assert.Equal(t, [][]string{{key}}, roles.byKey)
			require.Error(t, h.roles.authorize("ASIAROLE2", "ec2:RunInstances"), "the refused renewal is removed")
			require.Error(t, h.roles.authorize(key, "ec2:RunInstances"), "the run's key is revoked")
			assert.Equal(t, []string{"init"}, w.commands())
			if name == "seal" {
				m := h.record()
				assert.Equal(t, ApplyFailed, m.ApplyState)
				assert.Equal(t, msgAccountClosed, m.StatusMessage)
			}
		})
	}
}

// A run that cannot prove its worker stopped keeps the admission and holds
// the job, so the drain and the process exit cannot pass it.
func TestALostExitProofHoldsTheAdmissionAndTheJob(t *testing.T) {
	for _, stopErr := range []error{ErrWorkersRemain, ErrRevokeFailed} {
		t.Run(stopErr.Error(), func(t *testing.T) {
			h := newHarness(t)
			e, w := applyExecutor(t, h, "node-a")
			gate := h.daemonGate("node-a")
			adm := &countingAdmitter{Gate: gate}
			e.Admissions = adm
			copiedRoleJob(h)
			w.step = func(ctx context.Context, fw *fakeWorker, job WorkerJob) error {
				if job.Args[0] == "apply" {
					return stopErr
				}
				return fw.standard(ctx, job)
			}

			scanAndJoin(t.Context(), e)

			m := h.record()
			assert.Equal(t, ApplyHeld, m.ApplyState)
			assert.Equal(t, StatusRunning, m.Status, "no failed job invites a retry")
			assert.Contains(t, m.StatusMessage, msgApplyHeld)
			require.NotNil(t, m.Intent)
			assert.Equal(t, IntentOpen, m.Intent.State, "the intent stays open")
			assert.Nil(t, m.Checkpoint)
			assert.Empty(t, w.cleanedRuns(), "a held run keeps its worker state")
			assert.FileExists(t, filepath.Join(e.WorkDirs.jobDir(testAccount, testMigID), daemonRunsDir, w.runs[0]))
			assert.Equal(t, int64(1), adm.admitted.Load())
			assert.Zero(t, adm.released.Load(), "the admission stays held")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorContains(t, gate.Exit(ctx, nil), "admissions are still held")

			before, _ := h.revisions()
			scanAndJoin(t.Context(), e)
			after, _ := h.revisions()
			assert.Equal(t, before, after, "a held job is not claimed again")
		})
	}
}

// A later generation after a run that began to apply is held and runs no
// command. A generation that failed in plan runs again.
func TestALaterGenerationAfterAnApplyEffectIsHeld(t *testing.T) {
	queued := func(m *Migration) {
		m.ApplyState, m.ApplyGen, m.ClaimEpoch, m.ApplyStarted, m.ApplyNode = ApplyQueued, 2, 1, true, ApplyNodeDaemon
		m.Phase = PhasePlan
	}
	held := map[string]func(*Migration){
		"apply phase":      func(m *Migration) { m.Phase = PhaseApply },
		"started resource": func(m *Migration) { m.Started = []string{"aws_vpc.a"} },
		"applied resource": func(m *Migration) { m.Applied = []AppliedResource{{Address: "aws_vpc.a", Action: "create"}} },
	}
	for name, effect := range held {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			e, w := applyExecutor(t, h, "node-a")
			adm := &countingAdmitter{Gate: h.daemonGate("node-a")}
			e.Admissions = adm
			copiedRoleJob(h, queued, effect)
			phase := h.record().Phase

			scanAndJoin(t.Context(), e)

			m := h.record()
			assert.Equal(t, ApplyHeld, m.ApplyState)
			assert.Equal(t, StatusRunning, m.Status)
			assert.Equal(t, phase, m.Phase, "the hold keeps the phase of the earlier run")
			assert.Equal(t, int64(2), m.ClaimEpoch)
			assert.Zero(t, w.opened(), "no worker and no command")
			assert.Equal(t, adm.admitted.Load(), adm.released.Load(), "the hold ran nothing, so it releases its admission")
		})
	}
	t.Run("failed in plan", func(t *testing.T) {
		h := newHarness(t)
		e, w := applyExecutor(t, h, "node-a")
		copiedRoleJob(h, queued)
		scanAndJoin(t.Context(), e)
		m := h.record()
		assert.Equal(t, ApplyDone, m.ApplyState)
		assert.Equal(t, int64(2), m.ApplyGen)
		assert.Equal(t, []string{"init", "plan", "apply"}, w.commands())
	})
}

// No reader of this build takes the daemon sentinel as its own node, even
// on a gateway whose node ID is the sentinel.
func TestNoGatewayTakesTheDaemonSentinelAsItsNode(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, tofu := newService(t, h, ApplyNodeDaemon)
	copiedRoleJob(h, func(m *Migration) {
		m.ApplyNode, m.ApplyStarted, m.ApplyState, m.ApplyGen = ApplyNodeDaemon, true, ApplyFailed, 1
		m.Status, m.Phase = StatusFailed, PhasePlan
	})
	m := h.record()
	require.ErrorIs(t, svc.applyHere(m), ErrRefused)

	for _, rec := range []func(*Migration){
		func(m *Migration) { m.Status, m.Phase = StatusRunning, PhasePlan },
		func(m *Migration) { m.Status, m.Phase = StatusRunning, PhaseCopy },
	} {
		_, err := h.store.UpdateMigration(t.Context(), testAccount, testMigID, func(cur *Migration) error { rec(cur); return nil })
		require.NoError(t, err)
		cur := h.record()
		before, _ := h.revisions()
		svc.dispatchApply(t.Context(), *cur, true)
		svc.dispatchApply(t.Context(), *cur, false)
		svc.startApply(t.Context(), *cur)
		after, _ := h.revisions()
		assert.Equal(t, before, after, "phase %s: the gateway writes nothing", cur.Phase)
	}
	assert.Zero(t, tofu.count())
	svc.results = &resultsWriter{jobs: map[string]*resultsJob{}}
	rev, _ := h.revisions()
	svc.followRecord(t.Context(), h.record(), rev)
	assert.Empty(t, svc.results.jobs, "no results snapshot for a daemon apply")
}

// An older gateway refuses the retry of a job that the daemon claimed: its
// check sees an apply that started on another node, for any real node ID.
func TestAnOlderGatewayRefusesTheRetryOfADaemonApply(t *testing.T) {
	h := newHarness(t)
	e, _ := applyExecutor(t, h, "node-a")
	copiedRoleJob(h)
	scanAndJoin(t.Context(), e)
	m := h.record()
	olderApplyHere := func(m *Migration, node string) bool { return m.ApplyStarted && m.ApplyNode != node }
	for _, node := range []string{"node-a", "gw-1", "", "node-b"} {
		assert.True(t, olderApplyHere(m, node), "node %q refuses", node)
		svc, _ := newService(t, h, node)
		require.ErrorIs(t, svc.applyHere(m), ErrRefused, "node %q refuses", node)
	}
}

// Every record write of an apply proves the claim in its compare-and-swap,
// also the end write and a write that no watch has stopped yet.
func TestAnApplyWriteRefusesAClaimThatMoved(t *testing.T) {
	h := newHarness(t)
	e, _ := applyExecutor(t, h, "node-a")
	copiedRoleJob(h, func(m *Migration) {
		m.ApplyState, m.ApplyGen, m.ClaimNode, m.ClaimEpoch = ApplyClaimed, 1, "node-b", 2
		m.ApplyNode, m.ApplyStarted, m.Phase = ApplyNodeDaemon, true, PhasePlan
	})
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	task := &applyTask{e: e, base: t.Context(), ctx: ctx, cancel: cancel, accountID: testAccount, id: testMigID,
		node: "node-a", epoch: 1, gen: 1, role: applyRole, m: h.record()}
	task.update(func(m *Migration) { m.Phase, m.Progress = PhaseApply, 99 })
	rec, st := h.revisions()

	require.ErrorIs(t, task.flushNow(t.Context()), errLostClaim)
	_, err := task.write(t.Context(), true, func(cur *Migration) error {
		cur.ApplyState, cur.Status = ApplyFailed, StatusFailed
		return nil
	})
	require.ErrorIs(t, err, errLostClaim)

	gotRec, gotSt := h.revisions()
	assert.Equal(t, []uint64{rec, st}, []uint64{gotRec, gotSt}, "the old epoch writes no record and no status")
	require.ErrorIs(t, context.Cause(ctx), errLostClaim, "the refused write stops the run")
}
