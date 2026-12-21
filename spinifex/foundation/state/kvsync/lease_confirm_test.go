package kvsync_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// confirmTTL keeps renewal out of these tests: the first renewal is a third of
// it away, so every revision the leader holds is one the test wrote.
const confirmTTL = time.Hour

func TestLease_ConfirmHeldCurrentAcquisition(t *testing.T) {
	s := stores(t, 1)
	l := kvsync.NewLease(s[0], leaseKey, "node-a", confirmTTL)
	tok, err := l.TryLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { l.Unlock(context.Background(), tok) })

	require.NoError(t, l.ConfirmHeld(t.Context(), tok))
	assert.ErrorIs(t, l.ConfirmHeld(t.Context(), kvsync.Token{Holder: "node-a", Generation: tok.Generation + 1}), kvsync.ErrLost)
	assert.ErrorIs(t, l.ConfirmHeld(t.Context(), kvsync.Token{Holder: "node-b", Generation: tok.Generation}), kvsync.ErrLost)
}

func TestLease_ConfirmHeldRefusesAnEndedAcquisition(t *testing.T) {
	s := stores(t, 1)
	l := kvsync.NewLease(s[0], leaseKey, "node-a", confirmTTL)
	old, err := l.TryLock(t.Context())
	require.NoError(t, err)
	l.Unlock(t.Context(), old)
	assert.ErrorIs(t, l.ConfirmHeld(t.Context(), old), kvsync.ErrLost, "a released acquisition")

	next, err := l.TryLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { l.Unlock(context.Background(), next) })
	assert.ErrorIs(t, l.ConfirmHeld(t.Context(), old), kvsync.ErrLost, "an earlier acquisition of a held lease")
	require.NoError(t, l.ConfirmHeld(t.Context(), next))
}

// A same-holder lease in another process adopts the key at once. The first
// lease still holds locally, but the leader has a write it did not make.
func TestLease_ConfirmHeldRefusesAWriteSinceTheLastLanded(t *testing.T) {
	s := stores(t, 2)
	a := kvsync.NewLease(s[0], leaseKey, "node-a", confirmTTL)
	b := kvsync.NewLease(s[1], leaseKey, "node-a", confirmTTL)
	tokA, err := a.TryLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { a.Unlock(context.Background(), tokA) })
	tokB, err := b.TryLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { b.Unlock(context.Background(), tokB) })

	require.Greater(t, tokB.Generation, tokA.Generation)
	requireOpen(t, a.Lost(), "the first lease has not noticed the adoption")
	assert.True(t, a.Held())
	seq, err := s[0].LastSequence(t.Context(), leaseKey)
	require.NoError(t, err)
	assert.Equal(t, tokB.Generation, seq, "the leader holds the adopting write")

	assert.ErrorIs(t, a.ConfirmHeld(t.Context(), tokA), kvsync.ErrLost)
	require.NoError(t, b.ConfirmHeld(t.Context(), tokB))
}

// sequenceFails answers LastSequence with err.
type sequenceFails struct {
	*kvstore.Bucket

	err error
}

func (s *sequenceFails) LastSequence(context.Context, string) (uint64, error) { return 0, s.err }

func TestLease_ConfirmHeldNeedsLeaderAuthority(t *testing.T) {
	t.Run("no sequence reader", func(t *testing.T) {
		m := memStores(1)
		l := kvsync.NewLease(m[0], leaseKey, "node-a", confirmTTL)
		tok, err := l.TryLock(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { l.Unlock(context.Background(), tok) })
		assert.ErrorIs(t, l.ConfirmHeld(t.Context(), tok), kvsync.ErrUnavailable)
	})

	t.Run("leader read fails", func(t *testing.T) {
		injected := errors.New("injected leader failure")
		store := &sequenceFails{Bucket: stores(t, 1)[0], err: injected}
		l := kvsync.NewLease(store, leaseKey, "node-a", confirmTTL)
		tok, err := l.TryLock(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { l.Unlock(context.Background(), tok) })
		err = l.ConfirmHeld(t.Context(), tok)
		require.ErrorIs(t, err, kvsync.ErrUnavailable)
		assert.ErrorIs(t, err, injected)
	})
}

func TestLease_CurrentTokenConfirms(t *testing.T) {
	l := kvsync.NewLease(stores(t, 1)[0], leaseKey, "node-a", confirmTTL)
	_, ok := l.Current()
	assert.False(t, ok, "nothing held yet")

	tok, err := l.TryLock(t.Context())
	require.NoError(t, err)
	cur, ok := l.Current()
	require.True(t, ok)
	assert.Equal(t, tok, cur)
	require.NoError(t, l.ConfirmHeld(t.Context(), cur))

	l.Unlock(t.Context(), tok)
	_, ok = l.Current()
	assert.False(t, ok, "released")
}
