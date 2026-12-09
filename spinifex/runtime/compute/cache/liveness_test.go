package instancecache_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/cache"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// newTestLiveness opens a cluster-state-shaped bucket and returns a Liveness
// over it, plus the raw KV handle so a test can write heartbeats directly.
func newTestLiveness(t *testing.T) (*instancecache.Liveness, jetstream.KeyValue) {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)

	bucket := fmt.Sprintf("cluster-%d", time.Now().UnixNano())
	kv, err := js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: bucket, History: 1})
	require.NoError(t, err)

	l := instancecache.NewLiveness(js, kvstore.Config{Name: bucket, History: 1})
	return l, kv
}

// putHeartbeat writes a heartbeat for node stamped age before the test's now.
func putHeartbeat(t *testing.T, kv jetstream.KeyValue, node string, now time.Time, age time.Duration) {
	t.Helper()
	key, data, err := instancecache.HeartbeatRecord(node, now.Add(-age))
	require.NoError(t, err)
	_, err = kv.Put(context.Background(), key, data)
	require.NoError(t, err)
}

// A node beating inside the threshold is live; one past it is stale. The
// boundary is checked from both sides so the comparison cannot be inverted
// without a failure.
func TestLiveness_StaleOnlyPastThreshold(t *testing.T) {
	t.Parallel()
	l, kv := newTestLiveness(t)
	now := time.Now()
	l.SetClock(func() time.Time { return now })

	putHeartbeat(t, kv, "fresh", now, time.Second)
	putHeartbeat(t, kv, "justInside", now, instancecache.NodeStaleAfter-time.Second)
	putHeartbeat(t, kv, "justOutside", now, instancecache.NodeStaleAfter+time.Second)

	ctx := context.Background()
	require.Equal(t, instancecache.NodeLive, l.State(ctx, "fresh"))

	l.SetFetchedAt(time.Time{})
	require.Equal(t, instancecache.NodeLive, l.State(ctx, "justInside"))
	require.Equal(t, instancecache.NodeStale, l.State(ctx, "justOutside"))
}

// A node that has never published a heartbeat is Unknown, not Stale. Silence
// from a node nobody has heard from is not evidence that it died.
func TestLiveness_UnheardNodeIsUnknownNotStale(t *testing.T) {
	t.Parallel()
	l, kv := newTestLiveness(t)
	now := time.Now()
	l.SetClock(func() time.Time { return now })
	putHeartbeat(t, kv, "known", now, time.Second)

	require.Equal(t, instancecache.NodeUnknown, l.State(context.Background(), "never-seen"))
}

// An unreadable store degrades every answer to Unknown rather than keeping the
// last one. Asserting liveness the gateway can no longer confirm is the lie
// this whole path exists to remove.
func TestLiveness_UnreadableStoreIsUnknown(t *testing.T) {
	t.Parallel()
	l, kv := newTestLiveness(t)
	now := time.Now()
	l.SetClock(func() time.Time { return now })
	putHeartbeat(t, kv, "node-a", now, time.Second)

	ctx := context.Background()
	require.Equal(t, instancecache.NodeLive, l.State(ctx, "node-a"))

	// Cancelled context stands in for a bucket the gateway cannot reach.
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	l.SetFetchedAt(time.Time{})
	require.Equal(t, instancecache.NodeUnknown, l.State(dead, "node-a"))
}

// An empty node name is Unknown, and a nil Liveness answers rather than
// panicking, so a caller wired without one degrades instead of crashing.
func TestLiveness_EmptyNodeAndNilReceiver(t *testing.T) {
	t.Parallel()
	l, _ := newTestLiveness(t)
	require.Equal(t, instancecache.NodeUnknown, l.State(context.Background(), ""))

	var nilLiveness *instancecache.Liveness
	require.Equal(t, instancecache.NodeUnknown, nilLiveness.State(context.Background(), "node-a"))
}

// The memo collapses repeated reads but must not outlive its window, or a
// node that goes silent would keep reporting live.
func TestLiveness_MemoExpires(t *testing.T) {
	t.Parallel()
	l, kv := newTestLiveness(t)
	now := time.Now()
	l.SetClock(func() time.Time { return now })
	putHeartbeat(t, kv, "node-a", now, time.Second)

	ctx := context.Background()
	require.Equal(t, instancecache.NodeLive, l.State(ctx, "node-a"))

	// Same heartbeat, but the clock has moved past the threshold. Within the
	// memo the cached answer stands; past it the re-read reports stale.
	now = now.Add(instancecache.NodeStaleAfter + time.Second)
	l.SetFetchedAt(now.Add(-instancecache.LivenessMemo / 2))
	require.Equal(t, instancecache.NodeStale, l.State(ctx, "node-a"),
		"staleness is judged against the current clock, not the read time")
}

// Read goes past the memo, so a heartbeat written after a memoised answer is
// seen at once; a node with no heartbeat is still Unknown.
func TestLiveness_ReadBypassesTheMemo(t *testing.T) {
	t.Parallel()
	l, kv := newTestLiveness(t)
	now := time.Now()
	l.SetClock(func() time.Time { return now })
	ctx := context.Background()

	putHeartbeat(t, kv, "node-a", now, time.Hour)
	require.Equal(t, instancecache.NodeStale, l.State(ctx, "node-a"))

	putHeartbeat(t, kv, "node-a", now, time.Second)
	require.Equal(t, instancecache.NodeStale, l.State(ctx, "node-a"), "the memo still holds the old beat")
	state, written, rev := l.Read(ctx, "node-a")
	require.Equal(t, instancecache.NodeLive, state)
	require.Equal(t, now.Add(-time.Second).UTC().Truncate(time.Second), written)
	entry, err := kv.Get(ctx, "heartbeat.node-a")
	require.NoError(t, err)
	require.Equal(t, entry.Revision(), rev, "Read returns the revision a check write is conditioned on")

	state, _, _ = l.Read(ctx, "never-seen")
	require.Equal(t, instancecache.NodeUnknown, state)
}
