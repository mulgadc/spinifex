package run

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A hold that recorded no effect is failed after its epoch's revoke, so the
// customer can retry it. A failed revoke or an open intent keeps it held.
func TestAHeldGenerationWithoutAnOpenIntentReleasesToFailed(t *testing.T) {
	holdAt := func(w *fakeWorkers, command string) {
		w.step = func(ctx context.Context, fw *fakeWorker, job WorkerJob) error {
			if job.Args[0] == command {
				return ErrWorkersRemain
			}
			return fw.standard(ctx, job)
		}
	}
	t.Run("released", func(t *testing.T) {
		h := newHarness(t)
		e, w := applyExecutor(t, h, "node-a")
		copiedRoleJob(h)
		h.putPermit(RetryPermit{Gen: 1, State: PermitIdle})
		holdAt(w, "plan")
		scanAndJoin(t.Context(), e)
		require.Equal(t, ApplyHeld, h.record().ApplyState)
		require.Nil(t, h.record().Intent)

		scanAndJoin(t.Context(), e)

		m := h.record()
		assert.Equal(t, ApplyFailed, m.ApplyState)
		assert.Equal(t, StatusFailed, m.Status)
		assert.Equal(t, msgApplyReleased, m.StatusMessage)
		assert.Equal(t, int64(1), m.ClaimEpoch)
		assert.Equal(t, PermitReady, h.permit().State)
		assert.Contains(t, h.roles.revokes(), testAccount+"/"+testMigID+"/1")

		svc, _ := newService(t, h, "gw-1")
		require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole))
		w.step = nil
		scanAndJoin(t.Context(), e)
		assert.Equal(t, ApplyQueued, h.record().ApplyState)
		scanAndJoin(t.Context(), e)
		m = h.record()
		assert.Equal(t, ApplyDone, m.ApplyState)
		assert.Equal(t, int64(2), m.ApplyGen)
	})
	t.Run("revoke fails", func(t *testing.T) {
		h := newHarness(t)
		e, w := applyExecutor(t, h, "node-a")
		copiedRoleJob(h)
		h.putPermit(RetryPermit{Gen: 1, State: PermitIdle})
		holdAt(w, "plan")
		scanAndJoin(t.Context(), e)
		h.roles.set(func(f *fakeRoles) { f.revokeErr = errors.New("a session record cannot be read") })
		rec, st := h.revisions()

		scanAndJoin(t.Context(), e)

		gotRec, gotSt := h.revisions()
		assert.Equal(t, []uint64{rec, st}, []uint64{gotRec, gotSt})
		assert.Equal(t, ApplyHeld, h.record().ApplyState)
		assert.Equal(t, PermitIdle, h.permit().State)
		h.roles.set(func(f *fakeRoles) { f.revokeErr = nil })
		scanAndJoin(t.Context(), e)
		assert.Equal(t, ApplyFailed, h.record().ApplyState)
	})
	t.Run("open intent", func(t *testing.T) {
		h := newHarness(t)
		e, w := applyExecutor(t, h, "node-a")
		copiedRoleJob(h)
		h.putPermit(RetryPermit{Gen: 1, State: PermitIdle})
		holdAt(w, "apply")
		scanAndJoin(t.Context(), e)
		require.Equal(t, IntentOpen, h.record().Intent.State)
		rec, st := h.revisions()

		scanAndJoin(t.Context(), e)

		gotRec, gotSt := h.revisions()
		assert.Equal(t, []uint64{rec, st}, []uint64{gotRec, gotSt})
		assert.Equal(t, ApplyHeld, h.record().ApplyState)
		assert.Equal(t, PermitIdle, h.permit().State)
	})
}

// A hold of a generation with a checkpoint stays held through later scans,
// with no ready permit and no retry.
func TestACheckpointHoldIsNeverReleased(t *testing.T) {
	cases := map[string]func(h *harness, dest *fakeDest, model *tofuModel){
		"state digest after init": func(_ *harness, _ *fakeDest, model *tofuModel) {
			model.initResult = func(res *WorkerResult) { res.State = tofuState(1) }
		},
		"lock digest after init": func(_ *harness, _ *fakeDest, model *tofuModel) {
			model.initResult = func(res *WorkerResult) { res.Lock = []byte("other") }
		},
		"identity mismatch": func(_ *harness, dest *fakeDest, _ *tofuModel) {
			dest.set(resRole.addr(), "unique_id", "AROAREPLACEMENT")
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			h, dest, e, _, model, _ := identityJob(t)
			h.putPermit(RetryPermit{Gen: 2, State: PermitIdle})
			mutate(h, dest, model)
			scanAndJoin(t.Context(), e)
			require.Equal(t, ApplyHeld, h.record().ApplyState)
			rec, st := h.revisions()

			scanAndJoin(t.Context(), e)
			scanAndJoin(t.Context(), e)

			gotRec, gotSt := h.revisions()
			assert.Equal(t, []uint64{rec, st}, []uint64{gotRec, gotSt})
			assert.Equal(t, ApplyHeld, h.record().ApplyState)
			assert.Equal(t, PermitIdle, h.permit().State)
			svc, _ := newService(t, h, "gw-1")
			require.ErrorIs(t, svc.RetryMigration(t.Context(), principal, testMigID, sameRole), ErrRefused)
		})
	}
}
