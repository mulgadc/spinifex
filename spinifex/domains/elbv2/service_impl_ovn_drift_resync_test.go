package elbv2

import (
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// idleControlWindow is longer than the loop's backoff floor, so a pass in it
// could only come from startup, a watched write or an incomplete-pass retry.
const idleControlWindow = 8 * time.Second

// A target edit sealed before a restart reaches the stage on the idle resync
// of a new loop over the reopened stores, with no trigger and no watched write.
// It changes the package resync interval, so it must not run in parallel.
func TestOVNFixtureDriftStage_IdleResyncObservesThePersistedEdit(t *testing.T) {
	saved := reconcile.DriftInterval
	t.Cleanup(func() { reconcile.DriftInterval = saved })

	h := newOVNCreateHarness(t)
	p := h.projected(true)
	h.restart()
	h.openVIPs()
	first := newHeldSource(&fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}, 0)
	obs := newHoldingRecorder()
	a := h.stageLoop(first, obs, kvstore.OpenSyncBucket(h.js))
	a.trigger <- struct{}{}
	require.Equal(t, uint64(3), obs.await(t, intentDeadline).OwnerRevision)
	a.stop()
	obs.requireNone(t)

	require.NoError(t, h.register(p.tgArn, tuple(h.running(3), 0)))
	h.restart()
	ipamKV := h.openVIPs()
	reopened := &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}
	want, err := reopened.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.NotNil(t, want)
	require.Equal(t, uint64(4), want.OwnerRevision)
	require.Len(t, want.Targets, 3)
	h.takeOps()

	reconcile.DriftInterval = time.Hour
	idle := newHeldSource(reopened, 0)
	b := h.stageLoop(idle, obs, kvstore.OpenSyncBucket(h.js))
	assert.Never(t, func() bool { return idle.count() > 0 }, idleControlWindow, 50*time.Millisecond,
		"no pass runs without the resync")
	b.stop()
	obs.requireNone(t)

	reconcile.DriftInterval = 300 * time.Millisecond
	resync := newHeldSource(reopened, 0)
	c := h.stageLoop(resync, obs, kvstore.OpenSyncBucket(h.js))
	got := obs.await(t, intentDeadline)
	assert.Equal(t, *want, got, "the resync gives the persisted edit")
	c.stop()
	assert.GreaterOrEqual(t, resync.count(), 2, "the resync pass read the stores")
	h.requireOnlyReads()
	assert.Zero(t, ipamKV.writeCount(), "the stage writes no IPAM")
}
