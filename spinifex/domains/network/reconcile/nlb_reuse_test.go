//test:in-package — the pass takes the unexported runDriftCycle and the
//concrete reconciler's load balancer stage.

package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const syncStream = "KV_spinifex-sync"

// grantHook calls after once, with the revision, when the first compare and
// swap on the bucket lands.
type grantHook struct {
	*kvstore.Bucket

	after func(rev uint64)
	fired bool
}

var _ kvsync.KVStore = (*grantHook)(nil)

func (g *grantHook) CompareAndSwap(ctx context.Context, key string, value []byte, rev uint64) (uint64, error) {
	next, err := g.Bucket.CompareAndSwap(ctx, key, value, rev)
	if err == nil && !g.fired && g.after != nil {
		g.fired = true
		g.after(next)
	}
	return next, err
}

func syncCreated(t *testing.T, js jetstream.JetStream) time.Time {
	t.Helper()
	s, err := js.Stream(t.Context(), syncStream)
	require.NoError(t, err)
	return s.CachedInfo().Created
}

// fillTo opens store and writes distinct keys until the sync stream's last
// sequence is seq.
func fillTo(t *testing.T, store *kvstore.Bucket, seq uint64) {
	t.Helper()
	_, err := store.KV(t.Context())
	require.NoError(t, err)
	for i := 0; ; i++ {
		last, err := store.LastSequence(t.Context(), ">")
		require.NoError(t, err)
		require.LessOrEqual(t, last, seq)
		if last == seq {
			return
		}
		_, err = store.CompareAndSwap(t.Context(), fmt.Sprintf("test.filler.%d", i), []byte("{}"), 0)
		require.NoError(t, err)
	}
}

func holderAt(t *testing.T, store *kvstore.Bucket, key string) (string, uint64) {
	t.Helper()
	value, rev, err := store.Load(t.Context(), key)
	require.NoError(t, err)
	var r struct {
		Holder string `json:"holder"`
	}
	require.NoError(t, json.Unmarshal(value, &r))
	return r.Holder, rev
}

// A pass whose sync stream is recreated after its grant, with another holder's
// grant at the same sequence, holds no lease and must observe nothing.
func TestNLBStage_ReplacedSyncStreamRefusesTheEarlierGrant(t *testing.T) {
	t.Run("no replacement", func(t *testing.T) {
		_, js := nlbJetStream(t)
		old := &grantHook{Bucket: kvstore.OpenSyncBucket(js)}
		fillTo(t, old.Bucket, 4)
		obs := newNLBRecorder()
		lease := NewLeaderLease(old, KeyVPCDReconcile, "node-1")

		_, err := runDriftCycle(t.Context(), nlbReconciler(t, steady(nlbCandidate(3), nil), obs), lease, js, "us-east-1a")
		require.NoError(t, err)
		assert.Equal(t, []NLBCandidate{*nlbCandidate(3)}, obs.observed())
	})

	t.Run("replaced after the grant at the same sequence", func(t *testing.T) {
		nc, js := nlbJetStream(t)
		old := &grantHook{Bucket: kvstore.OpenSyncBucket(js)}
		fillTo(t, old.Bucket, 4)
		before := syncCreated(t, js)
		lease := NewLeaderLease(old, KeyVPCDReconcile, "node-1")

		fresh := kvstore.OpenSyncBucket(testutil.NewJetStream(t, nc))
		replacement := NewLeaderLease(fresh, KeyVPCDReconcile, "node-2")
		var granted uint64
		old.after = func(rev uint64) {
			granted = rev
			require.NoError(t, js.DeleteKeyValue(t.Context(), "spinifex-sync"))
			fillTo(t, fresh, rev-1)
			tok, err := replacement.TryLock(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { replacement.Unlock(context.Background(), tok) })
			require.Equal(t, rev, tok.Generation, "the replacement grant reuses the sequence")
		}

		src := &nlbSource{next: func(call int) (*NLBCandidate, error) {
			if call == 1 {
				require.Equal(t, uint64(5), granted, "the earlier grant landed after the filler")
				assert.NotEqual(t, before, syncCreated(t, js), "the stream was recreated")
				holder, rev := holderAt(t, fresh, KeyVPCDReconcile)
				assert.Equal(t, "node-2", holder, "the leader holds the replacement")
				assert.Equal(t, granted, rev)
				seq, err := fresh.LastSequence(t.Context(), KeyVPCDReconcile)
				require.NoError(t, err)
				assert.Equal(t, granted, seq)
				select {
				case <-lease.Lost():
					t.Error("the earlier acquisition ended locally")
				default:
				}
			}
			return nlbCandidate(3), nil
		}}
		obs := newNLBRecorder()

		_, err := runDriftCycle(t.Context(), nlbReconciler(t, src, obs), lease, js, "us-east-1a")
		assert.ErrorIs(t, err, ErrPassIncomplete, "the earlier grant is not current on the replaced stream")
		assert.Empty(t, obs.observed(), "nothing is observed under the earlier grant")
	})
}
