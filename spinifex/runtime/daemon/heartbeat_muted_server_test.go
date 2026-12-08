package daemon

import (
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mutedServerHeartbeats is a daemon whose heartbeat connection is to the muted
// cluster's first server, made as the daemon makes it, with every server known.
func mutedServerHeartbeats(t *testing.T, c *testutil.MutedCluster) (*Daemon, *nats.Conn) {
	t.Helper()
	nc, err := nats.Connect(c.Servers[1].ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	jsm, err := NewJetStreamManager(nc)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return jsm.InitClusterStateBucket() == nil }, 60*time.Second, 200*time.Millisecond)

	hb, err := natsmsg.ConnectNATS(c.GateURL(), "", "")
	require.NoError(t, err)
	t.Cleanup(hb.Close)
	require.NoError(t, jsm.SetHeartbeatConn(hb))
	require.Eventually(t, func() bool { return len(hb.Servers()) == len(c.Servers) }, 10*time.Second, 20*time.Millisecond,
		"the heartbeat connection did not learn the other servers")

	d := heartbeatDaemon(t, "muted-node")
	d.jsManager = jsm
	require.Eventually(t, func() bool { return d.publishHeartbeat() }, 30*time.Second, 200*time.Millisecond,
		"a heartbeat with every server up was not acknowledged")
	return d, hb
}

// TestAHeartbeatIsAcknowledgedThroughAnotherServerWhenItsOwnStopsAnswering:
// the node's own server stops answering while the other two keep a quorum, as
// a server whose store drive stalls does. A heartbeat is confirmed through
// another server before the isolation fence would stop the node's guests.
func TestAHeartbeatIsAcknowledgedThroughAnotherServerWhenItsOwnStopsAnswering(t *testing.T) {
	clustersize.RedeclareForTest(t, 3)
	c := testutil.StartMutedCluster(t)
	d, hb := mutedServerHeartbeats(t, c)

	c.Mute()
	confirmed := false
	for !confirmed && d.rejoin.unconfirmedFor(time.Now()) < isolationFenceAfter {
		confirmed = d.publishHeartbeat()
		if !confirmed {
			<-time.After(heartbeatRetry)
		}
	}
	require.True(t, confirmed, "no heartbeat was acknowledged before the isolation fence, while two servers with a quorum answered")
	assert.NotEqual(t, c.GateURL(), hb.ConnectedUrl(), "the heartbeat was not carried by another server")
}
