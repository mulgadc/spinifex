package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

// deadClaim records that node-a claimed the next generation and then
// stopped: its lease runs from now and nothing renews it.
func deadClaim(h *harness, mutate ...func(*Migration)) {
	h.update(func(m *Migration) {
		m.ApplyState, m.Status, m.Phase = ApplyClaimed, StatusRunning, PhasePlan
		m.ApplyGen, m.ClaimEpoch, m.ClaimNode = m.ApplyGen+1, m.ClaimEpoch+1, "node-a"
		m.ApplyStarted, m.ApplyNode = true, ApplyNodeDaemon
		m.LeaseExpiresAt = ms(h.clock.Now().Add(leaseDuration))
		m.StatusMessage, m.FinishedAt = "Planning the generated project", 0
		for _, fn := range mutate {
			fn(m)
		}
	})
}

// nodeProject is the real project generation of a daemon with cfg. The
// padding lets the plan change as many resources as the tests want.
func nodeProject(cfg Config) func(*Assessment, string, string) (*generate.Project, error) {
	return func(a *Assessment, acct, id string) (*generate.Project, error) {
		p, err := GenerateProject(cfg, a, acct, id)
		if err != nil {
			return nil, err
		}
		p.Resources = append(p.Resources, make([]generate.Planned, 3)...)
		return p, nil
	}
}

// Node A commits a checkpoint and stops in its next generation. Node B, at
// another address and bind, takes the apply over only after the lease and
// the grace, revokes A's epoch first, restores the state and plans no change.
func TestAnotherDaemonCompletesFromTheQuiescentCheckpointWithTheFirstNodeDown(t *testing.T) {
	h := newHarness(t)
	dest := newFakeDest()
	eA, wA := applyExecutor(t, h, "node-a")
	eA.Generate = nodeProject(nodeConfig("0.0.0.0", "10.0.0.5"))
	cp := firstGen(t, h, eA, wA, dest, resVPC, resWeb)
	deadClaim(h)

	eB, wB := applyExecutor(t, h, "node-b")
	eB.Generate = nodeProject(nodeConfig("127.0.0.1", "10.0.0.6"))
	model := newTofuModel(dest, wB, resVPC, resWeb)
	var atRevoke *Migration
	h.roles.set(func(f *fakeRoles) {
		f.onRevoke = func(epoch int64) {
			if epoch == 2 && atRevoke == nil {
				atRevoke = h.record()
			}
		}
	})

	h.clock.Advance(leaseDuration + takeoverGrace)
	rec, st := h.revisions()
	scanAndJoin(t.Context(), eB)
	gotRec, gotSt := h.revisions()
	assert.Equal(t, []uint64{rec, st}, []uint64{gotRec, gotSt}, "no takeover at the end of the grace")
	assert.Zero(t, wB.opened())
	assert.Empty(t, h.roles.revokes())

	h.clock.Advance(time.Millisecond)
	scanAndJoin(t.Context(), eB)

	m := h.record()
	require.Equal(t, ApplyDone, m.ApplyState, m.StatusMessage)
	assert.Equal(t, int64(3), m.ClaimEpoch)
	assert.Equal(t, int64(2), m.ApplyGen, "a takeover keeps the generation")
	assert.Equal(t, "node-b", m.ClaimNode)
	require.NotNil(t, atRevoke, "the epoch of node A is revoked")
	assert.Equal(t, int64(2), atRevoke.ClaimEpoch, "the revoke comes before the claim")
	assert.Equal(t, ApplyClaimed, atRevoke.ApplyState)
	assert.Equal(t, []string{"init", "plan", "apply"}, wB.commands())
	require.Len(t, model.states(), 1)
	assert.Equal(t, cp.Digest, digestOf(model.states()[0]), "the worker gets the checkpoint state")
	assert.Empty(t, model.plans(), "the plan has no create")
	assert.Equal(t, 1, dest.createCount(resVPC.addr()))
	assert.Equal(t, 1, dest.createCount(resWeb.addr()))
	require.NotNil(t, m.Checkpoint)
	assert.Equal(t, cp.Lineage, m.Checkpoint.Lineage)
	assert.GreaterOrEqual(t, m.Checkpoint.Serial, cp.Serial)
	assert.Equal(t, cp.ProjectDigest, m.Checkpoint.ProjectDigest, "both nodes make the same project")
	assert.Equal(t, int64(3), m.Checkpoint.Epoch)
	for _, files := range model.projects() {
		assert.Contains(t, string(files[generate.EndpointsFile]), "https://10.0.0.6:9999")
		assert.NotContains(t, string(files["main.tf"]), "10.0.0.")
	}

	late := &applyTask{e: eA, base: t.Context(), accountID: testAccount, id: testMigID, node: "node-a", epoch: 2, gen: 2, m: h.record()}
	late.ctx, late.cancel = context.WithCancelCause(t.Context())
	before, _ := h.revisions()
	_, err := late.write(t.Context(), false, func(cur *Migration) error {
		cur.Intent = &IntentPointer{Key: intentKey(testAccount, testMigID, 2, 2, hexOf('b')), Digest: hexOf('b'), Gen: 2, Epoch: 2,
			RunID: testRunID, State: IntentOpen}
		return nil
	})
	require.ErrorIs(t, err, errLostClaim, "the intent write of node A is refused")
	after, _ := h.revisions()
	assert.Equal(t, before, after)
}

// A dead holder with no effect is taken over from an empty state, in the
// first generation and in a later one after failed plans.
func TestTakeoverFromNoEffectStartsFromAnEmptyState(t *testing.T) {
	cases := map[string]struct {
		before   func(*Migration)
		gen, was int64
	}{
		"generation 1": {before: func(*Migration) {}, gen: 1, was: 1},
		"generation 3": {before: func(m *Migration) {
			m.ApplyGen, m.ClaimEpoch, m.ApplyStarted, m.ApplyNode, m.Phase = 2, 2, true, ApplyNodeDaemon, PhasePlan
		}, gen: 3, was: 3},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			dest := newFakeDest()
			copiedRoleJob(h, c.before)
			deadClaim(h)
			eB, wB := applyExecutor(t, h, "node-b")
			model := newTofuModel(dest, wB, resVPC)
			h.expire()

			scanAndJoin(t.Context(), eB)

			m := h.record()
			require.Equal(t, ApplyDone, m.ApplyState, m.StatusMessage)
			assert.Equal(t, c.gen, m.ApplyGen)
			assert.Equal(t, c.was+1, m.ClaimEpoch)
			assert.Equal(t, [][]byte{nil}, model.states(), "the run starts with no state")
			assert.Equal(t, 1, dest.createCount(resVPC.addr()))
			assert.Contains(t, h.roles.revokes(), fmt.Sprintf("%s/%s/%d", testAccount, testMigID, c.was))
		})
	}
}

// A ledger entry that came after the checkpoint fences the dead holder's
// apply to held, with no command.
func TestTakeoverRefusesALedgerThatMovedAfterTheCheckpoint(t *testing.T) {
	h := newHarness(t)
	dest := newFakeDest()
	eA, wA := applyExecutor(t, h, "node-a")
	firstGen(t, h, eA, wA, dest, resVPC)
	deadClaim(h, func(m *Migration) {
		m.Applied = append(m.Applied, AppliedResource{Address: "aws_subnet.b", Kind: "aws_subnet", Name: "b", Action: "create", ID: "subnet-1"})
	})
	eB, wB := applyExecutor(t, h, "node-b")
	h.expire()

	scanAndJoin(t.Context(), eB)

	m := h.record()
	assert.Equal(t, ApplyHeld, m.ApplyState)
	assert.Equal(t, StatusRunning, m.Status)
	assert.Equal(t, int64(2), m.ClaimEpoch, "the fence keeps the epoch")
	assert.Contains(t, m.StatusMessage, "node-a")
	assert.Contains(t, m.StatusMessage, "changed after the checkpoint")
	assert.Zero(t, wB.opened(), "no command")
	assert.Contains(t, h.roles.revokes(), testAccount+"/"+testMigID+"/2")
}

// A failed revoke of the dead epoch stops the takeover and releases the
// admission; the next scan takes the apply over.
func TestAFailedEpochRevokeBlocksTheTakeover(t *testing.T) {
	h := newHarness(t)
	dest := newFakeDest()
	copiedRoleJob(h)
	deadClaim(h)
	eB, wB := applyExecutor(t, h, "node-b")
	adm := &countingAdmitter{Gate: h.daemonGate("node-b")}
	eB.Admissions = adm
	newTofuModel(dest, wB, resVPC)
	h.roles.set(func(f *fakeRoles) { f.revokeErr = errors.New("a session record cannot be read") })
	h.expire()
	rec, st := h.revisions()

	scanAndJoin(t.Context(), eB)

	gotRec, gotSt := h.revisions()
	assert.Equal(t, []uint64{rec, st}, []uint64{gotRec, gotSt}, "no claim")
	assert.Zero(t, wB.opened())
	assert.Equal(t, int64(1), adm.admitted.Load())
	assert.Equal(t, int64(1), adm.released.Load())

	h.roles.set(func(f *fakeRoles) { f.revokeErr = nil })
	scanAndJoin(t.Context(), eB)
	m := h.record()
	assert.Equal(t, ApplyDone, m.ApplyState)
	assert.Equal(t, int64(2), m.ClaimEpoch)
}

// A create whose reply was lost on a dead node leaves an open intent. The
// successor fences it to held: no command, no session, no permit, no retry.
func TestADR0003S7_ALostReplyCreateOnADeadNodeIsHeldWithZeroRepeatedCreates(t *testing.T) {
	h := newHarness(t)
	dest := newFakeDest()
	dest.create(resVPC)
	copiedRoleJob(h, func(m *Migration) {
		in, _ := testPointers(testAccount, testMigID)
		m.Intent = in
		m.ApplyState, m.ApplyGen, m.ClaimEpoch, m.ClaimNode = ApplyClaimed, 1, 1, "node-a"
		m.ApplyStarted, m.ApplyNode, m.Phase = true, ApplyNodeDaemon, PhaseApply
		m.Started = []string{resVPC.addr()}
		m.LeaseExpiresAt = ms(h.clock.Now().Add(leaseDuration))
	})
	h.putPermit(RetryPermit{Gen: 1, State: PermitIdle})
	eB, wB := applyExecutor(t, h, "node-b")
	model := newTofuModel(dest, wB, resVPC)
	h.expire()

	scanAndJoin(t.Context(), eB)

	m := h.record()
	assert.Equal(t, ApplyHeld, m.ApplyState)
	assert.Equal(t, StatusRunning, m.Status)
	assert.Equal(t, int64(1), m.ClaimEpoch)
	assert.Contains(t, m.StatusMessage, "the apply on node node-a stopped")
	assert.Contains(t, m.StatusMessage, "an apply intent is open")
	require.NotNil(t, m.Intent)
	assert.Equal(t, IntentOpen, m.Intent.State)
	assert.Zero(t, wB.opened(), "no command")
	assert.Zero(t, h.roles.givenOut(), "no session")
	assert.Empty(t, model.projects(), "no worker got a project")
	assert.Equal(t, PermitIdle, h.permit().State, "no permit")
	svc := newService(t, h, "gw-1")
	require.ErrorIs(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole), ErrRefused)

	rec, st := h.revisions()
	scanAndJoin(t.Context(), eB)
	gotRec, gotSt := h.revisions()
	assert.Equal(t, []uint64{rec, st}, []uint64{gotRec, gotSt}, "the hold stays")
	assert.Equal(t, 1, dest.createCount(resVPC.addr()), "zero repeated creates")
}

// A holder that renews its lease while the takeover revokes its epoch
// keeps the claim: the takeover compare-and-swap checks the lease again.
func TestATakeoverRefusesAHolderThatRenewedDuringTheRevoke(t *testing.T) {
	h := newHarness(t)
	copiedRoleJob(h)
	deadClaim(h)
	eB, wB := applyExecutor(t, h, "node-b")
	newTofuModel(newFakeDest(), wB, resVPC)
	h.roles.set(func(f *fakeRoles) {
		f.onRevoke = func(int64) {
			h.update(func(m *Migration) { m.LeaseExpiresAt = ms(h.clock.Now().Add(leaseDuration)) })
		}
	})
	h.expire()

	scanAndJoin(t.Context(), eB)

	m := h.record()
	assert.Equal(t, ApplyClaimed, m.ApplyState)
	assert.Equal(t, "node-a", m.ClaimNode)
	assert.Equal(t, int64(1), m.ClaimEpoch)
	assert.Zero(t, wB.opened())
}

// A recovery long after every lease and session keeps the instance, its
// volumes and their data: the restored plan changes nothing.
func TestS7_RecoveryKeepsTheInstanceVolumeAndData(t *testing.T) {
	h := newHarness(t)
	dest := newFakeDest()
	eA, wA := applyExecutor(t, h, "node-a")
	firstGen(t, h, eA, wA, dest, resWeb, resData)
	before := dest.snapshot()
	require.True(t, strings.HasPrefix(before[resWeb.addr()]["id"].(string), "i-"))
	require.True(t, strings.HasPrefix(before[resData.addr()]["id"].(string), "vol-"))
	deadClaim(h)
	eB, wB := applyExecutor(t, h, "node-b")
	model := newTofuModel(dest, wB, resWeb, resData)
	h.clock.Advance(leaseDuration + takeoverGrace + 16*time.Minute)

	scanAndJoin(t.Context(), eB)

	m := h.record()
	require.Equal(t, ApplyDone, m.ApplyState, m.StatusMessage)
	assert.Empty(t, model.plans(), "the recovered plan creates nothing")
	assert.Equal(t, before, dest.snapshot(), "the IDs and the data are unchanged")
	assert.Zero(t, dest.deleteCount(), "the recovery deletes nothing")
	state, err := h.store.getPrivate(t.Context(), eB.Seal, m.Checkpoint.Key, m.Checkpoint.Digest, MaxStateBytes)
	require.NoError(t, err)
	insts, err := stateInstances(state)
	require.NoError(t, err)
	for _, in := range insts {
		assert.Equal(t, before[in.addr]["id"], in.attrs["id"])
	}
}

// A recovered plan that replaces, deletes, has an unknown action or creates
// a restored address is refused before the intent.
func TestADR0003S7_RecoveryRefusesAProposedReplacement(t *testing.T) {
	cases := map[string]struct {
		line  string
		setup func(h *harness)
		want  string
	}{
		"replace": {line: planLine(resWeb, "replace"), want: "delete or replace"},
		"delete":  {line: planLine(resData, "delete"), want: "delete or replace"},
		"unknown": {line: planLine(resWeb, "frobnicate"), want: "delete or replace"},
		"create of a restored address": {line: planLine(resWeb, "create"), setup: func(h *harness) {
			h.update(func(m *Migration) {
				m.Applied = slices.DeleteFunc(m.Applied, func(a AppliedResource) bool { return a.Address == resWeb.addr() })
				ledger, err := ledgerDigest(m)
				require.NoError(h.t, err)
				m.Checkpoint.LedgerDigest = ledger
			})
		}, want: "the restored state holds them"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			dest := newFakeDest()
			eA, wA := applyExecutor(t, h, "node-a")
			firstGen(t, h, eA, wA, dest, resWeb, resData)
			before := dest.snapshot()
			if c.setup != nil {
				c.setup(h)
			}
			deadClaim(h)
			eB, wB := applyExecutor(t, h, "node-b")
			model := newTofuModel(dest, wB, resWeb, resData)
			model.planLines = []string{c.line}
			h.expire()

			scanAndJoin(t.Context(), eB)

			m := h.record()
			assert.Equal(t, ApplyFailed, m.ApplyState)
			assert.Contains(t, m.StatusMessage, c.want)
			assert.Equal(t, []string{"init", "plan"}, wB.commands())
			assert.Equal(t, int64(1), m.Intent.Gen, "no intent opens")
			assert.Equal(t, before, dest.snapshot())
		})
	}
}

// The successor writes no exit for the dead daemon and clears none of its
// admissions, so an account drain still sees them as unknown.
func TestTheSuccessorNeverClearsTheDeadAdmission(t *testing.T) {
	h := newHarness(t)
	dest := newFakeDest()
	copiedRoleJob(h)
	deadClaim(h)
	gateA := h.daemonGate("node-a")
	_, err := gateA.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	presence := accounttermination.PresenceKey("node-a", "inst-node-a")
	presenceRev := func() uint64 {
		e, err := h.kv.Get(t.Context(), presence)
		if err != nil {
			return 0
		}
		return e.Revision()
	}
	before := presenceRev()
	eB, wB := applyExecutor(t, h, "node-b")
	// A short interval lets the throttle timer of the results writer end soon.
	eB.resultsEvery = 20 * time.Millisecond
	newTofuModel(dest, wB, resVPC)
	h.expire()

	scanAndJoin(t.Context(), eB)

	require.Equal(t, ApplyDone, h.record().ApplyState)
	assert.Equal(t, before, presenceRev(), "no presence write for node A")
	// Node B writes its results snapshots after the apply; let them settle.
	require.Eventually(t, func() bool { return resultsSettled(eB) }, 10*time.Second, 10*time.Millisecond,
		"node B's results writes end")
	_, err = h.kv.Put(t.Context(), accounttermination.SealKey(testAccount), []byte("{}"))
	require.NoError(t, err)
	census := &accounttermination.Census{JS: h.js, KV: h.kv, Bucket: connect.Bucket, Window: 30 * time.Second, Now: h.clock.Now}
	snap, err := census.Take(t.Context(), testAccount)
	require.NoError(t, err)
	var states []string
	for _, a := range snap.Admissions {
		require.Contains(t, a.Key, "inst-node-a", "node B released its admission")
		states = append(states, a.State)
	}
	assert.Equal(t, []string{accounttermination.AdmissionUnknown}, states)
}

// resultsSettled reports that e wrote the final results snapshot of every
// migration it noted and has no write running or waiting.
func resultsSettled(e *Executor) bool {
	if e.results == nil {
		return true
	}
	e.results.mu.Lock()
	defer e.results.mu.Unlock()
	return len(e.results.jobs) == 0
}
