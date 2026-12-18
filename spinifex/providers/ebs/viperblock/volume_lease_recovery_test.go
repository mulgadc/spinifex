package viperblock

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	natsrole "github.com/mulgadc/spinifex/spinifex/runtime/roles/nats"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stallingKV is a lease store whose leader stalls and then recovers. The first
// Update has already used its whole timeout when it returns. Later Updates wait
// until the store recovers and are then applied, as a request held by a
// stalled leader is.
type stallingKV struct {
	jetstream.KeyValue

	recovered chan struct{}

	mu    sync.Mutex
	calls int
}

func (k *stallingKV) attempts() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.calls
}

func (k *stallingKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	k.mu.Lock()
	k.calls++
	first := k.calls == 1
	k.mu.Unlock()
	if first {
		return 0, context.DeadlineExceeded
	}
	select {
	case <-k.recovered:
		return k.KeyValue.Update(ctx, key, value, last)
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// TestVolumeLease_AStoreThatRecoversBeforeTheDeadlineKeepsTheLease is the
// 2026-12-05 surrender that came 0.6 s after the store recovered. The running
// loop's renewal fails 3 s before the validity deadline, the next check is
// not due before it, and the store comes back 0.6 s before it.
func TestVolumeLease_AStoreThatRecoversBeforeTheDeadlineKeepsTheLease(t *testing.T) {
	t.Parallel()

	_, natsURL := setupEmbeddedNATS(t)
	leases := newTestLeases(t, natsURL, "node-a")
	lost := make(chan leaseLossKind, 1)
	leases.onLost = func(_ context.Context, _ string, kind leaseLossKind) { lost <- kind }

	lease, err := leases.acquire(t.Context(), "vol-recoversbeforedeadline")
	require.NoError(t, err)
	stopRenewals(lease)

	kv := &stallingKV{KeyValue: leases.kv, recovered: make(chan struct{})}
	leases.kv = kv
	// No check comes due in the test, so only a retry after the failure can renew.
	leases.checkEvery = time.Hour

	// 3 s of validity left and a renewal due, which the loop sends and the store fails.
	const left = 3 * time.Second
	lease.mu.Lock()
	lease.confirmed = time.Now().Add(-volumeLeaseValidity + left)
	was := lease.confirmed
	lease.done = make(chan struct{})
	lease.mu.Unlock()
	go lease.renewLoop(t.Context())
	t.Cleanup(func() { stopRenewals(lease) })

	select {
	case kind := <-lost:
		t.Fatalf("the lease was surrendered (%v) before the store recovered", kind)
	case <-time.After(left - 600*time.Millisecond):
	}
	require.GreaterOrEqual(t, kv.attempts(), 2, "the loop did not try again after its renewal failed")
	close(kv.recovered)

	select {
	case kind := <-lost:
		t.Fatalf("the store recovered before the deadline and the lease was surrendered anyway (%v)", kind)
	case <-time.After(600*time.Millisecond + time.Second):
	}
	assert.False(t, lease.expiredLocally(), "the lease is past its deadline with a store that answers")
	assert.True(t, lease.lastConfirmed().After(was), "no renewal reached the recovered store before the deadline")
}

// TestVolumeLease_NoRenewalIsSentAfterTheLeaseLapsed: a write sent after the
// deadline would restart the entry's TTL and hold off the next opener.
func TestVolumeLease_NoRenewalIsSentAfterTheLeaseLapsed(t *testing.T) {
	t.Parallel()

	_, natsURL := setupEmbeddedNATS(t)
	leases := newTestLeases(t, natsURL, "node-a")
	lost := make(chan leaseLossKind, 1)
	leases.onLost = func(_ context.Context, _ string, kind leaseLossKind) { lost <- kind }

	lease, err := leases.acquire(t.Context(), "vol-nolaterenewal")
	require.NoError(t, err)
	stopRenewals(lease)
	kv := &refusingKV{KeyValue: leases.kv}
	leases.kv = kv

	lease.mu.Lock()
	lease.confirmed = time.Now().Add(-volumeLeaseValidity - time.Second)
	lease.mu.Unlock()
	assert.False(t, lease.renew(t.Context()))
	assert.Zero(t, kv.attempts(), "a renewal was sent for a lapsed lease")
	select {
	case kind := <-lost:
		assert.Equal(t, leaseLostStalled, kind)
	case <-time.After(5 * time.Second):
		t.Fatal("a lapsed lease found by a renewal was not given up")
	}
}

// refusingKV refuses every update at once, as a client whose NATS server is
// restarting is refused, and counts the attempts.
type refusingKV struct {
	jetstream.KeyValue

	mu    sync.Mutex
	calls int
}

func (k *refusingKV) Update(context.Context, string, []byte, uint64) (uint64, error) {
	k.mu.Lock()
	k.calls++
	k.mu.Unlock()
	return 0, nats.ErrNoResponders
}

func (k *refusingKV) attempts() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.calls
}

// TestVolumeLease_AStoreThatRefusesAtOnceIsNotRetriedInATightLoop: a failed
// renewal is retried before the next check, but no sooner than the floor.
func TestVolumeLease_AStoreThatRefusesAtOnceIsNotRetriedInATightLoop(t *testing.T) {
	t.Parallel()

	_, natsURL := setupEmbeddedNATS(t)
	leases := newTestLeases(t, natsURL, "node-a")
	leases.checkEvery = 10 * time.Millisecond

	lease, err := leases.acquire(t.Context(), "vol-refusesatonce")
	require.NoError(t, err)
	stopRenewals(lease)

	kv := &refusingKV{KeyValue: leases.kv}
	leases.kv = kv
	lease.mu.Lock()
	lease.confirmed = time.Now().Add(-volumeLeaseRenewInterval)
	lease.done = make(chan struct{})
	lease.mu.Unlock()
	start := time.Now()
	go lease.renewLoop(t.Context())
	t.Cleanup(func() { stopRenewals(lease) })

	require.Eventually(t, func() bool { return kv.attempts() >= 3 }, 10*time.Second, 10*time.Millisecond,
		"a renewal the store refused was not retried")
	assert.GreaterOrEqual(t, time.Since(start), 2*volumeLeaseRetryFloor,
		"three attempts came sooner than the floor allows")
}

// TestVolumeLease_TheNATSRoleGuardsThisBucket: the NATS role steps a stalled
// leader down for the bucket named here, so the two names must stay one.
func TestVolumeLease_TheNATSRoleGuardsThisBucket(t *testing.T) {
	t.Parallel()
	assert.Equal(t, volumeLeaseBucket, natsrole.LeaderStallBucket)
}

// TestVolumeLease_ReadsComeFromTheStreamLeader: a lease read gives what
// KeyValue.Get gives, without a direct get that the local replica answers.
func TestVolumeLease_ReadsComeFromTheStreamLeader(t *testing.T) {
	t.Parallel()

	_, natsURL := setupEmbeddedNATS(t)
	leases := newTestLeases(t, natsURL, "node-a")
	read, ok := leases.kv.(*leaderReadKV)
	require.True(t, ok, "the lease store does not read through the stream leader")

	// A watcher on the two read subjects sees which one the lease read used.
	watch, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(watch.Close)
	seen := make(chan string, 8)
	for _, subj := range []string{leaseMsgGetSubject, "$JS.API.DIRECT.GET.KV_" + volumeLeaseBucket + ".>"} {
		_, err := watch.Subscribe(subj, func(m *nats.Msg) { seen <- m.Subject })
		require.NoError(t, err)
	}
	require.NoError(t, watch.Flush())

	rev, err := read.Put(t.Context(), "vol-leaderread", []byte("one"))
	require.NoError(t, err)
	got, err := read.Get(t.Context(), "vol-leaderread")
	require.NoError(t, err)
	require.NoError(t, watch.Flush())
	select {
	case subj := <-seen:
		assert.Equal(t, leaseMsgGetSubject, subj, "the lease read was a direct get")
	case <-time.After(5 * time.Second):
		t.Fatal("the lease read sent no STREAM.MSG.GET")
	}
	for len(seen) > 0 {
		<-seen
	}
	direct, err := read.KeyValue.Get(t.Context(), "vol-leaderread")
	require.NoError(t, err)
	assert.Equal(t, direct.Value(), got.Value())
	assert.Equal(t, rev, got.Revision())
	assert.Equal(t, direct.Revision(), got.Revision())

	require.NoError(t, read.Delete(t.Context(), "vol-leaderread"))
	_, err = read.Get(t.Context(), "vol-leaderread")
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound, "a deleted lease read as present")
	_, err = read.Get(t.Context(), "vol-neverwritten")
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound)

	// Create, as acquire uses it: over a delete marker, then over a live entry.
	for len(seen) > 0 {
		<-seen
	}
	_, err = read.Create(t.Context(), "vol-leaderread", []byte("two"))
	require.NoError(t, err, "a create over a delete marker was refused")
	_, err = read.Create(t.Context(), "vol-leaderread", []byte("three"))
	require.ErrorIs(t, err, jetstream.ErrKeyExists, "a create over a live lease was not refused as held")
	// Each refused first write is followed by one read of the last record.
	for range 2 {
		select {
		case subj := <-seen:
			assert.Equal(t, leaseMsgGetSubject, subj, "a create read the lease with a direct get")
		case <-time.After(5 * time.Second):
			t.Fatal("a create sent no STREAM.MSG.GET")
		}
	}
}

// staleLeaderKV stores each update and then answers it with the refusal a
// stale stream leader sends first: on dev-prod the old leader still held the
// stream's subscription and refused at once while the new leader stored it.
type staleLeaderKV struct {
	jetstream.KeyValue
}

func (k *staleLeaderKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	if _, err := k.KeyValue.Update(ctx, key, value, last); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("nats: API error: code=400 err_code=10164 description=wrong last sequence: %w", jetstream.ErrKeyRevisionMismatch)
}

// TestVolumeLease_ARefusalForAWriteThatWasStoredConfirmsTheLease is the
// 2026-12-06 F6 run: every renewal was stored by the new leader and refused
// by the old one, so the holder only re-read its own writes and lapsed.
func TestVolumeLease_ARefusalForAWriteThatWasStoredConfirmsTheLease(t *testing.T) {
	t.Parallel()

	leases, _ := newSlowAckLeases(t, "node-a")
	lease, err := leases.acquire(t.Context(), "vol-staleleaderrefusal")
	require.NoError(t, err)
	stopRenewals(lease)
	leases.kv = &staleLeaderKV{KeyValue: leases.kv}

	// A renewal due, 3 s of validity left.
	lease.mu.Lock()
	lease.confirmed = leases.clock().Add(-volumeLeaseValidity + 3*time.Second)
	was := lease.confirmed
	lease.mu.Unlock()

	sent := leases.clock()
	require.True(t, lease.renew(t.Context()), "a refused renewal of this node's own entry lost the lease")
	assert.False(t, lease.lastConfirmed().Before(sent),
		"the renewal was stored, so the lease is confirmed from its send, not left at %s", was)
}

// TestVolumeLease_AStaleReaderDoesNotHideTheLease: a deposed leader answers
// a lease read first, from behind the current leader. The newest answer wins,
// so its "not found" or older revision neither fences nor stalls the holder.
func TestVolumeLease_AStaleReaderDoesNotHideTheLease(t *testing.T) {
	t.Parallel()

	_, natsURL := setupEmbeddedNATS(t)
	leases := newTestLeases(t, natsURL, "node-a")
	read := leases.kv.(*leaderReadKV)
	_, err := read.Put(t.Context(), "vol-stalereader", []byte("zero"))
	require.NoError(t, err)
	rev, err := read.Put(t.Context(), "vol-stalereader", []byte("one"))
	require.NoError(t, err)
	require.Greater(t, rev, uint64(1))

	stale, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(stale.Close)
	for name, answer := range map[string]string{
		"not found":      `{"error":{"code":404,"err_code":10037,"description":"no message found"}}`,
		"older revision": `{"message":{"seq":1,"data":"b2xk","time":"2026-12-06T00:00:00Z"}}`,
	} {
		sub, err := stale.Subscribe(leaseMsgGetSubject, func(m *nats.Msg) { _ = m.Respond([]byte(answer)) })
		require.NoError(t, err)
		require.NoError(t, stale.Flush())

		got, err := read.Get(t.Context(), "vol-stalereader")
		require.NoError(t, err, "%s: a stale answer hid the lease", name)
		assert.Equal(t, rev, got.Revision(), name)
		assert.Equal(t, []byte("one"), got.Value(), name)
		require.NoError(t, sub.Unsubscribe())
	}
}

// TestVolumeLease_AStaleRefusalDoesNotHideAStoredWrite: a deposed leader
// refuses a renewal at once and the current leader stores it 200 ms later. The
// stored write wins, so the holder sees its acknowledgement and not the
// refusal; when both refuse, the refusal stands.
func TestVolumeLease_AStaleRefusalDoesNotHideAStoredWrite(t *testing.T) {
	// The late answer must come inside the grace, so this test keeps the real one.
	overrideWait(t, &leaseReplyGrace, productionLeaseReplyGrace)

	_, natsURL := setupEmbeddedNATS(t)
	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	write := &leaderReadKV{nc: nc}
	refusal := []byte(`{"error":{"code":400,"err_code":10164,"description":"wrong last sequence"}}`)
	respond := func(subject string, after time.Duration, reply []byte) {
		t.Helper()
		sub, err := nc.Subscribe(subject, func(m *nats.Msg) {
			go func() {
				<-time.After(after)
				_ = m.Respond(reply)
			}()
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}
	stored := "$KV." + volumeLeaseBucket + ".vol-stalerefusal"
	respond(stored, 0, refusal)
	respond(stored, 200*time.Millisecond, []byte(`{"stream":"KV_`+volumeLeaseBucket+`","seq":7}`))
	conflict := "$KV." + volumeLeaseBucket + ".vol-conflict"
	respond(conflict, 0, refusal)
	respond(conflict, 200*time.Millisecond, refusal)
	require.NoError(t, nc.Flush())

	rev, err := write.Update(t.Context(), "vol-stalerefusal", []byte("two"), 6)
	require.NoError(t, err, "a stale refusal hid a write the leader stored")
	assert.Equal(t, uint64(7), rev)

	_, err = write.Update(t.Context(), "vol-conflict", []byte("two"), 6)
	require.ErrorIs(t, err, jetstream.ErrKeyRevisionMismatch, "a genuine conflict is still a refusal")
}

// TestVolumeLease_ALostReplyEndsAtTheDefaultDeadline: a lease request whose
// caller set no deadline, as a mount does, and whose reply is lost, ends after
// leaseRequestTimeout rather than holding later mounts for ever.
func TestVolumeLease_ALostReplyEndsAtTheDefaultDeadline(t *testing.T) {
	overrideWait(t, &leaseRequestTimeout, 200*time.Millisecond)

	_, natsURL := setupEmbeddedNATS(t)
	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	sub, err := nc.Subscribe("$KV."+volumeLeaseBucket+".>", func(*nats.Msg) {})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	require.NoError(t, nc.Flush())

	start := time.Now()
	_, err = (&leaderReadKV{nc: nc}).Create(context.Background(), "vol-lostreply", []byte("one"))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), leaseRequestTimeout+2*time.Second)
}

// TestVolumeLease_ACancelledRequestSendsNothing: a renewal that an unmount
// cancelled before it was sent must not reach the store, or it would extend
// the entry after the release.
func TestVolumeLease_ACancelledRequestSendsNothing(t *testing.T) {
	t.Parallel()

	_, natsURL := setupEmbeddedNATS(t)
	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	got := make(chan struct{}, 1)
	sub, err := nc.Subscribe("$KV."+volumeLeaseBucket+".>", func(*nats.Msg) { got <- struct{}{} })
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	require.NoError(t, nc.Flush())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = (&leaderReadKV{nc: nc}).Update(ctx, "vol-cancelled", []byte("two"), 6)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, nc.Flush())
	select {
	case <-got:
		t.Fatal("a cancelled renewal was sent")
	case <-time.After(200 * time.Millisecond):
	}
}
