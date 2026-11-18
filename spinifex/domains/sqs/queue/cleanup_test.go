package queue

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/sqs/message"
	sqsjs "github.com/mulgadc/spinifex/spinifex/domains/sqs/message/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cleanupFixture struct {
	*fixture

	msgs *sqsjs.Store
}

func newCleanupFixture(t *testing.T) *cleanupFixture {
	t.Helper()
	f := newFixture(t)
	ms, err := sqsjs.New(context.Background(), f.js, sqsjs.Config{MessageStreams: 16, StateBuckets: 8, DuplicateWindow: time.Minute})
	require.NoError(t, err)
	return &cleanupFixture{fixture: f, msgs: ms}
}

func (f *cleanupFixture) cleaner(p Purger) *Cleaner {
	if p == nil {
		p = f.msgs
	}
	return &Cleaner{Queues: f.store, Messages: p}
}

// seed stores a body and a state record in the queue's namespace.
func (f *cleanupFixture) seed(t *testing.T, ns message.Namespace, body string) message.Position {
	t.Helper()
	ctx := context.Background()
	res, err := f.msgs.Append(ctx, ns, message.AppendInput{Body: []byte(body)})
	require.NoError(t, err)
	_, err = f.msgs.PutState(ctx, ns, res.Position, []byte("inflight"), 0)
	require.NoError(t, err)
	return res.Position
}

func (f *cleanupFixture) usage(t *testing.T, ns message.Namespace) message.Usage {
	t.Helper()
	u, err := f.msgs.Count(context.Background(), ns)
	require.NoError(t, err)
	return u
}

// requireIntact proves the body and the state record at pos both survive.
func (f *cleanupFixture) requireIntact(t *testing.T, ns message.Namespace, pos message.Position, body string) {
	t.Helper()
	ctx := context.Background()
	m, err := f.msgs.Get(ctx, ns, pos)
	require.NoError(t, err, "the body survives")
	assert.Equal(t, body, string(m.Body))
	st, err := f.msgs.GetState(ctx, ns, pos)
	require.NoError(t, err, "the state record survives")
	assert.Equal(t, "inflight", string(st.Value))
}

// deletingQueue creates name with one stored message and records its
// deletion at the fixture's current time.
func (f *cleanupFixture) deletingQueue(t *testing.T, name string) (Record, message.Position) {
	t.Helper()
	q, err := create(f.fixture, name, nil)
	require.NoError(t, err)
	pos := f.seed(t, q.Namespace(), "m-"+name)
	_, err = markDeleting(f.fixture, name)
	require.NoError(t, err)
	return q, pos
}

func pass(t *testing.T, c *Cleaner) time.Duration {
	t.Helper()
	revisit, err := c.Pass(context.Background())
	require.NoError(t, err)
	return revisit
}

// Cleanup reserves the name at once but purges nothing until the 60-second
// reservation has passed; then it purges the queue and keeps its deleting
// record and binding for finalization.
func TestCleanerPurgesOnlyAfterTheReservation(t *testing.T) {
	f := newCleanupFixture(t)
	t0 := f.now
	q, _ := f.deletingQueue(t, "orders")
	c := f.cleaner(nil)

	f.now = t0.Add(ReservationPeriod - time.Millisecond)
	assert.Equal(t, time.Millisecond, pass(t, c), "revisit when the reservation ends")
	assert.Equal(t, message.Usage{Messages: 1, States: 1}, f.usage(t, q.Namespace()))
	b, _ := f.binding(t, "orders")
	assert.Equal(t, BindingReserved, b.State)
	assert.True(t, b.ReuseAfter.Equal(t0.Add(ReservationPeriod)))

	f.now = t0.Add(ReservationPeriod)
	assert.Zero(t, pass(t, c))
	assert.Equal(t, message.Usage{}, f.usage(t, q.Namespace()))
	stored, _ := f.record(t, q.QueueID)
	assert.Equal(t, StateDeleting, stored.State, "the record stays for finalization")
	assert.Empty(t, stored.Deletion.RetainedReason)
	b, _ = f.binding(t, "orders")
	assert.Equal(t, q.QueueID, b.QueueID, "the binding stays")
}

// A neighbouring queue and a queue recreated under the deleted name keep
// their messages, and the new queue's binding is not touched.
func TestCleanerPreservesNeighbourAndRecreatedQueue(t *testing.T) {
	f := newCleanupFixture(t)
	t0 := f.now
	neighbour, err := create(f.fixture, "orders-2", nil)
	require.NoError(t, err)
	npos := f.seed(t, neighbour.Namespace(), "neighbour")
	old, _ := f.deletingQueue(t, "orders")

	f.now = t0.Add(ReservationPeriod)
	fresh, err := create(f.fixture, "orders", nil)
	require.NoError(t, err)
	require.NotEqual(t, old.QueueID, fresh.QueueID)
	fpos := f.seed(t, fresh.Namespace(), "fresh")
	_, brev := f.binding(t, "orders")

	pass(t, f.cleaner(nil))
	assert.Equal(t, message.Usage{}, f.usage(t, old.Namespace()))
	f.requireIntact(t, neighbour.Namespace(), npos, "neighbour")
	f.requireIntact(t, fresh.Namespace(), fpos, "fresh")
	b, rev := f.binding(t, "orders")
	assert.Equal(t, fresh.QueueID, b.QueueID)
	assert.Equal(t, brev, rev, "the old record's cleanup never rebinds the name")
}

// A deleting record that does not prove its own deletion authorizes no
// purge: the bodies and state records it names all survive.
func TestCleanerRefusesAnUntrustedRecord(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, f *cleanupFixture, q Record){
		"other account": func(t *testing.T, f *cleanupFixture, q Record) {
			f.rewrite(t, q.QueueID, func(r *Record) { r.Account = "999988887777" })
		},
		"stale deletion generation": func(t *testing.T, f *cleanupFixture, q Record) {
			f.rewrite(t, q.QueueID, func(r *Record) { r.Generation++ })
		},
		"unsupported version": func(t *testing.T, f *cleanupFixture, q Record) {
			f.rewrite(t, q.QueueID, func(r *Record) { r.V = RecordVersion + 1 })
		},
		"listed under another queue id": func(t *testing.T, f *cleanupFixture, q Record) {
			r, _ := f.record(t, q.QueueID)
			enc, err := r.Encode()
			require.NoError(t, err)
			_, err = f.kv.Create(context.Background(), recordKey(acct, "q-forged"), enc)
			require.NoError(t, err)
			f.rewrite(t, q.QueueID, func(r *Record) { r.State, r.Deletion = StateActive, nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCleanupFixture(t)
			t0 := f.now
			q, pos := f.deletingQueue(t, "orders")
			damage(t, f, q)
			_, rev := f.record(t, q.QueueID)

			f.now = t0.Add(time.Hour)
			c := f.cleaner(nil)
			c.ErrorRetry = time.Second
			assert.Equal(t, time.Second, pass(t, c), "an untrusted record is retried, not cleaned")
			f.requireIntact(t, q.Namespace(), pos, "m-orders")
			_, after := f.record(t, q.QueueID)
			assert.Equal(t, rev, after, "an untrusted record is not written")
		})
	}
}

// failingPurger fails DeleteNamespace with err, or skips it when err is nil
// so the count stays non-zero.
type failingPurger struct {
	*sqsjs.Store

	err error
}

func (p failingPurger) DeleteNamespace(context.Context, message.Namespace) error { return p.err }

// A failure is recorded once as the retained reason; repeating it leaves the
// record's revision alone, so the watch does not wake the loop. A restarted
// cleaner takes the same path and finishes, clearing the reason.
func TestCleanerRetainsAFailureOnceAndFinishesAfterRestart(t *testing.T) {
	f := newCleanupFixture(t)
	t0 := f.now
	q, _ := f.deletingQueue(t, "orders")
	f.now = t0.Add(ReservationPeriod)
	_, before := f.record(t, q.QueueID)

	for _, tc := range []struct {
		purger Purger
		reason string
	}{
		{failingPurger{Store: f.msgs, err: errors.New("stream unavailable")}, RetainedStoreUnavailable},
		{failingPurger{Store: f.msgs}, RetainedCountNotZero},
	} {
		c := f.cleaner(tc.purger)
		pass(t, c)
		r, rev := f.record(t, q.QueueID)
		assert.Equal(t, tc.reason, r.Deletion.RetainedReason)
		assert.True(t, r.Deletion.LastCheck.Equal(f.now))
		assert.Greater(t, rev, before, "a changed reason is written")
		assert.Equal(t, r.Generation, r.Deletion.Generation, "the intent is kept")

		f.now = f.now.Add(time.Minute)
		pass(t, c)
		_, again := f.record(t, q.QueueID)
		assert.Equal(t, rev, again, "an unchanged reason is not rewritten")
		before = again
	}

	pass(t, f.cleaner(nil))
	r, _ := f.record(t, q.QueueID)
	assert.Equal(t, StateDeleting, r.State)
	assert.Empty(t, r.Deletion.RetainedReason)
	assert.Equal(t, message.Usage{}, f.usage(t, q.Namespace()))
}

// A write for the deleted queue's ID landing after zero was observed is
// removed by a later pass; the replacement queue and the record stay.
func TestCleanerRemovesALateWriteAfterZero(t *testing.T) {
	f := newCleanupFixture(t)
	t0 := f.now
	old, _ := f.deletingQueue(t, "orders")
	f.now = t0.Add(ReservationPeriod)
	fresh, err := create(f.fixture, "orders", nil)
	require.NoError(t, err)
	fpos := f.seed(t, fresh.Namespace(), "fresh")
	c := f.cleaner(nil)
	pass(t, c)
	require.Equal(t, message.Usage{}, f.usage(t, old.Namespace()))

	f.seed(t, old.Namespace(), "late")
	require.Equal(t, message.Usage{Messages: 1, States: 1}, f.usage(t, old.Namespace()))
	pass(t, c)
	assert.Equal(t, message.Usage{}, f.usage(t, old.Namespace()))
	f.requireIntact(t, fresh.Namespace(), fpos, "fresh")
	r, _ := f.record(t, old.QueueID)
	assert.Equal(t, StateDeleting, r.State)
}

// A queue listing that stalls past its bound cleans nothing; the same
// cleaner retries the listing and finishes on a later pass.
func TestCleanerRetriesAStalledDiscovery(t *testing.T) {
	f := newCleanupFixture(t)
	t0 := f.now
	q, _ := f.deletingQueue(t, "orders")
	f.now = t0.Add(ReservationPeriod)

	var listings atomic.Int32
	f.fault.mu.Lock()
	f.fault.stallKeys = 1
	f.fault.onKeys = func(string) ([]string, error, bool) {
		listings.Add(1)
		return nil, nil, false
	}
	f.fault.mu.Unlock()
	c := f.cleaner(nil)
	c.DiscoveryLimit, c.ErrorRetry, c.Resync = 50*time.Millisecond, 50*time.Millisecond, time.Hour

	_, err := c.Pass(context.Background())
	require.ErrorIs(t, err, ErrUnavailable, "a stalled listing fails the pass")
	assert.Equal(t, message.Usage{Messages: 1, States: 1}, f.usage(t, q.Namespace()))

	f.fault.mu.Lock()
	f.fault.stallKeys = 1
	f.fault.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(t, func() bool {
		u, err := f.msgs.Count(context.Background(), q.Namespace())
		return err == nil && u == message.Usage{}
	}, 10*time.Second, 20*time.Millisecond, "a later pass of the same loop cleans the queue")
	f.fault.mu.Lock()
	assert.Zero(t, f.fault.stallKeys, "the loop's first listing stalled too")
	f.fault.mu.Unlock()
	assert.Positive(t, listings.Load(), "the stalled listing was retried")
}

// blockingPurger holds DeleteNamespace until its context ends.
type blockingPurger struct {
	*sqsjs.Store

	entered chan struct{}
	once    sync.Once
}

func (p *blockingPurger) DeleteNamespace(ctx context.Context, _ message.Namespace) error {
	p.once.Do(func() { close(p.entered) })
	<-ctx.Done()
	return ctx.Err()
}

// Cancelling the loop cancels a pass in flight and returns.
func TestCleanerRunStopsOnCancel(t *testing.T) {
	f := newCleanupFixture(t)
	t0 := f.now
	f.deletingQueue(t, "orders")
	f.now = t0.Add(ReservationPeriod)
	p := &blockingPurger{Store: f.msgs, entered: make(chan struct{})}
	c := f.cleaner(p)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	select {
	case <-p.entered:
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("cleanup never reached the purge")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the loop did not return after cancellation")
	}
}
