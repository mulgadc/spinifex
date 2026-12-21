package elbv2

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const wakeWait = 5 * time.Second

func lastSeq(t *testing.T, kv jetstream.KeyValue) uint64 {
	t.Helper()
	st, err := kv.Status(t.Context())
	require.NoError(t, err)
	bs, ok := st.(*jetstream.KeyValueBucketStatus)
	require.True(t, ok, "bucket status type %T", st)
	return bs.StreamInfo().State.LastSeq
}

// countWakes swaps the wake channel for a deep one so each wake is counted.
func countWakes(w *nlbWatcher) {
	w.wake = make(chan struct{}, 16)
}

func TestNLBIntentLoop_AppliedRecordActivatesWithoutATick(t *testing.T) {
	e := newIntentEnv(t)
	e.setState(t, StateProvisioning)
	ctx, cancel := context.WithCancel(t.Context())
	w := newNLBWatcher(e.svc.store, func() bool { return true })
	ticks := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		runNLBIntentLoop(ctx, ticks, w, e.rec.pass)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	ticks <- time.Now()
	require.Eventually(t, func() bool {
		_, err := e.svc.store.intentGet(t.Context(), "lb1")
		return err == nil && w.open() == 4
	}, wakeWait, 10*time.Millisecond, "the first tick opens the watches and writes the intent")
	require.Equal(t, StateProvisioning, e.state(t))

	e.putApplied(t, 1)
	assert.Eventually(t, func() bool { return e.state(t) == StateActive }, wakeWait, 10*time.Millisecond,
		"the applied record wakes the pass, which activates with no further tick")
}

func TestNLBIntentPass_NoChangePassWritesNothing(t *testing.T) {
	e := newIntentEnv(t)
	ctx := t.Context()
	e.setState(t, StateProvisioning)
	e.rec.pass(ctx)
	e.putApplied(t, 1)
	e.rec.pass(ctx)
	require.Equal(t, StateActive, e.state(t))

	st := e.svc.store
	buckets := map[string]jetstream.KeyValue{"elbv2": st.kv, "intent": st.intentKV, "applied": st.appliedKV, "health": st.healthKV}
	before := map[string]uint64{}
	for name, kv := range buckets {
		before[name] = lastSeq(t, kv)
	}
	e.rec.pass(ctx)
	for name, kv := range buckets {
		assert.Equal(t, before[name], lastSeq(t, kv), "a pass with no change writes nothing to the %s bucket", name)
	}
}

func TestNLBIntentLoop_BurstOfWakesGivesAtMostTwoPasses(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	w := newNLBWatcher(nil, func() bool { return true })
	entered, release := make(chan struct{}), make(chan struct{})
	var passes atomic.Int32
	pass := func(context.Context) {
		if passes.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	done := make(chan struct{})
	go func() {
		runNLBIntentLoop(ctx, nil, w, pass)
		close(done)
	}()

	w.wake <- struct{}{}
	<-entered
	for range 10 {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
	close(release)
	require.Eventually(t, func() bool { return passes.Load() == 2 && len(w.wake) == 0 }, wakeWait, 10*time.Millisecond)
	cancel()
	<-done
	assert.Equal(t, int32(2), passes.Load(), "ten wakes during a pass give one queued pass")
}

func TestNLBWatcher_LeaseLossClosesTheWatches(t *testing.T) {
	e := newIntentEnv(t)
	var held atomic.Bool
	held.Store(true)
	w := newNLBWatcher(e.svc.store, held.Load)
	t.Cleanup(w.stop)

	w.sync(t.Context())
	require.Equal(t, 4, w.open())
	held.Store(false)
	w.sync(t.Context())
	assert.Zero(t, w.open(), "no watch stays open without the lease")
}

func TestNLBWatcher_LegacyHeartbeatDoesNotWake(t *testing.T) {
	e := newIntentEnv(t)
	ctx := t.Context()
	legacy := intentLB(nil)
	legacy.LoadBalancerID, legacy.LoadBalancerArn, legacy.Realization = "legacy1", intentLBArn+"-legacy", ""
	require.NoError(t, e.svc.store.PutLoadBalancer(ctx, legacy))
	w := newNLBWatcher(e.svc.store, func() bool { return true })
	countWakes(w)
	t.Cleanup(w.stop)
	w.sync(ctx)

	_, err := e.svc.store.UpdateLoadBalancer(ctx, "legacy1", func(lb *LoadBalancerRecord) (bool, error) {
		lb.StateReason = "heartbeat"
		return true, nil
	})
	require.NoError(t, err)
	e.setState(t, StateProvisioning)

	// Both writes go through the one lb watch in order, so the OVN wake comes
	// after the legacy update was seen.
	require.Eventually(t, func() bool { return len(w.wake) > 0 }, wakeWait, 10*time.Millisecond)
	assert.Len(t, w.wake, 1, "only the OVN load balancer write wakes the pass")
}

func TestNLBWatcher_ListenerWakesOnlyForAnNLBProtocol(t *testing.T) {
	e := newIntentEnv(t)
	ctx := t.Context()
	w := newNLBWatcher(e.svc.store, func() bool { return true })
	countWakes(w)
	t.Cleanup(w.stop)
	w.sync(ctx)

	alb := intentListener("l-http", ProtocolHTTP, 80, intentTGArn)
	require.NoError(t, e.svc.store.PutListener(ctx, alb))
	require.NoError(t, e.svc.store.PutListener(ctx, intentListener("l-udp", ProtocolUDP, 53, intentTGArn)))

	require.Eventually(t, func() bool { return len(w.wake) > 0 }, wakeWait, 10*time.Millisecond)
	assert.Len(t, w.wake, 1, "only the UDP listener wakes the pass")
}

func TestNLBWatcher_AppliedUpdateWakesAfterTheWatchReopens(t *testing.T) {
	e := newIntentEnv(t)
	w := newNLBWatcher(e.svc.store, func() bool { return true })
	t.Cleanup(w.stop)
	w.sync(t.Context())

	w.mu.Lock()
	applied := w.watches["applied"]
	w.mu.Unlock()
	require.NotNil(t, applied)
	require.NoError(t, applied.Stop())
	require.Eventually(t, func() bool { return w.open() == 3 }, wakeWait, 10*time.Millisecond, "a closed watch is cleared")

	w.sync(t.Context())
	require.Equal(t, 4, w.open(), "the next sync reopens the watch under the same lease")
	select {
	case <-w.wake:
	default:
	}
	e.putApplied(t, 1)
	select {
	case <-w.wake:
	case <-time.After(wakeWait):
		t.Fatal("an applied update did not wake the pass after the watch reopened")
	}
}
