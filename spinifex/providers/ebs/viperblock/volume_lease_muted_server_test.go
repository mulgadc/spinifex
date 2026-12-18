package viperblock

import (
	"context"
	"errors"
	"testing"
	"time"

	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/mulgadc/spinifex/tests/natsgate"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mutedServerLeases is a lease store on a connection to the muted cluster's
// first server, made as viperblock makes its own, with every server known.
func mutedServerLeases(t *testing.T, c *natsgate.MutedCluster) (*volumeLeases, *nats.Conn) {
	t.Helper()
	nc, err := natsmsg.ConnectNATS(c.GateURL(), "", "")
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	leases, err := newVolumeLeasesWaiting(t.Context(), nc, "node-a")
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(nc.Servers()) == len(c.Servers) }, 10*time.Second, 20*time.Millisecond,
		"the client did not learn the other servers")
	return leases, nc
}

// acquireWhenServing claims volume once the lease stream takes writes. Only the
// stream leader subscribes to its subjects, so a new stream or a new leader can
// leave the first write with no responder, and nothing is stored.
func acquireWhenServing(t *testing.T, leases *volumeLeases, volume string) *volumeLease {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		lease, err := leases.acquire(t.Context(), volume)
		if !errors.Is(err, nats.ErrNoResponders) || time.Now().After(deadline) {
			require.NoError(t, err)
			return lease
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestVolumeLease_AServerThatStopsAnsweringDoesNotCostTheLease: the holder's
// own server stops answering while the other two keep a quorum, as a server
// whose store drive stalls does. The lease is renewed through another server.
func TestVolumeLease_AServerThatStopsAnsweringDoesNotCostTheLease(t *testing.T) {
	clustersize.RedeclareForTest(t, 3)
	c := natsgate.StartMutedCluster(t)
	leases, nc := mutedServerLeases(t, c)
	lost := make(chan leaseLossKind, 1)
	leases.onLost = func(_ context.Context, _ string, kind leaseLossKind) { lost <- kind }

	leases.renewTimeout = 500 * time.Millisecond
	lease := acquireWhenServing(t, leases, "vol-mutedserver")
	stopRenewals(lease)

	// A renewal is due, and there is room for one renewal that gets no answer
	// and one more attempt after it, as there is when a stall starts.
	left := leases.renewTimeout + volumeLeaseRetryFloor + 2*time.Second
	lease.mu.Lock()
	lease.confirmed = time.Now().Add(-volumeLeaseValidity + left)
	was := lease.confirmed
	lease.done = make(chan struct{})
	lease.mu.Unlock()

	c.Mute()
	go lease.renewLoop(t.Context())
	t.Cleanup(func() { stopRenewals(lease) })

	renewed := time.NewTicker(50 * time.Millisecond)
	defer renewed.Stop()
	for !lease.lastConfirmed().After(was) {
		select {
		case kind := <-lost:
			t.Fatalf("the lease was surrendered (%v) while two servers with a quorum answered", kind)
		case <-renewed.C:
		}
	}
	assert.False(t, lease.expiredLocally(), "the lease is past its deadline with a quorum that answers")
	assert.NotEqual(t, c.GateURL(), nc.ConnectedUrl(), "the renewal was not carried by another server")
}

// TestVolumeLease_ANodeThatReachesNoQuorumStillGivesTheLeaseUp: the holder's
// own server stops answering and the other two are down, so no server it can
// reach has a quorum. The move finds nowhere to confirm, and the lease lapses.
func TestVolumeLease_ANodeThatReachesNoQuorumStillGivesTheLeaseUp(t *testing.T) {
	clustersize.RedeclareForTest(t, 3)
	c := natsgate.StartMutedCluster(t)
	leases, nc := mutedServerLeases(t, c)
	lost := make(chan leaseLossKind, 1)
	leases.onLost = func(_ context.Context, _ string, kind leaseLossKind) { lost <- kind }

	leases.renewTimeout = 500 * time.Millisecond
	lease := acquireWhenServing(t, leases, "vol-noquorum")
	stopRenewals(lease)

	// Room for a renewal with no answer and a move, so the lapse comes after both.
	left := leases.renewTimeout + volumeLeaseRetryFloor + time.Second
	lease.mu.Lock()
	lease.confirmed = time.Now().Add(-volumeLeaseValidity + left)
	was := lease.confirmed
	lease.done = make(chan struct{})
	lease.mu.Unlock()

	// Muted first, so the client still knows the two servers it will try.
	c.Mute()
	c.Servers[1].Shutdown()
	c.Servers[2].Shutdown()
	go lease.renewLoop(t.Context())
	t.Cleanup(func() { stopRenewals(lease) })

	select {
	case kind := <-lost:
		assert.Equal(t, leaseLostStalled, kind)
	case <-time.After(left + 5*time.Second):
		t.Fatal("a holder that reaches no quorum kept the lease past its validity")
	}
	assert.Equal(t, was, lease.lastConfirmed(), "a renewal was confirmed with no quorum reachable")
	assert.NotEqual(t, c.GateURL(), nc.ConnectedUrl(), "the connection never left the server that stopped answering")
}
