package viperblock

import (
	"context"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mutedServerLeases is a lease store on a connection to the muted cluster's
// first server, made as viperblock makes its own, with every server known.
func mutedServerLeases(t *testing.T, c *testutil.MutedCluster) (*volumeLeases, *nats.Conn) {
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

// TestVolumeLease_AServerThatStopsAnsweringDoesNotCostTheLease: the holder's
// own server stops answering while the other two keep a quorum, as a server
// whose store drive stalls does. The lease is renewed through another server.
func TestVolumeLease_AServerThatStopsAnsweringDoesNotCostTheLease(t *testing.T) {
	clustersize.RedeclareForTest(t, 3)
	c := testutil.StartMutedCluster(t)
	leases, nc := mutedServerLeases(t, c)
	lost := make(chan leaseLossKind, 1)
	leases.onLost = func(_ context.Context, _ string, kind leaseLossKind) { lost <- kind }

	lease, err := leases.acquire(t.Context(), "vol-mutedserver")
	require.NoError(t, err)
	stopRenewals(lease)

	// A renewal is due, and there is room for one renewal that gets no answer
	// and one more attempt after it, as there is when a stall starts.
	left := volumeLeaseRenewTimeout + volumeLeaseRetryFloor + 2*time.Second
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
