package kvstore

import (
	"context"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func confirmBucket(t *testing.T) (*nats.Conn, jetstream.KeyValue) {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "confirm", History: 1})
	require.NoError(t, err)
	return nc, kv
}

func TestConfirmUnchanged(t *testing.T) {
	t.Parallel()
	nc, kv := confirmBucket(t)
	ctx := t.Context()

	require.NoError(t, ConfirmUnchanged(ctx, nc, "confirm", "check.a", "watched.a", 0),
		"a key never written is unchanged at revision 0")

	rev, err := kv.Put(ctx, "watched.a", []byte("one"))
	require.NoError(t, err)
	require.NoError(t, ConfirmUnchanged(ctx, nc, "confirm", "check.a", "watched.a", rev),
		"the key is still at the revision read")
	require.ErrorIs(t, ConfirmUnchanged(ctx, nc, "confirm", "check.a", "watched.a", 0), ErrChanged,
		"a write after revision 0 must refuse the check")

	_, err = kv.Put(ctx, "watched.a", []byte("two"))
	require.NoError(t, err)
	require.ErrorIs(t, ConfirmUnchanged(ctx, nc, "confirm", "check.a", "watched.a", rev), ErrChanged,
		"a write after the revision read must refuse the check")

	_, err = kv.Get(ctx, "check.a")
	assert.NoError(t, err, "the check record is stored under its own key")
}

// TestConfirmUnchanged_AStaleRefusalDoesNotHideAStoredCheck: a deposed leader
// refuses at once, but only a quorum leader can store the check, so a stored
// answer wins.
func TestConfirmUnchanged_AStaleRefusalDoesNotHideAStoredCheck(t *testing.T) {
	t.Parallel()
	nc, kv := confirmBucket(t)
	ctx := t.Context()
	rev, err := kv.Put(ctx, "watched.b", []byte("one"))
	require.NoError(t, err)

	stale, err := nats.Connect(nc.ConnectedUrl())
	require.NoError(t, err)
	t.Cleanup(stale.Close)
	_, err = stale.Subscribe("$KV.confirm.check.b", func(m *nats.Msg) {
		_ = m.Respond([]byte(`{"error":{"code":400,"err_code":10164,"description":"wrong last sequence"}}`))
	})
	require.NoError(t, err)
	require.NoError(t, stale.Flush())

	require.NoError(t, ConfirmUnchanged(ctx, nc, "confirm", "check.b", "watched.b", rev))
}

// TestConfirmUnchanged_OnlyARefusalIsNotAConfirmation: when the leader's
// answer is withheld and only a refusal arrives, nothing is confirmed.
func TestConfirmUnchanged_OnlyARefusalIsNotAConfirmation(t *testing.T) {
	t.Parallel()
	nc, _ := confirmBucket(t)
	ctx := t.Context()

	// A bucket the server does not hold: no stream answers, only the stand-in.
	stale, err := nats.Connect(nc.ConnectedUrl())
	require.NoError(t, err)
	t.Cleanup(stale.Close)
	_, err = stale.Subscribe("$KV.absent.check.c", func(m *nats.Msg) {
		_ = m.Respond([]byte(`{"error":{"code":400,"err_code":10164,"description":"wrong last sequence"}}`))
	})
	require.NoError(t, err)
	require.NoError(t, stale.Flush())

	require.ErrorIs(t, ConfirmUnchanged(ctx, nc, "absent", "check.c", "watched.c", 7), ErrChanged)
}

// TestConfirmUnchanged_ACheckNobodyAnswersEnds: during an election nobody may
// answer, and the caller's context can be its whole lifetime.
func TestConfirmUnchanged_ACheckNobodyAnswersEnds(t *testing.T) {
	t.Parallel()
	nc, _ := confirmBucket(t)

	silent, err := nats.Connect(nc.ConnectedUrl())
	require.NoError(t, err)
	t.Cleanup(silent.Close)
	_, err = silent.Subscribe("$KV.absent.check.d", func(*nats.Msg) {})
	require.NoError(t, err)
	require.NoError(t, silent.Flush())

	start := time.Now()
	err = ConfirmUnchanged(t.Context(), nc, "absent", "check.d", "watched.d", 1)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), confirmTimeout+time.Second)
}
