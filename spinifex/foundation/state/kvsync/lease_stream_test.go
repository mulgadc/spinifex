package kvsync_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// streamAnswers answers each StreamCreated with stamp and err.
type streamAnswers struct {
	*kvstore.Bucket

	stamp kvsync.StreamStamp
	err   error
}

func (s *streamAnswers) StreamCreated(context.Context) (kvsync.StreamStamp, error) {
	return s.stamp, s.err
}

func TestStreamStamp_MatchesOnlyASampledEqualStamp(t *testing.T) {
	at := time.Date(2026, 11, 28, 1, 0, 0, 5, time.UTC)
	s := kvsync.StreamStamp{Stream: "KV_spinifex-sync", Created: at}
	assert.True(t, s.Matches(kvsync.StreamStamp{Stream: s.Stream, Created: at.In(time.FixedZone("x", 3600))}), "the same instant")
	assert.False(t, s.Matches(kvsync.StreamStamp{Stream: s.Stream, Created: at.Add(time.Nanosecond)}))
	assert.False(t, s.Matches(kvsync.StreamStamp{Stream: "KV_other", Created: at}))
	assert.False(t, kvsync.StreamStamp{}.Matches(kvsync.StreamStamp{}), "an unsampled stamp")
	assert.False(t, kvsync.StreamStamp{Created: at}.Matches(kvsync.StreamStamp{Created: at}), "a stamp with no stream name")
}

func TestLease_StreamStampNeedsAFreshNamedAnswer(t *testing.T) {
	t.Run("sampled", func(t *testing.T) {
		l := kvsync.NewLease(stores(t, 1)[0], leaseKey, "node-a", confirmTTL)
		tok, err := l.TryLock(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { l.Unlock(context.Background(), tok) })
		first, err := l.StreamStamp(t.Context())
		require.NoError(t, err)
		again, err := l.StreamStamp(t.Context())
		require.NoError(t, err)
		assert.True(t, first.Matches(again))
	})

	t.Run("no stream reader", func(t *testing.T) {
		_, err := kvsync.NewLease(memStores(1)[0], leaseKey, "node-a", confirmTTL).StreamStamp(t.Context())
		assert.ErrorIs(t, err, kvsync.ErrUnavailable)
	})

	t.Run("reader fails", func(t *testing.T) {
		injected := errors.New("injected stream failure")
		store := &streamAnswers{Bucket: stores(t, 1)[0], err: injected}
		_, err := kvsync.NewLease(store, leaseKey, "node-a", confirmTTL).StreamStamp(t.Context())
		require.ErrorIs(t, err, kvsync.ErrUnavailable)
		assert.ErrorIs(t, err, injected)
	})

	t.Run("no stream name", func(t *testing.T) {
		store := &streamAnswers{Bucket: stores(t, 1)[0], stamp: kvsync.StreamStamp{Created: time.Now()}}
		_, err := kvsync.NewLease(store, leaseKey, "node-a", confirmTTL).StreamStamp(t.Context())
		assert.ErrorIs(t, err, kvsync.ErrUnavailable)
	})

	t.Run("no creation time", func(t *testing.T) {
		store := &streamAnswers{Bucket: stores(t, 1)[0], stamp: kvsync.StreamStamp{Stream: "KV_spinifex-sync"}}
		_, err := kvsync.NewLease(store, leaseKey, "node-a", confirmTTL).StreamStamp(t.Context())
		assert.ErrorIs(t, err, kvsync.ErrUnavailable)
	})
}

func TestLease_ConfirmHeldOnNeedsTheSampledStream(t *testing.T) {
	l := kvsync.NewLease(stores(t, 1)[0], leaseKey, "node-a", confirmTTL)
	tok, err := l.TryLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { l.Unlock(context.Background(), tok) })
	stamp, err := l.StreamStamp(t.Context())
	require.NoError(t, err)

	require.NoError(t, l.ConfirmHeldOn(t.Context(), tok, stamp))
	assert.ErrorIs(t, l.ConfirmHeldOn(t.Context(), tok, kvsync.StreamStamp{}), kvsync.ErrUnavailable, "no stamp")
	assert.ErrorIs(t, l.ConfirmHeldOn(t.Context(), tok, kvsync.StreamStamp{Created: stamp.Created}), kvsync.ErrUnavailable, "no stream name")
	assert.ErrorIs(t, l.ConfirmHeldOn(t.Context(), tok, kvsync.StreamStamp{Stream: stamp.Stream, Created: stamp.Created.Add(-time.Nanosecond)}), kvsync.ErrLost, "another creation time")
	assert.ErrorIs(t, l.ConfirmHeldOn(t.Context(), tok, kvsync.StreamStamp{Stream: "KV_other", Created: stamp.Created}), kvsync.ErrLost, "another stream")
	assert.ErrorIs(t, l.ConfirmHeldOn(t.Context(), kvsync.Token{Holder: "node-a", Generation: tok.Generation + 1}, stamp), kvsync.ErrLost, "another acquisition")
}

// endsInTrailingSample answers the trailing confirm sample with the real stamp
// after it ends the local acquisition, as a lease that expires mid-response.
type endsInTrailingSample struct {
	*kvstore.Bucket

	mu        sync.Mutex
	lease     *kvsync.Lease
	tok       kvsync.Token
	armed     bool
	samples   int
	sequences int
}

func (s *endsInTrailingSample) LastSequence(ctx context.Context, key string) (uint64, error) {
	s.mu.Lock()
	if s.armed {
		s.sequences++
	}
	s.mu.Unlock()
	return s.Bucket.LastSequence(ctx, key)
}

func (s *endsInTrailingSample) StreamCreated(ctx context.Context) (kvsync.StreamStamp, error) {
	stamp, err := s.Bucket.StreamCreated(ctx)
	s.mu.Lock()
	if s.armed {
		s.samples++
	}
	end := s.armed && s.samples == 2
	s.mu.Unlock()
	if end {
		s.lease.Unlock(ctx, s.tok)
	}
	return stamp, err
}

func TestLease_ConfirmHeldOnRechecksTheAcquisitionAfterTheTrailingSample(t *testing.T) {
	store := &endsInTrailingSample{Bucket: stores(t, 1)[0]}
	l := kvsync.NewLease(store, leaseKey, "node-a", confirmTTL)
	tok, err := l.TryLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { l.Unlock(context.Background(), tok) })
	stamp, err := l.StreamStamp(t.Context())
	require.NoError(t, err)
	seq, err := store.Bucket.LastSequence(t.Context(), leaseKey)
	require.NoError(t, err)
	require.Equal(t, tok.Generation, seq, "the leader sequence matches the local acquisition")

	store.mu.Lock()
	store.lease, store.tok, store.armed = l, tok, true
	store.mu.Unlock()
	err = l.ConfirmHeldOn(t.Context(), tok, stamp)
	require.ErrorIs(t, err, kvsync.ErrLost)

	store.mu.Lock()
	defer store.mu.Unlock()
	assert.Equal(t, 1, store.sequences, "the leader sequence check was reached")
	assert.Equal(t, 2, store.samples, "the trailing stream sample was reached")
}
