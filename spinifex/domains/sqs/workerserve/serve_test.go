package workerserve

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/message"
	sqsjs "github.com/mulgadc/spinifex/spinifex/domains/sqs/message/jetstream"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/queue"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/relay"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
)

type postGateway struct {
	outcome string
	err     error
}

func (postGateway) PollWork(context.Context) ([]relay.Work, error) { return nil, nil }

func (g postGateway) CompleteWork(context.Context, string, []byte) (string, error) {
	return g.outcome, g.err
}

type claimingExec struct{ released []relay.Claim }

func (e *claimingExec) Execute(context.Context, relay.Work) ([]byte, []relay.Claim) {
	return []byte(`{"output":[]}`), []relay.Claim{{Account: "123456789012", Region: "ap-southeast-2", Queue: "orders", ReceiptHandle: "h"}}
}

func (e *claimingExec) Release(_ context.Context, c []relay.Claim) error {
	e.released = append(e.released, c...)
	return nil
}

// Claimed messages are released only when the gateway proves the caller
// left before the result arrived. A lost reply, an error or any other answer
// may have reached the caller, so those messages wait out their visibility.
func TestHandle_ReleasesOnlyWhenTheCallerProvablyLeft(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gw      postGateway
		release bool
	}{
		{"caller gone", postGateway{outcome: OutcomeCallerGone}, true},
		{"delivered", postGateway{outcome: OutcomeDelivered}, false},
		{"unknown", postGateway{outcome: "unknown"}, false},
		{"lost reply", postGateway{err: errors.New("connection reset")}, false},
		{"refused", postGateway{outcome: OutcomeCallerGone, err: errors.New("AccessDenied")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := &claimingExec{}
			cfg := Config{Gateway: tc.gw, Executor: exec}
			handle(context.Background(), cfg, relay.Work{ID: "w", Op: relay.OpReceiveMessage, Deadline: time.Now().Add(time.Second)}, func(string) {})
			if got := len(exec.released) > 0; got != tc.release {
				t.Fatalf("released = %v, want %v", got, tc.release)
			}
		})
	}
}

// The store records a fingerprint the key cannot be read from; a restart
// with the same key serves and any other key is refused.
func TestCheckReceiptKey_BindsTheFirstKeyByFingerprintOnly(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	key := bytes.Repeat([]byte{0x5a}, 32)
	if err := CheckReceiptKey(ctx, js, key); err != nil {
		t.Fatalf("first bind: %v", err)
	}
	kv, err := js.KeyValue(ctx, markerBucket)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := kv.Get(ctx, markerKey)
	if err != nil {
		t.Fatal(err)
	}
	if v := entry.Value(); bytes.Contains(v, key) || bytes.Contains(v, []byte(hex.EncodeToString(key))) {
		t.Fatal("marker holds the receipt key")
	}
	if err := CheckReceiptKey(ctx, js, key); err != nil {
		t.Fatalf("restart with the same key: %v", err)
	}
	if err := CheckReceiptKey(ctx, js, bytes.Repeat([]byte{0xa5}, 32)); !errors.Is(err, ErrReceiptKeyChanged) {
		t.Fatalf("changed key = %v; want ErrReceiptKeyChanged", err)
	}
}

type flakyGateway struct {
	mu       sync.Mutex
	failures int
	offered  bool
	posted   []string
}

func (g *flakyGateway) PollWork(ctx context.Context) ([]relay.Work, error) {
	g.mu.Lock()
	switch {
	case g.failures > 0:
		g.failures--
		g.mu.Unlock()
		return nil, errors.New("gateway unreachable")
	case !g.offered:
		g.offered = true
		g.mu.Unlock()
		return []relay.Work{{ID: "w1", Op: relay.OpListQueues, Deadline: time.Now().Add(time.Minute)}}, nil
	}
	g.mu.Unlock()
	<-ctx.Done()
	return nil, ctx.Err()
}

func (g *flakyGateway) CompleteWork(_ context.Context, id string, _ []byte) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.posted = append(g.posted, id)
	return OutcomeDelivered, nil
}

// Repeated poll failures are logged once and do not stop the loop: work the
// gateway offers after it recovers is still run and posted.
func TestServe_KeepsPollingThroughGatewayFailures(t *testing.T) {
	gw := &flakyGateway{failures: 3}
	var logs []string
	var mu sync.Mutex
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, Config{Gateway: gw, Executor: &claimingExec{}, Backoff: time.Millisecond, Log: func(s string) {
			mu.Lock()
			logs = append(logs, s)
			mu.Unlock()
		}})
	}()
	for {
		gw.mu.Lock()
		n := len(gw.posted)
		gw.mu.Unlock()
		if n > 0 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("work offered after recovery was never posted")
		}
		runtime.Gosched()
	}
	cancel()
	<-done
	if len(gw.posted) != 1 || gw.posted[0] != "w1" {
		t.Fatalf("posted %v; want w1 once", gw.posted)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logs) != 2 || !strings.HasPrefix(logs[0], "poll failed") {
		t.Fatalf("logs = %q; want one failure line and one recovery line", logs)
	}
}

// relayGateway hands a real relay's work to the serve loop in process.
type relayGateway struct{ r *relay.Relay }

func (g relayGateway) PollWork(ctx context.Context) ([]relay.Work, error) {
	pollCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	return g.r.Take(pollCtx, relay.Taker{InstanceID: "i-00000000000000001", Generation: 1, ClaimID: "c"}, 1, 1<<20), nil
}

func (relayGateway) CompleteWork(context.Context, string, []byte) (string, error) {
	return OutcomeDelivered, nil
}

// A worker that loses its store after polling stops polling, so the gateway
// stops counting it present once the poller window passes.
func TestRun_StopsPollingWhenTheStoreConnectionIsLost(t *testing.T) {
	srv, _, js := testutil.StartTestJetStream(t)
	r := &relay.Relay{PollerStale: 100 * time.Millisecond}
	var mu sync.Mutex
	var logs []string
	logf := func(s string) { mu.Lock(); logs = append(logs, s); mu.Unlock() }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, relayGateway{r: r}, js, bytes.Repeat([]byte{7}, 32), logf) }()
	t.Cleanup(func() { cancel(); <-done })

	waitFor(t, r.WorkerPresent, "worker polling")
	srv.Shutdown()
	waitFor(t, func() bool { return !r.WorkerPresent() }, "worker out of the poller window")
	time.Sleep(300 * time.Millisecond)
	if r.WorkerPresent() {
		t.Fatal("worker polled again with its store down")
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(strings.Join(logs, "\n"), "store connection down") {
		t.Fatalf("logs = %q; want the store outage reported", logs)
	}
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("no %s within 5s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// renewals waits until the cleanup lease has been rewritten n more times, so
// a lease TTL has passed several times over without a fixed sleep.
func renewals(t *testing.T, js jetstream.JetStream, n uint64) {
	t.Helper()
	bucket := kvstore.OpenSyncBucket(js)
	_, base, err := bucket.Load(context.Background(), cleanupLeaseKey)
	require.NoError(t, err)
	waitFor(t, func() bool {
		_, rev, err := bucket.Load(context.Background(), cleanupLeaseKey)
		return err == nil && rev >= base+n
	}, "lease renewals")
}

// joinWithin waits for wg, failing the test rather than hanging past d.
func joinWithin(t *testing.T, wg *sync.WaitGroup, d time.Duration) {
	t.Helper()
	joined := make(chan struct{})
	go func() {
		wg.Wait()
		close(joined)
	}()
	select {
	case <-joined:
	case <-time.After(d):
		t.Error("lead loops did not return")
	}
}

// Only the worker holding the cleanup lease runs cleanup; losing the lease
// cancels that worker's cleanup and another worker takes over.
func TestLead_OnlyTheHolderCleansAndLossStopsIt(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	ttl := 300 * time.Millisecond
	started := make(chan context.Context, 1)
	work := func(ctx context.Context) {
		select {
		case started <- ctx:
		default:
		}
		<-ctx.Done()
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, holder := range []string{"worker-a", "worker-b"} {
		lease := kvsync.NewLease(kvstore.OpenSyncBucket(js), cleanupLeaseKey, holder, ttl)
		wg.Go(func() { Lead(ctx, lease, work) })
	}
	t.Cleanup(func() {
		cancel()
		joinWithin(t, &wg, 10*time.Second)
	})

	var first context.Context
	select {
	case first = <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("no worker started cleanup")
	}
	renewals(t, js, 3)
	select {
	case <-started:
		t.Fatal("a second worker started cleanup while the lease was held")
	default:
	}

	steal := kvstore.OpenSyncBucket(js)
	_, rev, err := steal.Load(context.Background(), cleanupLeaseKey)
	require.NoError(t, err)
	_, err = steal.CompareAndSwap(context.Background(), cleanupLeaseKey, []byte(`{"holder":"intruder","generation":1}`), rev)
	require.NoError(t, err)
	select {
	case <-first.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("losing the lease did not cancel cleanup")
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("no worker took cleanup over after the loss")
	}
}

// completingGateway also posts each result back to the relay, so a caller
// gets its answer.
type completingGateway struct{ relayGateway }

func (g completingGateway) CompleteWork(_ context.Context, id string, body []byte) (string, error) {
	var res relay.Result
	if err := json.Unmarshal(body, &res); err != nil {
		return "", err
	}
	if _, err := g.r.Complete(relay.Taker{InstanceID: "i-00000000000000001", Generation: 1, ClaimID: "c"}, id, res); err != nil {
		return "", err
	}
	return OutcomeDelivered, nil
}

// heldPurger holds the cleaner's purge open until its context ends, and
// records whether it returned.
type heldPurger struct {
	queue.Purger

	entered  chan struct{}
	returned atomic.Bool
	once     sync.Once
}

func (p *heldPurger) DeleteNamespace(ctx context.Context, _ message.Namespace) error {
	p.once.Do(func() { close(p.entered) })
	<-ctx.Done()
	p.returned.Store(true)
	return ctx.Err()
}

// The worker serves requests while its cleanup is busy, and shutdown cancels
// the cleanup and waits for it before Run returns.
func TestRun_CleansBesideRequestsAndJoinsCleanupAtShutdown(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	key := bytes.Repeat([]byte{7}, 32)
	cfg := sqsjs.DefaultConfig(1)
	qs, err := queue.Open(ctx, js, cfg.MessageStreams, cfg.StateBuckets)
	require.NoError(t, err)
	qs.Now = func() time.Time { return time.Now().Add(-time.Hour) }
	_, err = qs.Create(ctx, queue.CreateRequest{Account: "123456789012", Region: "ap-southeast-2", Name: "gone"})
	require.NoError(t, err)
	_, err = qs.MarkDeleting(ctx, "123456789012", "ap-southeast-2", "gone")
	require.NoError(t, err)

	r := &relay.Relay{}
	p := &heldPurger{entered: make(chan struct{})}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = run(runCtx, completingGateway{relayGateway{r: r}}, js, key, nil, func(m queue.Purger) queue.Purger {
			p.Purger = m
			return p
		})
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})

	select {
	case <-p.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("cleanup never reached the purge")
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = r.Create(callCtx, queue.CreateRequest{Account: "123456789012", Region: "ap-southeast-2", Name: "kept"})
	require.NoError(t, err, "a request completes while cleanup is held open")
	assert.False(t, p.returned.Load())

	stop()
	select {
	case <-done:
		require.ErrorIs(t, runErr, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after shutdown")
	}
	assert.True(t, p.returned.Load(), "cleanup was cancelled and joined before Run returned")
}

// Verifies: ADR-0012:S3. A worker that cleans a deleted queue with the real
// message store leaves a live neighbour's bodies, state and record intact.
func TestRun_CleanupLeavesALiveNeighbourIntact(t *testing.T) {
	const acct, region = "123456789012", "ap-southeast-2"
	_, _, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	cfg := sqsjs.DefaultConfig(1)
	qs, err := queue.Open(ctx, js, cfg.MessageStreams, cfg.StateBuckets)
	require.NoError(t, err)
	ms, err := sqsjs.New(ctx, js, cfg)
	require.NoError(t, err)

	r := &relay.Relay{}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Run(runCtx, completingGateway{relayGateway{r: r}}, js, bytes.Repeat([]byte{7}, 32), nil)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
	waitFor(t, r.WorkerPresent, "worker polling")
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	seed := func(name string) queue.Record {
		rec, err := r.Create(callCtx, queue.CreateRequest{Account: acct, Region: region, Name: name})
		require.NoError(t, err)
		for _, body := range []string{name + "-1", name + "-2"} {
			_, err := r.Send(callCtx, message.SendInput{Account: acct, Region: region, Queue: name, Sender: "AIDAALICE", Body: []byte(body)})
			require.NoError(t, err)
		}
		got, err := r.Receive(callCtx, message.ReceiveInput{Account: acct, Region: region, Queue: name})
		require.NoError(t, err)
		require.Len(t, got, 1)
		return rec
	}
	gone, live := seed("gone"), seed("live")
	liveUsage, err := ms.Count(ctx, live.Namespace())
	require.NoError(t, err)
	require.Equal(t, message.Usage{Messages: 2, States: 1}, liveUsage)
	liveRecord := func() ([]byte, uint64) {
		kv, err := js.KeyValue(ctx, queue.Bucket)
		require.NoError(t, err)
		e, err := kv.Get(ctx, "q."+acct+"."+live.QueueID)
		require.NoError(t, err)
		return e.Value(), e.Revision()
	}
	recBefore, revBefore := liveRecord()

	// The deletion is dated an hour ago, so its reservation has passed.
	qs.Now = func() time.Time { return time.Now().Add(-time.Hour) }
	_, err = qs.MarkDeleting(ctx, acct, region, "gone")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		kv, err := js.KeyValue(ctx, queue.Bucket)
		if err != nil {
			return false
		}
		_, err = kv.Get(ctx, "q."+acct+"."+gone.QueueID)
		return errors.Is(err, jetstream.ErrKeyNotFound)
	}, 20*time.Second, 20*time.Millisecond, "the worker removed the deleted queue's record")

	goneUsage, err := ms.Count(ctx, gone.Namespace())
	require.NoError(t, err)
	assert.Equal(t, message.Usage{}, goneUsage)
	after, err := ms.Count(ctx, live.Namespace())
	require.NoError(t, err)
	assert.Equal(t, liveUsage, after, "the live queue keeps its bodies and state")
	recAfter, revAfter := liveRecord()
	assert.Equal(t, recBefore, recAfter)
	assert.Equal(t, revBefore, revAfter)
	got, err := r.Receive(callCtx, message.ReceiveInput{Account: acct, Region: region, Queue: "live"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "live-2", string(got[0].Body), "the live queue's other message is still receivable")
}

// On shutdown the holder's cleanup is joined before its lease is released: a
// second worker does not start cleaning while an attempt that ignores the
// cancellation is still running, even past the lease TTL.
func TestLead_ShutdownJoinsCleanupBeforeReleasingTheLease(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	ttl := 300 * time.Millisecond
	ctxA, stopA := context.WithCancel(context.Background())
	ctxB, stopB := context.WithCancel(context.Background())
	var returnedA atomic.Bool
	startedA := make(chan struct{})
	release := make(chan struct{})
	releaseA := sync.OnceFunc(func() { close(release) })
	startedB := make(chan bool, 1)
	var wg sync.WaitGroup
	t.Cleanup(func() {
		stopA()
		stopB()
		releaseA()
		joinWithin(t, &wg, 10*time.Second)
	})

	leaseA := kvsync.NewLease(kvstore.OpenSyncBucket(js), cleanupLeaseKey, "worker-a", ttl)
	wg.Go(func() {
		Lead(ctxA, leaseA, func(ctx context.Context) {
			close(startedA)
			<-ctx.Done()
			<-release
			returnedA.Store(true)
		})
	})
	select {
	case <-startedA:
	case <-time.After(10 * time.Second):
		t.Fatal("worker A never started cleanup")
	}
	leaseB := kvsync.NewLease(kvstore.OpenSyncBucket(js), cleanupLeaseKey, "worker-b", ttl)
	wg.Go(func() {
		Lead(ctxB, leaseB, func(ctx context.Context) {
			startedB <- returnedA.Load()
			<-ctx.Done()
		})
	})

	stopA()
	renewals(t, js, 4)
	select {
	case <-startedB:
		t.Fatal("worker B started while A's attempt was still running")
	default:
	}
	releaseA()
	select {
	case afterA := <-startedB:
		assert.True(t, afterA, "B starts only after A's cleanup returned")
	case <-time.After(10 * time.Second):
		t.Fatal("worker B never took over")
	}
}
