package viperblock

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAdminOwner = "spx-admin-ebs-load@node-a"

// leaseJetStream returns a JetStream client on natsURL.
func leaseJetStream(t *testing.T, natsURL string) jetstream.JetStream {
	t.Helper()
	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	return js
}

// leaseBucket creates the lease bucket the way a daemon does and opens it.
func leaseBucket(t *testing.T, natsURL string) (jetstream.JetStream, jetstream.KeyValue) {
	t.Helper()
	newTestLeases(t, natsURL, "node-a")
	js := leaseJetStream(t, natsURL)
	kv, err := js.KeyValue(t.Context(), volumeLeaseBucket)
	require.NoError(t, err)
	return js, kv
}

func leaseStreamState(t *testing.T, js jetstream.JetStream) jetstream.StreamState {
	t.Helper()
	stream, err := js.Stream(t.Context(), volumeLeaseStream)
	require.NoError(t, err)
	info, err := stream.Info(t.Context())
	require.NoError(t, err)
	return info.State
}

// addLeaseHistory writes and deletes entries, so the stream has a last
// sequence above zero and no live key.
func addLeaseHistory(t *testing.T, kv jetstream.KeyValue) {
	t.Helper()
	for _, key := range []string{"vol-history000001", "vol-history000002", "vol-history000003"} {
		_, err := kv.Create(t.Context(), key, []byte("{}"))
		require.NoError(t, err)
		require.NoError(t, kv.Delete(t.Context(), key))
	}
}

// Verifies: Q-41, RFC3-2 Open and claim (a restore advances the lease revision).
func TestAdvanceLeaseRevisions_EmptyBucketGivesTheNextCreateThatRevision(t *testing.T) {
	t.Parallel()
	_, natsURL := setupEmbeddedNATS(t)
	js, kv := leaseBucket(t, natsURL)
	addLeaseHistory(t, kv)
	require.Positive(t, leaseStreamState(t, js).LastSeq)

	const next = 1_000_000_000
	require.NoError(t, AdvanceLeaseRevisions(t.Context(), js, next))

	rev, err := kv.Create(t.Context(), "vol-afteradvance01", []byte("{}"))
	require.NoError(t, err)
	assert.Equal(t, uint64(next), rev, "the first write after the purge must get the purge sequence")
}

// Verifies: Q-65.
func TestAdvanceLeaseRevisions_RefusesWhileALeaseEntryExists(t *testing.T) {
	t.Parallel()
	_, natsURL := setupEmbeddedNATS(t)
	js, kv := leaseBucket(t, natsURL)
	addLeaseHistory(t, kv)

	const key = "vol-livelease00001"
	rev, err := kv.Create(t.Context(), key, []byte(`{"owner":"node-b"}`))
	require.NoError(t, err)
	before := leaseStreamState(t, js)

	err = AdvanceLeaseRevisions(t.Context(), js, 1_000_000_000)
	require.Error(t, err, "a purge would remove a live lease")
	assert.Contains(t, err.Error(), "1 lease entries")

	entry, err := kv.Get(t.Context(), key)
	require.NoError(t, err, "the live entry must survive the refusal")
	assert.Equal(t, rev, entry.Revision())
	assert.JSONEq(t, `{"owner":"node-b"}`, string(entry.Value()))
	assert.Equal(t, before.FirstSeq, leaseStreamState(t, js).FirstSeq, "the stream was purged")
}

// Verifies: Q-41, RFC3-2 Open and claim (a restore advances the lease revision).
func TestAdvanceLeaseRevisions_DoesNothingWhenRevisionsAreHighEnough(t *testing.T) {
	t.Parallel()
	_, natsURL := setupEmbeddedNATS(t)
	js, kv := leaseBucket(t, natsURL)
	addLeaseHistory(t, kv)

	// A live key would make a needed purge refuse, so no error shows no purge was tried.
	const key = "vol-livelease00002"
	rev, err := kv.Create(t.Context(), key, []byte("{}"))
	require.NoError(t, err)
	before := leaseStreamState(t, js)

	for _, next := range []uint64{0, 1, before.LastSeq, before.LastSeq + 1} {
		require.NoError(t, AdvanceLeaseRevisions(t.Context(), js, next), "next %d", next)
	}
	after := leaseStreamState(t, js)
	assert.Equal(t, before.FirstSeq, after.FirstSeq)
	assert.Equal(t, before.Msgs, after.Msgs)
	entry, err := kv.Get(t.Context(), key)
	require.NoError(t, err)
	assert.Equal(t, rev, entry.Revision())

	rev, err = kv.Create(t.Context(), "vol-afteradvance02", []byte("{}"))
	require.NoError(t, err)
	assert.Equal(t, before.LastSeq+1, rev)
}

// Verifies: Q-41.
func TestAdvanceLeaseRevisions_RefusesWithoutTheBucket(t *testing.T) {
	t.Parallel()
	_, natsURL := setupEmbeddedNATS(t)
	js := leaseJetStream(t, natsURL)

	require.ErrorIs(t, AdvanceLeaseRevisions(t.Context(), js, 100), jetstream.ErrBucketNotFound)
	_, err := js.KeyValue(t.Context(), volumeLeaseBucket)
	require.ErrorIs(t, err, jetstream.ErrBucketNotFound, "the bucket must not be created")
}

// Verifies: Q-65.
func TestHoldVolumeLease_RefusesAnotherOwnerUntilReleased(t *testing.T) {
	t.Parallel()
	_, natsURL := setupEmbeddedNATS(t)
	provider := newTestLeases(t, natsURL, "node-b")
	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	const volume = "vol-adminhold00001"
	hold, err := HoldVolumeLease(t.Context(), nc, testAdminOwner, volume)
	require.NoError(t, err)

	_, err = provider.acquire(t.Context(), volume)
	require.ErrorIs(t, err, errVolumeLeaseHeld, "a node must not open a volume that load holds")
	assert.Contains(t, err.Error(), testAdminOwner)

	require.NoError(t, hold.Release(t.Context()))
	require.NoError(t, hold.Release(t.Context()), "a second release must be harmless")
	require.ErrorIs(t, hold.Context().Err(), context.Canceled, "a released hold must stop its writes")
	lease, err := provider.acquire(t.Context(), volume)
	require.NoError(t, err, "a released hold must let the node open the volume")
	provider.release(t.Context(), lease)
}

// Verifies: Q-65.
func TestHoldVolumeLease_FailsWhileANodeHoldsTheLease(t *testing.T) {
	t.Parallel()
	_, natsURL := setupEmbeddedNATS(t)
	provider := newTestLeases(t, natsURL, "node-b")
	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	const volume = "vol-adminhold00002"
	lease, err := provider.acquire(t.Context(), volume)
	require.NoError(t, err)
	t.Cleanup(func() { provider.release(t.Context(), lease) })

	_, err = HoldVolumeLease(t.Context(), nc, testAdminOwner, volume)
	require.ErrorIs(t, err, errVolumeLeaseHeld)
}

// heldLease returns the lease that leases holds on volume.
func heldLease(t *testing.T, leases *volumeLeases, volume string) *volumeLease {
	t.Helper()
	leases.mu.Lock()
	defer leases.mu.Unlock()
	lease, ok := leases.held[volume]
	require.True(t, ok)
	return lease
}

// Verifies: Q-65.
func TestHoldVolumeLease_RenewsPastTheTTL(t *testing.T) {
	t.Parallel()
	_, natsURL := setupEmbeddedNATS(t)
	holder := newTestLeases(t, natsURL, testAdminOwner)
	clock := &testClock{}
	holder.now = clock.now
	holder.checkEvery = 10 * time.Millisecond
	provider := newTestLeases(t, natsURL, "node-b")

	const volume = "vol-adminhold00003"
	hold, err := holder.hold(t.Context(), volume)
	require.NoError(t, err)
	lease := heldLease(t, holder, volume)

	// Each step makes a renewal due; together they pass the server TTL.
	for elapsed := time.Duration(0); elapsed <= volumeLeaseTTL; elapsed += volumeLeaseRenewInterval {
		was := lease.currentRevision()
		clock.advance(volumeLeaseRenewInterval)
		require.Eventually(t, func() bool { return lease.currentRevision() > was },
			5*time.Second, 5*time.Millisecond, "no renewal after %s", elapsed)
	}
	assert.False(t, lease.expiredLocally())

	_, err = provider.acquire(t.Context(), volume)
	require.ErrorIs(t, err, errVolumeLeaseHeld, "the hold must still exclude a node after the TTL")
	require.NoError(t, hold.Release(t.Context()))
}

// Verifies: Q-65.
func TestHoldVolumeLease_ReleaseReportsALostHold(t *testing.T) {
	t.Parallel()
	_, natsURL := setupEmbeddedNATS(t)
	holder := newTestLeases(t, natsURL, testAdminOwner)
	clock := &testClock{}
	holder.now = clock.now
	holder.checkEvery = 10 * time.Millisecond
	_, kv := leaseBucket(t, natsURL)

	const volume = "vol-adminhold00004"
	hold, err := holder.hold(t.Context(), volume)
	require.NoError(t, err)
	lease := heldLease(t, holder, volume)

	// The entry is removed under the holder, so its next renewal finds it gone.
	require.NoError(t, kv.Delete(t.Context(), volume))
	clock.advance(volumeLeaseRenewInterval)
	require.Eventually(t, func() bool {
		lease.mu.Lock()
		defer lease.mu.Unlock()
		return lease.lost
	}, 5*time.Second, 5*time.Millisecond)

	select {
	case <-hold.Context().Done():
	case <-time.After(5 * time.Second):
		t.Fatal("a lost hold must cancel its context")
	}
	require.ErrorIs(t, context.Cause(hold.Context()), ErrLeaseStoreUnavailable)
	writeCtx, cancel := hold.WriteContext()
	defer cancel()
	require.Error(t, writeCtx.Err(), "no write may start after the hold is lost")

	require.ErrorIs(t, hold.Release(t.Context()), ErrLeaseStoreUnavailable, "load must learn that its hold did not last")
}

// Verifies: Q-65.
func TestHoldVolumeLease_WriteDeadlineEndsBeforeTheLease(t *testing.T) {
	t.Parallel()
	_, natsURL := setupEmbeddedNATS(t)
	holder := newTestLeases(t, natsURL, testAdminOwner)
	clock := &testClock{}
	holder.now = clock.now
	// No tick in the test, so the renew loop neither renews nor fences.
	holder.checkEvery = time.Hour

	const volume = "vol-adminhold00005"
	hold, err := holder.hold(t.Context(), volume)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hold.Release(t.Context()) })
	lease := heldLease(t, holder, volume)
	revision, confirmed := lease.currentRevision(), lease.lastConfirmed()
	require.Equal(t, volumeLeaseTTL, time.Duration(holder.ttl.Load()))

	const elapsed = 30 * time.Second
	clock.advance(elapsed)
	writeCtx, cancel := hold.WriteContext()
	defer cancel()
	deadline, ok := writeCtx.Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, time.Now().Add(volumeLeaseTTL-10*time.Second-elapsed), deadline, time.Second)

	clock.advance(volumeLeaseTTL - 10*time.Second - elapsed)
	lateCtx, lateCancel := hold.WriteContext()
	defer lateCancel()
	require.ErrorIs(t, lateCtx.Err(), context.DeadlineExceeded, "a write at last renewal + TTL - 10s must be cancelled")
	assert.NoError(t, hold.Context().Err(), "the deadline alone must stop the write")
	assert.Equal(t, revision, lease.currentRevision(), "a renewal ran")
	assert.Equal(t, confirmed, lease.lastConfirmed(), "a renewal ran")
}
