package relay_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/message"
	sqsjs "github.com/mulgadc/spinifex/spinifex/domains/sqs/message/jetstream"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/queue"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/relay"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/workerserve"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
)

const endpoint = "https://sqs.example:9999"

// execFunc answers one piece of work as a worker would.
type execFunc func(ctx context.Context, w relay.Work) relay.Result

func ownersOn(t *testing.T, js jetstream.JetStream) relay.Owners {
	t.Helper()
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	owners, err := workerserve.OpenOwners(context.Background(), js, key)
	require.NoError(t, err)
	return owners
}

func execute(owners relay.Owners) execFunc {
	return func(ctx context.Context, w relay.Work) relay.Result {
		body, _ := owners.Execute(ctx, w)
		var res relay.Result
		if err := json.Unmarshal(body, &res); err != nil {
			panic(err)
		}
		return res
	}
}

// runWorker polls r as one worker, posting what exec answers.
func runWorker(t *testing.T, r *relay.Relay, exec execFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	polled, done := context.WithCancel(ctx)
	done()
	r.Take(polled, taker, 1, 1)
	go func() {
		for ctx.Err() == nil {
			for _, w := range r.Take(ctx, taker, 10, 10<<20) {
				_, _ = r.Complete(taker, w.ID, exec(ctx, w))
			}
		}
	}()
}

func storedRecord(t *testing.T, js jetstream.JetStream, queueID string) queue.Record {
	t.Helper()
	ctx := context.Background()
	kv, err := js.KeyValue(ctx, queue.Bucket)
	require.NoError(t, err)
	e, err := kv.Get(ctx, "q."+acct+"."+queueID)
	require.NoError(t, err)
	rec, err := queue.DecodeRecord(e.Value())
	require.NoError(t, err)
	return rec
}

// dispatchDelete sends DeleteQueue through the public adapter over r.
func dispatchDelete(ctx context.Context, t *testing.T, r *relay.Relay, name string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	reg := awsapi.NewRegistration(awsapi.Deps{
		Queues: r, Messages: r, Receives: r, Deletes: r, Visibility: r, Endpoint: endpoint,
	})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(`{"QueueUrl":"`+endpoint+"/"+acct+"/"+name+`"}`))
	req.Header.Set("X-Amz-Target", awsapi.TargetPrefix+awsapi.OpDeleteQueue)
	w := httptest.NewRecorder()
	err := reg.Dispatch(w, dispatch.Invocation{
		Request: req, AccountID: acct, Region: region, Service: awsapi.ServiceName,
		Authorize: func(string, string, []string, iampolicy.ConditionKeys) error { return nil },
		Actor:     func() (dispatch.Actor, error) { return dispatch.Actor{UserID: "AIDAALICE"}, nil },
	})
	return w, err
}

// apiSubjects records every JetStream API request the worker's connection
// makes until stop, which fences on a sentinel sent over that connection.
func apiSubjects(t *testing.T, url string, worker *nats.Conn) (stop func() []string) {
	t.Helper()
	nc, err := nats.Connect(url)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	const sentinel = "test.delete-queue.sentinel"
	msgs := make(chan *nats.Msg, 1<<12)
	_, err = nc.ChanSubscribe("$JS.API.>", msgs)
	require.NoError(t, err)
	_, err = nc.ChanSubscribe(sentinel, msgs)
	require.NoError(t, err)
	require.NoError(t, nc.Flush())
	return func() []string {
		require.NoError(t, worker.Publish(sentinel, nil))
		require.NoError(t, worker.Flush())
		var subjects []string
		for {
			select {
			case m := <-msgs:
				if m.Subject == sentinel {
					return subjects
				}
				subjects = append(subjects, m.Subject)
			case <-time.After(10 * time.Second):
				t.Fatal("sentinel never arrived")
			}
		}
	}
}

// TestS8_DeleteQueueAnswersAtDurableIntent: DeleteQueue answers once its
// intent is durable, without touching a message stream or state bucket, so
// the queue's backlog is still stored when the caller has its 200.
// Verifies: ADR-0003:S8.
func TestS8_DeleteQueueAnswersAtDurableIntent(t *testing.T) {
	srv, nc, js := testutil.StartTestJetStream(t)
	r := &relay.Relay{}
	runWorker(t, r, execute(ownersOn(t, js)))
	ctx := callCtx(t)
	rec, err := r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
	require.NoError(t, err)
	for range 3 {
		_, err := r.Send(ctx, message.SendInput{Account: acct, Region: region, Queue: "orders", Sender: "AIDAALICE", Body: []byte("m")})
		require.NoError(t, err)
	}

	stop := apiSubjects(t, srv.ClientURL(), nc)
	w, err := dispatchDelete(ctx, t, r, "orders")
	subjects := stop()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/x-amz-json-1.0", w.Header().Get("Content-Type"))
	assert.Zero(t, w.Body.Len(), "the response has no elements, so no body")

	// Only the queue bucket's own stream may be named; any other API request
	// before the reply, listings and consumers included, fails the test.
	var queueBucket int
	for _, s := range subjects {
		if slices.Contains(strings.Split(s, "."), "KV_"+queue.Bucket) {
			queueBucket++
			continue
		}
		assert.Fail(t, "DeleteQueue made a JetStream API request outside the queue bucket", s)
	}
	assert.Positive(t, queueBucket, "the recorder saw the intent's queue-bucket requests")

	stored := storedRecord(t, js, rec.QueueID)
	assert.Equal(t, queue.StateDeleting, stored.State)
	require.NotNil(t, stored.Deletion)
	store, err := sqsjs.New(ctx, js, sqsjs.DefaultConfig(1))
	require.NoError(t, err)
	usage, err := store.Count(ctx, rec.Namespace())
	require.NoError(t, err)
	assert.Equal(t, uint64(3), usage.Messages, "the backlog is left for background cleanup")
}

// lossyJS hands the queue owner a bucket whose next update applies but
// loses its reply, as a timed-out acknowledgement does.
type lossyJS struct {
	jetstream.JetStream

	lose *atomic.Bool
	// onLose, when set, runs after the update applied and before its reply
	// is reported lost.
	onLose func()
}

type lossyKV struct {
	jetstream.KeyValue

	lose   *atomic.Bool
	onLose func()
}

var errLostReply = errors.New("reply lost")

func (j lossyJS) KeyValue(ctx context.Context, bucket string) (jetstream.KeyValue, error) {
	kv, err := j.JetStream.KeyValue(ctx, bucket)
	if err != nil {
		return nil, err
	}
	return lossyKV{KeyValue: kv, lose: j.lose, onLose: j.onLose}, nil
}

func (j lossyJS) CreateKeyValue(ctx context.Context, cfg jetstream.KeyValueConfig) (jetstream.KeyValue, error) {
	kv, err := j.JetStream.CreateKeyValue(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return lossyKV{KeyValue: kv, lose: j.lose, onLose: j.onLose}, nil
}

func (k lossyKV) Update(ctx context.Context, key string, value []byte, rev uint64) (uint64, error) {
	got, err := k.KeyValue.Update(ctx, key, value, rev)
	if err == nil && k.lose.CompareAndSwap(true, false) {
		if k.onLose != nil {
			k.onLose()
		}
		return 0, errLostReply
	}
	return got, err
}

// A deletion whose store reply was lost but which applied is settled by the
// owner and acknowledged through the relay as a success.
func TestDeleteQueue_SettledLostStoreReplySucceeds(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	lose := &atomic.Bool{}
	r := &relay.Relay{}
	runWorker(t, r, execute(ownersOn(t, lossyJS{JetStream: js, lose: lose})))
	ctx := callCtx(t)
	rec, err := r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
	require.NoError(t, err)

	lose.Store(true)
	require.NoError(t, r.DeleteQueue(ctx, acct, region, "orders"))
	assert.False(t, lose.Load(), "the intent's write lost its reply")
	assert.Equal(t, queue.StateDeleting, storedRecord(t, js, rec.QueueID).State)
	_, err = r.Resolve(ctx, acct, region, "orders")
	assert.ErrorIs(t, err, queue.ErrQueueDoesNotExist)
}

// The intent's reply is lost and a cleaner pass reserves the name before the
// owner settles: settling reads the pinned record, not the name, so the
// caller still gets 200 and the record stays deleting.
func TestDeleteQueue_SettledAfterCleanupReservedTheName(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	ctx := callCtx(t)
	lose := &atomic.Bool{}
	var ran atomic.Bool
	var passErr atomic.Pointer[error]
	hook := func() {
		err := cleanerPass(ctx, js)
		passErr.Store(&err)
		ran.Store(true)
	}
	r := &relay.Relay{}
	runWorker(t, r, execute(ownersOn(t, lossyJS{JetStream: js, lose: lose, onLose: hook})))
	rec, err := r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
	require.NoError(t, err)

	lose.Store(true)
	w, err := dispatchDelete(ctx, t, r, "orders")
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, w.Code)
	require.True(t, ran.Load(), "the cleaner pass ran inside the lost reply")
	assert.NoError(t, *passErr.Load())
	assert.Equal(t, queue.StateDeleting, storedRecord(t, js, rec.QueueID).State)
	_, err = r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
	assert.ErrorIs(t, err, queue.ErrQueueDeletedRecently, "the name is reserved")
}

// cleanerPass runs one real cleanup pass over js, which reserves the name of
// every deleting queue and purges none inside the reservation.
func cleanerPass(ctx context.Context, js jetstream.JetStream) error {
	qs, err := queue.Open(ctx, js, 1, 1)
	if err != nil {
		return err
	}
	msgs, err := sqsjs.New(ctx, js, sqsjs.DefaultConfig(1))
	if err != nil {
		return err
	}
	_, err = (&queue.Cleaner{Queues: qs, Messages: msgs}).Pass(ctx)
	return err
}

// A caller that retries DeleteQueue gets 200 whether the first call's reply
// was lost, a second call raced it, or cleanup has reserved the name since.
func TestDeleteQueue_RepeatAnswersOK(t *testing.T) {
	t.Run("retry after a lost relay reply", func(t *testing.T) {
		_, _, js := testutil.StartTestJetStream(t)
		run := execute(ownersOn(t, js))
		var first atomic.Bool
		first.Store(true)
		committed := make(chan struct{}, 1)
		gone := make(chan struct{})
		t.Cleanup(func() { close(gone) })
		r := &relay.Relay{}
		runWorker(t, r, func(ctx context.Context, w relay.Work) relay.Result {
			res := run(ctx, w)
			if w.Op == relay.OpDeleteQueue && first.CompareAndSwap(true, false) {
				committed <- struct{}{}
				<-gone
			}
			return res
		})
		runWorker(t, r, run) // answers the retry while the first worker is held
		ctx := callCtx(t)
		_, err := r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
		require.NoError(t, err)

		callerCtx, leave := context.WithCancel(ctx)
		defer leave()
		replied := make(chan error, 1)
		go func() {
			_, err := dispatchDelete(callerCtx, t, r, "orders")
			replied <- err
		}()
		select {
		case <-committed:
		case <-time.After(10 * time.Second):
			t.Fatal("the worker never executed DeleteQueue")
		}
		leave()
		assert.Equal(t, awserrors.ErrorServiceUnavailableException, errorCode(t, <-replied))

		w, err := dispatchDelete(ctx, t, r, "orders")
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("two concurrent calls", func(t *testing.T) {
		_, _, js := testutil.StartTestJetStream(t)
		r := &relay.Relay{}
		run := execute(ownersOn(t, js))
		runWorker(t, r, run)
		runWorker(t, r, run)
		ctx := callCtx(t)
		_, err := r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
		require.NoError(t, err)

		codes := make([]int, 2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w, err := dispatchDelete(ctx, t, r, "orders")
				errs[i] = err
				if w != nil {
					codes[i] = w.Code
				}
			}()
		}
		wg.Wait()
		for i := range codes {
			assert.NoError(t, errs[i])
			assert.Equal(t, http.StatusOK, codes[i])
		}
	})

	t.Run("after cleanup reserved the name", func(t *testing.T) {
		_, _, js := testutil.StartTestJetStream(t)
		r := &relay.Relay{}
		runWorker(t, r, execute(ownersOn(t, js)))
		ctx := callCtx(t)
		rec, err := r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
		require.NoError(t, err)
		w, err := dispatchDelete(ctx, t, r, "orders")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, w.Code)
		before := storedRecord(t, js, rec.QueueID)
		require.NoError(t, cleanerPass(ctx, js))

		w, err = dispatchDelete(ctx, t, r, "orders")
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, w.Code)
		after := storedRecord(t, js, rec.QueueID)
		assert.Equal(t, before.Generation, after.Generation)
		assert.True(t, before.Deletion.RequestedAt.Equal(after.Deletion.RequestedAt))
	})
}

// A worker that commits the intent but whose completion misses the caller
// leaves a retryable unavailable at the gateway and the deleting record in
// place for cleanup.
func TestDeleteQueue_LostCompletionIsRetryableAndKeepsTheIntent(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	run := execute(ownersOn(t, js))
	committed := make(chan relay.Result, 1)
	gone := make(chan struct{})
	t.Cleanup(func() { close(gone) })
	r := &relay.Relay{}
	runWorker(t, r, func(ctx context.Context, w relay.Work) relay.Result {
		res := run(ctx, w)
		if w.Op == relay.OpDeleteQueue {
			committed <- res
			<-gone
		}
		return res
	})
	ctx := callCtx(t)
	rec, err := r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
	require.NoError(t, err)

	type reply struct {
		w   *httptest.ResponseRecorder
		err error
	}
	callerCtx, leave := context.WithCancel(ctx)
	defer leave()
	replied := make(chan reply, 1)
	go func() {
		w, err := dispatchDelete(callerCtx, t, r, "orders")
		replied <- reply{w, err}
	}()

	select {
	case res := <-committed:
		require.Nil(t, res.Error, "the worker committed the intent")
	case <-time.After(10 * time.Second):
		t.Fatal("the worker never executed DeleteQueue")
	}
	stored := storedRecord(t, js, rec.QueueID)
	require.Equal(t, queue.StateDeleting, stored.State, "the intent is durable before the caller leaves")
	require.NotNil(t, stored.Deletion)

	leave()
	var got reply
	select {
	case got = <-replied:
	case <-time.After(10 * time.Second):
		t.Fatal("the caller did not return after leaving")
	}
	assert.Equal(t, awserrors.ErrorServiceUnavailableException, errorCode(t, got.err))
	assert.Zero(t, got.w.Body.Len())
	assert.Equal(t, queue.StateDeleting, storedRecord(t, js, rec.QueueID).State)
}

// An older worker has no DeleteQueue case: its dispatch answers a fault and
// changes nothing. The caller gets a retryable unavailable, and the queue
// and every other operation keep working through that worker.
func TestDeleteQueue_OlderWorkerRefusalIsRetryable(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	run := execute(ownersOn(t, js))
	var refused atomic.Pointer[relay.Result]
	r := &relay.Relay{}
	runWorker(t, r, func(ctx context.Context, w relay.Work) relay.Result {
		if w.Op != relay.OpDeleteQueue {
			return run(ctx, w)
		}
		w.Op = "OperationThisWorkerLacks"
		res := run(ctx, w)
		refused.Store(&res)
		return res
	})
	ctx := callCtx(t)
	rec, err := r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
	require.NoError(t, err)

	_, err = dispatchDelete(ctx, t, r, "orders")
	assert.Equal(t, awserrors.ErrorServiceUnavailableException, errorCode(t, err))
	res := refused.Load()
	require.NotNil(t, res)
	require.NotNil(t, res.Error)
	assert.Equal(t, "fault", res.Error.Kind)
	assert.Nil(t, res.Output)

	got, err := r.Resolve(ctx, acct, region, "orders")
	require.NoError(t, err)
	assert.Equal(t, rec.QueueID, got.QueueID)
	assert.Equal(t, queue.StateActive, storedRecord(t, js, rec.QueueID).State)
	_, err = r.Send(ctx, message.SendInput{Account: acct, Region: region, Queue: "orders", Sender: "AIDAALICE", Body: []byte("m")})
	require.NoError(t, err)
}

func errorCode(t *testing.T, err error) string {
	t.Helper()
	require.Error(t, err)
	c, ok := awserrors.ResolveErrorCode(err)
	require.True(t, ok, "unresolved error %v", err)
	return c
}

// Through the public adapter: a deleted queue is absent at once and its name is
// refused for 60 seconds; cleanup then removes the record and messages, and the
// queue created next under that name is a new queue that cleanup keeps.
func TestDeleteQueue_CleanupRemovesTheRecordAndFreesTheName(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	ctx := callCtx(t)
	owners := ownersOn(t, js)
	qs := owners.Queues.(*queue.Store)
	t0 := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	var offset atomic.Int64
	qs.Now = func() time.Time { return t0.Add(time.Duration(offset.Load())) }
	r := &relay.Relay{}
	runWorker(t, r, execute(owners))
	msgs, err := sqsjs.New(ctx, js, sqsjs.DefaultConfig(1))
	require.NoError(t, err)
	cleaner := &queue.Cleaner{Queues: qs, Messages: msgs}
	count := func(rec queue.Record) message.Usage {
		u, err := msgs.Count(ctx, rec.Namespace())
		require.NoError(t, err)
		return u
	}
	send := func(name string) {
		_, err := r.Send(ctx, message.SendInput{Account: acct, Region: region, Queue: name, Sender: "AIDAALICE", Body: []byte("m")})
		require.NoError(t, err)
	}

	old, err := r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
	require.NoError(t, err)
	send("orders")
	w, err := dispatchDelete(ctx, t, r, "orders")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, w.Code)
	_, err = r.Resolve(ctx, acct, region, "orders")
	require.ErrorIs(t, err, queue.ErrQueueDoesNotExist, "absent at once")

	offset.Store(int64(queue.ReservationPeriod - time.Millisecond))
	_, err = cleaner.Pass(ctx)
	require.NoError(t, err)
	_, err = r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
	require.ErrorIs(t, err, queue.ErrQueueDeletedRecently)
	assert.Equal(t, message.Usage{Messages: 1}, count(old), "nothing is purged before 60 seconds")

	offset.Store(int64(queue.ReservationPeriod))
	_, err = cleaner.Pass(ctx)
	require.NoError(t, err)
	assert.Equal(t, message.Usage{}, count(old))
	kv, err := js.KeyValue(ctx, queue.Bucket)
	require.NoError(t, err)
	_, err = kv.Get(ctx, "q."+acct+"."+old.QueueID)
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound, "the record is removed")

	fresh, err := r.Create(ctx, queue.CreateRequest{Account: acct, Region: region, Name: "orders"})
	require.NoError(t, err)
	assert.NotEqual(t, old.QueueID, fresh.QueueID)
	send("orders")
	_, err = cleaner.Pass(ctx)
	require.NoError(t, err)
	assert.Equal(t, message.Usage{Messages: 1}, count(fresh))
	got, err := r.Resolve(ctx, acct, region, "orders")
	require.NoError(t, err)
	assert.Equal(t, fresh.QueueID, got.QueueID)
}
