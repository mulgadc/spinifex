//test:in-package — the resync pass runs through the package ovnCreateHarness and stageLoop,
//which read the unexported projectOVNFixture.

package elbv2

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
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

// lockedLog is a log sink the loop can write while the test reads it.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// driftPasses returns the trigger of each completed drift loop pass so far.
func (l *lockedLog) driftPasses() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for line := range strings.SplitSeq(l.buf.String(), "\n") {
		if !strings.Contains(line, `msg="reconcile pass complete"`) || !strings.Contains(line, "loop=vpcd/drift ") {
			continue
		}
		_, after, _ := strings.Cut(line, " trigger=")
		trigger, _, _ := strings.Cut(after, " ")
		out = append(out, trigger)
	}
	return out
}

// captureDriftLog sends the default logger to a new sink at debug level until
// the test ends.
func captureDriftLog(t *testing.T) *lockedLog {
	t.Helper()
	l := &lockedLog{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return l
}

// A target edit sealed before a restart reaches the stage over the reopened
// stores in the first pass after the startup seed, and the loop logs that pass
// as the resync. It changes package defaults, so it is serial.
func TestOVNFixtureDriftStage_IdleResyncObservesThePersistedEdit(t *testing.T) {
	saved := reconcile.DriftInterval
	t.Cleanup(func() { reconcile.DriftInterval = saved }) //nolint:reassign // restoring the resync interval captured above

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

	reconcile.DriftInterval = time.Hour //nolint:reassign // test-local resync interval, restored in cleanup; the test is serial
	idle := newHeldSource(reopened, 0)
	b := h.stageLoop(idle, obs, kvstore.OpenSyncBucket(h.js))
	assert.Never(t, func() bool { return idle.count() > 0 }, idleControlWindow, 50*time.Millisecond,
		"no pass runs without the resync")
	b.stop()
	obs.requireNone(t)

	logs := captureDriftLog(t)
	reconcile.DriftInterval = 300 * time.Millisecond //nolint:reassign // test-local resync interval, restored in cleanup; the test is serial
	resync := newHeldSource(reopened, 0)
	held := newHoldingRecorder()
	held.hold = make(chan struct{})
	c := h.stageLoop(resync, held, kvstore.OpenSyncBucket(h.js))
	got := held.await(t, intentDeadline)
	assert.Equal(t, *want, got, "the resync gives the persisted edit")
	assert.Equal(t, []string{"startup"}, logs.driftPasses(), "only the startup seed completed before the observation")
	close(held.hold)
	require.Eventually(t, func() bool { return len(logs.driftPasses()) >= 2 }, intentDeadline, 10*time.Millisecond,
		"the observing pass completes")
	c.stop()
	assert.Equal(t, "resync", logs.driftPasses()[1], "the observing pass was the resync")
	assert.NotContains(t, logs.driftPasses(), "change", "no watched write woke the loop")
	assert.NotContains(t, logs.driftPasses(), "deadline", "no retry deadline woke the loop")
	assert.GreaterOrEqual(t, resync.count(), 2, "the resync pass read the stores")
	h.requireOnlyReads()
	assert.Zero(t, ipamKV.writeCount(), "the stage writes no IPAM")
}
