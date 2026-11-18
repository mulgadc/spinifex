package jetstream_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/sqs/message"
	sqsjs "github.com/mulgadc/spinifex/spinifex/domains/sqs/message/jetstream"
	jsapi "github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errListingCut = errors.New("bucket listing cut short")

// faultJS passes through to a real server except for the bucket listing and
// the stream opens a test replaces.
type faultJS struct {
	jsapi.JetStream

	names  func() jsapi.KeyValueNamesLister
	opens  map[string]error
	listed int
}

func (f *faultJS) KeyValueStoreNames(ctx context.Context) jsapi.KeyValueNamesLister {
	f.listed++
	if f.names != nil {
		return f.names()
	}
	return f.JetStream.KeyValueStoreNames(ctx)
}

func (f *faultJS) Stream(ctx context.Context, name string) (jsapi.Stream, error) {
	if err := f.opens[name]; err != nil {
		return nil, err
	}
	return f.JetStream.Stream(ctx, name)
}

// partialNames yields some bucket names, then reports that the listing failed.
type partialNames struct{ ch chan string }

func cutListing(names ...string) jsapi.KeyValueNamesLister {
	ch := make(chan string, len(names))
	for _, n := range names {
		ch <- n
	}
	close(ch)
	return partialNames{ch: ch}
}

func (p partialNames) Name() <-chan string { return p.ch }
func (partialNames) Error() error          { return errListingCut }

// splitState builds a queue whose state sits in its recorded bucket and in a
// bucket only a wider configuration provisioned, beside a neighbour whose
// queue ID extends the target's.
func splitState(t *testing.T, js jsapi.JetStream) (target, neighbour message.Namespace, body message.Position) {
	t.Helper()
	ctx := context.Background()
	wide, err := sqsjs.New(ctx, js, sqsjs.Config{MessageStreams: 1, StateBuckets: 4, DuplicateWindow: time.Minute})
	require.NoError(t, err)
	target = ns(0, 1, "target")
	elsewhere := ns(0, 3, "target")
	neighbour = ns(0, 3, "target-2")

	body = appendTo(t, wide, target, "body")
	_, err = wide.PutState(ctx, target, body, []byte("recorded"), 0)
	require.NoError(t, err)
	_, err = wide.PutState(ctx, elsewhere, body+1, []byte("elsewhere"), 0)
	require.NoError(t, err)
	p := appendTo(t, wide, neighbour, "neighbour")
	_, err = wide.PutState(ctx, neighbour, p, []byte("n"), 0)
	require.NoError(t, err)
	return target, neighbour, body
}

func stateSubjects(t *testing.T, js jsapi.JetStream, shard message.Shard, q message.Namespace) map[string]uint64 {
	t.Helper()
	ctx := context.Background()
	bucket := sqsjs.BucketName(shard)
	state, err := js.Stream(ctx, "KV_"+bucket)
	require.NoError(t, err)
	info, err := state.Info(ctx, jsapi.WithSubjectFilter("$KV."+bucket+"."+sqsjs.StateKey(q, 0)[:len(sqsjs.StateKey(q, 0))-2]+".>"))
	require.NoError(t, err)
	return info.State.Subjects
}

// TestDeleteNamespaceClearsEveryStateBucket: a queue's state in any existing
// state bucket, including one the current configuration no longer counts,
// is counted and purged with its bodies; a neighbour is untouched.
// Verifies: ADR-0011:S9.
func TestDeleteNamespaceClearsEveryStateBucket(t *testing.T) {
	t.Parallel()
	_, js := startServer(t, t.TempDir())
	ctx := context.Background()
	target, neighbour, _ := splitState(t, js)
	s, err := sqsjs.New(ctx, js, testConfig)
	require.NoError(t, err)

	requireUsage(t, s, target, message.Usage{Messages: 1, States: 2})
	require.NoError(t, s.DeleteNamespace(ctx, target))
	requireUsage(t, s, target, message.Usage{})
	for _, shard := range []message.Shard{1, 3} {
		assert.Empty(t, stateSubjects(t, js, shard, target), "no record or marker of the queue remains in %s", sqsjs.BucketName(shard))
	}

	requireUsage(t, s, neighbour, message.Usage{Messages: 1, States: 1})
	require.NoError(t, s.DeleteNamespace(ctx, target), "deleting again succeeds")
}

// TestDeleteNamespaceRefusesAnIncompleteCleanup: a bucket listing that fails
// part way, or a listed bucket that cannot be opened, fails the call before
// any body or state of the queue is purged.
func TestDeleteNamespaceRefusesAnIncompleteCleanup(t *testing.T) {
	t.Parallel()
	for name, fault := range map[string]func(*faultJS){
		"listing cut short": func(f *faultJS) {
			f.names = func() jsapi.KeyValueNamesLister { return cutListing(sqsjs.BucketName(0), sqsjs.BucketName(1)) }
		},
		"listed bucket unopenable": func(f *faultJS) {
			f.opens = map[string]error{"KV_" + sqsjs.BucketName(3): errors.New("bucket unavailable")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, js := startServer(t, t.TempDir())
			ctx := context.Background()
			target, _, body := splitState(t, js)
			healthy, err := sqsjs.New(ctx, js, testConfig)
			require.NoError(t, err)
			f := &faultJS{JetStream: js}
			faulty, err := sqsjs.New(ctx, f, testConfig)
			require.NoError(t, err)
			fault(f)
			f.listed = 0

			require.Error(t, faulty.DeleteNamespace(ctx, target))
			require.Positive(t, f.listed, "the call reached the bucket listing")
			got, err := healthy.Get(ctx, target, body)
			require.NoError(t, err, "the body survives the failed call")
			assert.Equal(t, []byte("body"), got.Body)
			requireUsage(t, healthy, target, message.Usage{Messages: 1, States: 2})
		})
	}
}

// TestCountRefusesAnIncompleteListing: a count over a partial bucket listing
// is an error, never a short count.
func TestCountRefusesAnIncompleteListing(t *testing.T) {
	t.Parallel()
	_, js := startServer(t, t.TempDir())
	ctx := context.Background()
	target, _, _ := splitState(t, js)
	f := &faultJS{JetStream: js}
	s, err := sqsjs.New(ctx, f, testConfig)
	require.NoError(t, err)
	f.names = func() jsapi.KeyValueNamesLister { return cutListing(sqsjs.BucketName(1)) }

	_, err = s.Count(ctx, target)
	require.ErrorIs(t, err, errListingCut)
}
