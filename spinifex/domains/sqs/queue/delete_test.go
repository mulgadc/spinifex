package queue

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func markDeleting(f *fixture, name string) (Record, error) {
	return f.store.MarkDeleting(context.Background(), acct, region, name)
}

func TestMarkDeleting(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	q, err := f.store.Create(ctx, CreateRequest{Account: acct, Region: region, Name: "orders",
		Attributes: map[string]string{AttrDelaySeconds: "5"}, Tags: map[string]string{"env": "prod"}})
	require.NoError(t, err)
	be, err := f.kv.Get(ctx, bindingKey(acct, region, "orders"))
	require.NoError(t, err)
	f.now = f.now.Add(time.Minute)

	r, err := markDeleting(f, "orders")
	require.NoError(t, err)
	assert.Equal(t, StateDeleting, r.State)

	stored, _ := f.record(t, q.QueueID)
	assert.Equal(t, StateDeleting, stored.State)
	assert.Equal(t, uint64(2), stored.Generation)
	require.NotNil(t, stored.Deletion)
	assert.True(t, stored.Deletion.RequestedAt.Equal(f.now))
	assert.Equal(t, uint64(2), stored.Deletion.Generation)
	assert.Equal(t, q.Attributes, stored.Attributes)
	assert.Equal(t, q.Tags, stored.Tags)
	assert.True(t, stored.AttributesModifiedAt.Equal(q.AttributesModifiedAt))

	ae, err := f.kv.Get(ctx, bindingKey(acct, region, "orders"))
	require.NoError(t, err)
	assert.Equal(t, be.Revision(), ae.Revision(), "the binding is not changed by the intent")

	_, err = f.store.Resolve(ctx, acct, region, "orders")
	assert.ErrorIs(t, err, ErrQueueDoesNotExist, "publicly absent from the intent write")
	l, err := list(f, ListRequest{})
	require.NoError(t, err)
	assert.Empty(t, l.Queues)
	_, err = set(f, "orders", map[string]string{AttrDelaySeconds: "1"})
	assert.ErrorIs(t, err, ErrQueueDoesNotExist)
}

func TestMarkDeletingNotActive(t *testing.T) {
	f := newFixture(t)
	_, err := markDeleting(f, "missing")
	assert.ErrorIs(t, err, ErrQueueDoesNotExist)

	q, err := create(f, "orders", nil)
	require.NoError(t, err)
	_, err = markDeleting(f, "orders")
	require.NoError(t, err)
	_, before := f.record(t, q.QueueID)
	_, err = markDeleting(f, "orders")
	assert.NoError(t, err, "a repeat on a deleting queue succeeds")
	_, after := f.record(t, q.QueueID)
	assert.Equal(t, before, after)

	for name, change := range map[string]func(*Record){
		"unknown state":      func(r *Record) { r.State = "migrating" },
		"missing attributes": func(r *Record) { r.Attributes = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			q, err := create(f, "orders", nil)
			require.NoError(t, err)
			f.rewrite(t, q.QueueID, change)
			_, before := f.record(t, q.QueueID)
			_, err = markDeleting(f, "orders")
			assert.ErrorIs(t, err, ErrUnavailable)
			_, after := f.record(t, q.QueueID)
			assert.Equal(t, before, after)
		})
	}
}

// Of concurrent deletes exactly one writes the intent; the rest find it
// recorded and succeed.
func TestMarkDeletingConcurrent(t *testing.T) {
	f := newFixture(t)
	q, err := create(f, "orders", nil)
	require.NoError(t, err)
	const n = 5
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { _, errs[i] = markDeleting(f, "orders") })
	}
	wg.Wait()
	for _, err := range errs {
		assert.NoError(t, err)
	}
	stored, _ := f.record(t, q.QueueID)
	assert.Equal(t, uint64(2), stored.Generation)
	assert.Equal(t, uint64(2), stored.Deletion.Generation)
}

func TestMarkDeletingAppliedReplyLost(t *testing.T) {
	f := newFixture(t)
	q, err := create(f, "orders", nil)
	require.NoError(t, err)
	f.fault.onUpdate = func(key string, value []byte, rev uint64) (uint64, error, bool) {
		f.fault.onUpdate = nil
		_, err := f.fault.real.update(context.Background(), key, value, rev)
		require.NoError(t, err)
		return 0, errLostReply, true
	}
	r, err := markDeleting(f, "orders")
	require.NoError(t, err)
	assert.Equal(t, StateDeleting, r.State)
	stored, _ := f.record(t, q.QueueID)
	assert.Equal(t, uint64(2), stored.Generation)
}

func TestMarkDeletingUnknownOutcomeFailsClosed(t *testing.T) {
	cases := map[string]func(f *fixture){
		"record unmoved": func(*fixture) {},
		"re-read fails": func(f *fixture) {
			f.fault.onGet = func(string) ([]byte, uint64, error, bool) {
				f.fault.onGet = nil
				return nil, 0, errLostReply, true
			}
		},
	}
	for name, after := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			q, err := create(f, "orders", nil)
			require.NoError(t, err)
			sends := 0
			f.fault.onUpdate = func(string, []byte, uint64) (uint64, error, bool) {
				sends++
				after(f)
				return 0, errLostReply, true
			}
			_, err = markDeleting(f, "orders")
			assert.ErrorIs(t, err, ErrUnavailable)
			assert.Equal(t, 1, sends)
			stored, _ := f.record(t, q.QueueID)
			assert.Equal(t, StateActive, stored.State)

			f.fault.onUpdate = nil
			_, err = markDeleting(f, "orders")
			require.NoError(t, err)
			stored, _ = f.record(t, q.QueueID)
			assert.Equal(t, uint64(2), stored.Generation)
		})
	}
}

// DeleteQueue's intent alone reserves the name: a create is refused until
// the reservation period ends, then succeeds under a fresh queue ID while the
// deleting record remains for cleanup.
func TestDeleteQueueReservesTheNameUntilItsIntentLapses(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	old, err := create(f, "orders", nil)
	require.NoError(t, err)
	require.NoError(t, f.store.DeleteQueue(ctx, acct, region, "orders"))
	deletedAt := f.now

	f.now = deletedAt.Add(ReservationPeriod - time.Millisecond)
	_, err = create(f, "orders", nil)
	require.ErrorIs(t, err, ErrQueueDeletedRecently)

	f.now = deletedAt.Add(ReservationPeriod)
	fresh, err := create(f, "orders", nil)
	require.NoError(t, err)
	assert.NotEqual(t, old.QueueID, fresh.QueueID)
	got, err := f.store.Resolve(ctx, acct, region, "orders")
	require.NoError(t, err)
	assert.Equal(t, fresh.QueueID, got.QueueID)
	stored, _ := f.record(t, old.QueueID)
	assert.Equal(t, StateDeleting, stored.State, "the old record stays for its cleanup")
}

// A deletion whose reply was lost after cleanup had already reserved the name
// is settled from the pinned record, so the committed delete still succeeds.
func TestMarkDeletingReplyLostAfterTheNameWasReserved(t *testing.T) {
	f := newCleanupFixture(t)
	q, err := create(f.fixture, "orders", nil)
	require.NoError(t, err)
	f.fault.onUpdate = func(key string, value []byte, rev uint64) (uint64, error, bool) {
		f.fault.onUpdate = nil
		_, err := f.fault.real.update(context.Background(), key, value, rev)
		require.NoError(t, err)
		pass(t, f.cleaner(nil))
		b, _ := f.binding(t, "orders")
		require.Equal(t, BindingReserved, b.State, "cleanup reserved the name before the settle")
		return 0, errLostReply, true
	}
	r, err := markDeleting(f.fixture, "orders")
	require.NoError(t, err)
	assert.Equal(t, q.QueueID, r.QueueID)
	assert.Equal(t, StateDeleting, r.State)
	stored, _ := f.record(t, q.QueueID)
	assert.Equal(t, uint64(2), stored.Generation)
}

// A settle that cannot read the pinned record does not know the outcome.
func TestMarkDeletingReplyLostWithTheRecordGoneIsUnknown(t *testing.T) {
	f := newFixture(t)
	q, err := create(f, "orders", nil)
	require.NoError(t, err)
	f.fault.onUpdate = func(key string, value []byte, rev uint64) (uint64, error, bool) {
		f.fault.onUpdate = nil
		require.NoError(t, f.kv.Purge(context.Background(), recordKey(acct, q.QueueID)))
		return 0, errLostReply, true
	}
	_, err = markDeleting(f, "orders")
	assert.ErrorIs(t, err, ErrUnavailable)
	assert.NotErrorIs(t, err, ErrQueueDoesNotExist)
}

// A repeat DeleteQueue on a queue already deleting under its current intent
// returns that record without a write, before and after cleanup reserved the
// name; once the record is removed the queue is gone.
func TestMarkDeletingRepeatWritesNothing(t *testing.T) {
	f := newCleanupFixture(t)
	t0 := f.now
	q, _ := f.deletingQueue(t, "orders")
	before, rev := f.record(t, q.QueueID)
	c := f.cleaner(nil)

	same := func(t *testing.T) {
		t.Helper()
		got, err := markDeleting(f.fixture, "orders")
		require.NoError(t, err)
		assert.Equal(t, q.QueueID, got.QueueID)
		assert.Equal(t, StateDeleting, got.State)
		assert.Equal(t, before.Generation, got.Generation)
		assert.True(t, before.Deletion.RequestedAt.Equal(got.Deletion.RequestedAt))
		_, after := f.record(t, q.QueueID)
		assert.Equal(t, rev, after, "the repeat wrote nothing")
	}
	f.now = t0.Add(time.Second)
	t.Run("before the name is reserved", same)
	pass(t, c)
	b, _ := f.binding(t, "orders")
	require.Equal(t, BindingReserved, b.State)
	t.Run("after the name is reserved", same)

	f.now = t0.Add(ReservationPeriod)
	pass(t, c)
	f.requireRemoved(t, q.QueueID)
	_, err := markDeleting(f.fixture, "orders")
	assert.ErrorIs(t, err, ErrQueueDoesNotExist)
}

// A deletion the owner cannot later clean is refused before it is
// acknowledged, and nothing is written.
func TestMarkDeletingRefusesAnIntentCleanupWouldRefuse(t *testing.T) {
	t.Run("repeat on a deleting record with no request time", func(t *testing.T) {
		f := newFixture(t)
		q, err := create(f, "orders", nil)
		require.NoError(t, err)
		_, err = markDeleting(f, "orders")
		require.NoError(t, err)
		f.rewrite(t, q.QueueID, func(r *Record) { r.Deletion.RequestedAt = time.Time{} })
		_, before := f.record(t, q.QueueID)

		_, err = markDeleting(f, "orders")
		assert.ErrorIs(t, err, ErrUnavailable)
		_, after := f.record(t, q.QueueID)
		assert.Equal(t, before, after)
	})
	t.Run("first delete of a record from a newer schema", func(t *testing.T) {
		f := newFixture(t)
		q, err := create(f, "orders", nil)
		require.NoError(t, err)
		f.rewrite(t, q.QueueID, func(r *Record) { r.V = RecordVersion + 1 })
		_, before := f.record(t, q.QueueID)

		_, err = markDeleting(f, "orders")
		assert.ErrorIs(t, err, ErrUnavailable)
		r, after := f.record(t, q.QueueID)
		assert.Equal(t, before, after)
		assert.Equal(t, StateActive, r.State)
	})
}

// A finalized record leaves no earlier value behind in the key's history,
// even on a bucket that keeps more than one revision.
func TestFinalizedRecordLeavesNoValueInHistory(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	kv, err := f.js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "history_two", History: 2})
	require.NoError(t, err)
	ops := jsKV{js: f.js, kv: kv}
	rev, err := ops.create(ctx, "q.acct.id", []byte(`{"v":1}`))
	require.NoError(t, err)
	_, err = ops.update(ctx, "q.acct.id", []byte(`{"v":1,"n":2}`), rev)
	require.NoError(t, err)

	require.True(t, isConflict(ops.delete(ctx, "q.acct.id", rev)), "a stale revision conflicts")
	e, err := kv.Get(ctx, "q.acct.id")
	require.NoError(t, err)
	require.NoError(t, ops.delete(ctx, "q.acct.id", e.Revision()))

	hist, err := kv.History(ctx, "q.acct.id")
	if err != nil {
		require.ErrorIs(t, err, jetstream.ErrKeyNotFound)
		return
	}
	for _, h := range hist {
		assert.NotEqual(t, jetstream.KeyValuePut, h.Operation(), "revision %d still holds a record value", h.Revision())
	}
}
