package kvstore_test

import (
	"context"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The stream read neither opens nor creates the bucket, and a recreated stream
// reports a new creation time.
func TestSyncBucket_StreamCreatedReadsWithoutCreating(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	b := kvstore.OpenSyncBucket(js)

	_, err := b.StreamCreated(t.Context())
	require.ErrorIs(t, err, jetstream.ErrStreamNotFound)
	_, err = js.Stream(t.Context(), "KV_spinifex-sync")
	require.ErrorIs(t, err, jetstream.ErrStreamNotFound, "the read created no stream")

	_, err = b.KV(t.Context())
	require.NoError(t, err)
	first, err := b.StreamCreated(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "KV_spinifex-sync", first.Stream)
	assert.False(t, first.Created.IsZero())

	require.NoError(t, js.DeleteKeyValue(t.Context(), "spinifex-sync"))
	_, err = kvstore.OpenSyncBucket(js).KV(t.Context())
	require.NoError(t, err)
	again, err := b.StreamCreated(t.Context())
	require.NoError(t, err)
	assert.False(t, first.Matches(again), "a recreated stream has a new creation time")
}

// renamedJS answers STREAM.INFO with the real stream under another name.
type renamedJS struct{ jetstream.JetStream }

type renamedStream struct{ jetstream.Stream }

func (r renamedJS) Stream(ctx context.Context, name string) (jetstream.Stream, error) {
	s, err := r.JetStream.Stream(ctx, name)
	if err != nil {
		return nil, err
	}
	return renamedStream{Stream: s}, nil
}

func (s renamedStream) CachedInfo() *jetstream.StreamInfo {
	info := *s.Stream.CachedInfo()
	info.Config.Name = "KV_other"
	return &info
}

func TestSyncBucket_StreamCreatedNeedsTheConfiguredStream(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	_, err := kvstore.OpenSyncBucket(js).KV(t.Context())
	require.NoError(t, err)

	_, err = kvstore.OpenSyncBucket(renamedJS{JetStream: js}).StreamCreated(t.Context())
	require.ErrorContains(t, err, "the response names another stream")
}

func TestSyncBucket_StreamCreatedNeedsAClient(t *testing.T) {
	t.Parallel()
	_, err := kvstore.OpenSyncBucket(nil).StreamCreated(t.Context())
	require.EqualError(t, err, "kvstore: sync bucket has no JetStream client")
}
