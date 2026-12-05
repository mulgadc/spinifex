package viperblock

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stallingKV is a lease store whose leader stalls and then recovers. The first
// Update has already used its whole timeout when it returns. Later Updates wait
// until the store recovers and are then applied, as a request held by a
// stalled leader is.
type stallingKV struct {
	jetstream.KeyValue

	recovered chan struct{}

	mu    sync.Mutex
	calls int
}

func (k *stallingKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	k.mu.Lock()
	k.calls++
	first := k.calls == 1
	k.mu.Unlock()
	if first {
		return 0, context.DeadlineExceeded
	}
	select {
	case <-k.recovered:
		return k.KeyValue.Update(ctx, key, value, last)
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// TestVolumeLease_AStoreThatRecoversBeforeTheDeadlineKeepsTheLease is the
// 2026-12-05 surrender that came 0.6 s after the store recovered. The last
// renewal failed 3 s before the validity deadline, the next check was due at
// the deadline, and no attempt was in flight when the store came back.
func TestVolumeLease_AStoreThatRecoversBeforeTheDeadlineKeepsTheLease(t *testing.T) {
	t.Parallel()

	_, natsURL := setupEmbeddedNATS(t)
	leases := newTestLeases(t, natsURL, "node-a")
	lost := make(chan leaseLossKind, 1)
	leases.onLost = func(_ context.Context, _ string, kind leaseLossKind) { lost <- kind }

	lease, err := leases.acquire(t.Context(), "vol-recoversbeforedeadline")
	require.NoError(t, err)
	stopRenewals(lease)

	kv := &stallingKV{KeyValue: leases.kv, recovered: make(chan struct{})}
	leases.kv = kv

	// 3 s of validity left, and the renewal that just failed is this one.
	const left = 3 * time.Second
	lease.mu.Lock()
	lease.confirmed = time.Now().Add(-volumeLeaseValidity + left)
	was := lease.confirmed
	lease.mu.Unlock()
	require.True(t, lease.renew(t.Context()), "a renewal that timed out is not a lost lease")

	lease.mu.Lock()
	lease.done = make(chan struct{})
	lease.mu.Unlock()
	go lease.renewLoop(t.Context())
	t.Cleanup(func() { stopRenewals(lease) })

	// The store recovers 0.6 s before the deadline, as it did on prod.
	select {
	case kind := <-lost:
		t.Fatalf("the lease was surrendered (%v) before the store recovered", kind)
	case <-time.After(left - 600*time.Millisecond):
	}
	close(kv.recovered)

	select {
	case kind := <-lost:
		t.Fatalf("the store recovered before the deadline and the lease was surrendered anyway (%v)", kind)
	case <-time.After(600*time.Millisecond + time.Second):
	}
	assert.False(t, lease.expiredLocally(), "the lease is past its deadline with a store that answers")
	assert.True(t, lease.lastConfirmed().After(was), "no renewal reached the recovered store before the deadline")
}
