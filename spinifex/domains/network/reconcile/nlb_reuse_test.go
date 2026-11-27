//test:in-package — the pass takes the unexported runDriftCycle and the
//concrete reconciler's load balancer stage.

package reconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const syncStream = "KV_spinifex-sync"

// streamHook is the sync bucket with a hook after the first compare and swap
// that lands, a hook after the first leader sequence read of the lease key,
// and a count of stream reads.
type streamHook struct {
	*kvstore.Bucket

	afterGrant    func(rev uint64)
	afterSequence func(seq uint64)

	mu                   sync.Mutex
	grantFired, seqFired bool
	streamReads          int
}

var (
	_ kvsync.KVStore        = (*streamHook)(nil)
	_ kvsync.SequenceReader = (*streamHook)(nil)
	_ kvsync.StreamReader   = (*streamHook)(nil)
)

func (h *streamHook) CompareAndSwap(ctx context.Context, key string, value []byte, rev uint64) (uint64, error) {
	next, err := h.Bucket.CompareAndSwap(ctx, key, value, rev)
	h.mu.Lock()
	fire := err == nil && !h.grantFired && h.afterGrant != nil
	h.grantFired = h.grantFired || fire
	h.mu.Unlock()
	if fire {
		h.afterGrant(next)
	}
	return next, err
}

func (h *streamHook) LastSequence(ctx context.Context, key string) (uint64, error) {
	seq, err := h.Bucket.LastSequence(ctx, key)
	h.mu.Lock()
	fire := err == nil && key == KeyVPCDReconcile && !h.seqFired && h.afterSequence != nil
	h.seqFired = h.seqFired || fire
	h.mu.Unlock()
	if fire {
		h.afterSequence(seq)
	}
	return seq, err
}

func (h *streamHook) StreamCreated(ctx context.Context) (kvsync.StreamStamp, error) {
	h.mu.Lock()
	h.streamReads++
	h.mu.Unlock()
	return h.Bucket.StreamCreated(ctx)
}

func (h *streamHook) reads() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.streamReads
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

// replacement recreates the sync stream from a fresh handle and lands node-2's
// grant at the sequence the earlier pass holds.
type replacement struct {
	t      *testing.T
	js     jetstream.JetStream
	fresh  *kvstore.Bucket
	lease  *kvsync.Lease
	before time.Time
	at     uint64
}

func newReplacement(t *testing.T, nc *nats.Conn, js jetstream.JetStream) *replacement {
	fresh := kvstore.OpenSyncBucket(testutil.NewJetStream(t, nc))
	return &replacement{t: t, js: js, fresh: fresh, lease: NewLeaderLease(fresh, KeyVPCDReconcile, "node-2"), before: syncCreated(t, js)}
}

func (r *replacement) land(seq uint64) {
	t := r.t
	r.at = seq
	require.NoError(t, r.js.DeleteKeyValue(t.Context(), "spinifex-sync"))
	fillTo(t, r.fresh, seq-1)
	tok, err := r.lease.TryLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { r.lease.Unlock(context.Background(), tok) })
	require.Equal(t, seq, tok.Generation, "the replacement grant reuses the sequence")
}

// requireHeldByReplacement checks, while the earlier pass is held, that the
// stream is new, its leader holds node-2 at the reused sequence and the earlier
// acquisition has not ended locally.
func (r *replacement) requireHeldByReplacement(earlier *kvsync.Lease) {
	t := r.t
	require.NotZero(t, r.at, "the replacement landed")
	assert.False(t, r.before.Equal(syncCreated(t, r.js)), "the recreated stream has a new creation time")
	holder, rev := holderAt(t, r.fresh, KeyVPCDReconcile)
	assert.Equal(t, "node-2", holder, "the leader holds the replacement")
	assert.Equal(t, r.at, rev)
	seq, err := r.fresh.LastSequence(t.Context(), KeyVPCDReconcile)
	require.NoError(t, err)
	assert.Equal(t, r.at, seq)
	select {
	case <-earlier.Lost():
		t.Error("the earlier acquisition ended locally")
	default:
	}
}

// A pass whose sync stream is recreated with another holder's grant at the same
// sequence, after its grant or after its leader sequence read, observes nothing.
func TestNLBStage_ReplacedSyncStreamRefusesTheEarlierGrant(t *testing.T) {
	t.Run("no replacement", func(t *testing.T) {
		_, js := nlbJetStream(t)
		old := &streamHook{Bucket: kvstore.OpenSyncBucket(js)}
		fillTo(t, old.Bucket, 4)
		obs := newNLBRecorder()
		lease := NewLeaderLease(old, KeyVPCDReconcile, "node-1")

		_, err := runDriftCycle(t.Context(), nlbReconciler(t, steady(nlbCandidate(3), nil), obs), lease, js, "us-east-1a")
		require.NoError(t, err)
		assert.Equal(t, []NLBCandidate{*nlbCandidate(3)}, obs.observed())
		assert.Equal(t, 4, old.reads(), "two samples around the grant and two around the sequence read")
	})

	t.Run("replaced after the grant at the same sequence", func(t *testing.T) {
		nc, js := nlbJetStream(t)
		old := &streamHook{Bucket: kvstore.OpenSyncBucket(js)}
		fillTo(t, old.Bucket, 4)
		lease := NewLeaderLease(old, KeyVPCDReconcile, "node-1")
		repl := newReplacement(t, nc, js)
		old.afterGrant = repl.land

		src := &nlbSource{next: func(call int) (*NLBCandidate, error) {
			if call == 1 {
				require.Equal(t, uint64(5), repl.at, "the earlier grant landed after the filler")
				repl.requireHeldByReplacement(lease)
			}
			return nlbCandidate(3), nil
		}}
		obs := newNLBRecorder()

		_, err := runDriftCycle(t.Context(), nlbReconciler(t, src, obs), lease, js, "us-east-1a")
		assert.ErrorIs(t, err, ErrPassIncomplete, "the earlier grant is not current on the replaced stream")
		assert.Equal(t, 2, old.reads(), "the samples around the grant refused before the confirmation")
		assert.Empty(t, obs.observed(), "nothing is observed under the earlier grant")
	})

	t.Run("replaced after the leader sequence read", func(t *testing.T) {
		nc, js := nlbJetStream(t)
		old := &streamHook{Bucket: kvstore.OpenSyncBucket(js)}
		fillTo(t, old.Bucket, 4)
		lease := NewLeaderLease(old, KeyVPCDReconcile, "node-1")
		repl := newReplacement(t, nc, js)
		old.afterSequence = func(seq uint64) {
			require.Equal(t, uint64(5), seq, "the leader answered the earlier grant")
			repl.land(seq)
			repl.requireHeldByReplacement(lease)
		}
		obs := newNLBRecorder()

		_, err := runDriftCycle(t.Context(), nlbReconciler(t, steady(nlbCandidate(3), nil), obs), lease, js, "us-east-1a")
		assert.ErrorIs(t, err, ErrPassIncomplete, "the earlier grant is not current on the replaced stream")
		assert.Equal(t, 4, old.reads(), "the trailing sample of the confirmation refused")
		assert.Empty(t, obs.observed(), "nothing is observed under the earlier grant")
		assert.Equal(t, uint64(5), repl.at)
	})
}

// On a store whose sync stream does not yet exist, the first pass cannot bind
// its grant: ordinary work runs and only the stage is incomplete. The next pass
// samples the stream the first one created and observes.
func TestNLBStage_ColdSyncStoreLeavesOnlyTheStageIncomplete(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	seedKV(t, js, ec2vpc.KVBucketVPCs, "000000000001.vpc-cold", ec2vpc.VPCRecord{
		VpcId: "vpc-cold", CidrBlock: "10.9.0.0/16", AZ: "us-east-1a", VNI: 109,
	})
	store := &streamHook{Bucket: kvstore.OpenSyncBucket(js)}
	lease := NewLeaderLease(store, KeyVPCDReconcile, "node-1")
	obs := newNLBRecorder()
	r, m := newTestReconciler(t)
	r.nlb = &NLBStage{Source: steady(nlbCandidate(3), nil), Observer: obs}

	_, err := runDriftCycle(t.Context(), r, lease, js, "us-east-1a")
	require.ErrorIs(t, err, ErrPassIncomplete)
	assert.Equal(t, 1, store.reads(), "the missing first sample left the grant unbound")
	assert.Contains(t, m.Routers, topology.VPCRouter("vpc-cold"), "the VPC stage ran on the cold pass")
	assert.Empty(t, obs.observed())
	assert.False(t, lease.Held(), "the cold pass released its grant")

	_, err = runDriftCycle(t.Context(), r, lease, js, "us-east-1a")
	require.NoError(t, err)
	assert.Equal(t, []NLBCandidate{*nlbCandidate(3)}, obs.observed(), "the next pass binds and observes")
	assert.Equal(t, 5, store.reads())
}

// A pass with no load balancer stage reads no stream metadata.
func TestNLBStage_AbsentStageReadsNoStream(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	store := &streamHook{Bucket: kvstore.OpenSyncBucket(js)}
	r, _ := newTestReconciler(t)

	_, err := runDriftCycle(t.Context(), r, NewLeaderLease(store, KeyVPCDReconcile, "node-1"), js, "us-east-1a")
	require.NoError(t, err)
	assert.Zero(t, store.reads())
}

// The sample after the grant binds the pass only to the stream sampled before
// it, and gives the reason when it does not.
func TestBindStream_NeedsTheSameStreamOnBothSidesOfTheGrant(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	lease := vpcdLease(js, "node-1")
	before, err := lease.StreamStamp(t.Context())
	require.NoError(t, err)

	got, err := bindStream(t.Context(), lease, before, nil)
	require.NoError(t, err)
	assert.Equal(t, before, got)

	_, err = bindStream(t.Context(), lease, kvsync.StreamStamp{}, kvsync.ErrUnavailable)
	assert.ErrorIs(t, err, kvsync.ErrUnavailable, "no sample before the grant")

	require.NoError(t, js.DeleteKeyValue(t.Context(), "spinifex-sync"))
	_, err = bindStream(t.Context(), lease, before, nil)
	assert.ErrorIs(t, err, kvsync.ErrUnavailable, "no stream after the grant")

	warmSync(t, js)
	_, err = bindStream(t.Context(), lease, before, nil)
	assert.ErrorIs(t, err, kvsync.ErrLost, "a stream recreated around the grant")
}
