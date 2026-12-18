package daemon

import (
	"os/exec"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/mulgadc/spinifex/tests/natsgate"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mutedServerHeartbeats is a daemon whose heartbeat connection is to the muted
// cluster's first server, made as the daemon makes it, with every server known.
func mutedServerHeartbeats(t *testing.T, c *natsgate.MutedCluster) (*Daemon, *nats.Conn) {
	t.Helper()
	return mutedServerHeartbeatsOn(t, c, heartbeatDaemon(t, "muted-node"))
}

// mutedServerHeartbeatsOn gives d that heartbeat connection.
func mutedServerHeartbeatsOn(t *testing.T, c *natsgate.MutedCluster, d *Daemon) (*Daemon, *nats.Conn) {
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
	c := natsgate.StartMutedCluster(t)
	d, hb := mutedServerHeartbeats(t, c)
	shortHeartbeatTimings(t)

	// The fence fires at this instant unless a later heartbeat is acknowledged first.
	fence := time.Unix(0, d.rejoin.confirmedAt.Load()).Add(isolationFenceAfter)
	c.Mute()
	confirmed := false
	for !confirmed && time.Now().Before(fence) {
		confirmed = d.publishHeartbeat()
		if !confirmed {
			<-time.After(heartbeatRetry)
		}
	}
	require.True(t, confirmed, "no heartbeat was acknowledged, while two servers with a quorum answered")
	require.True(t, time.Now().Before(fence), "the acknowledgement came after the isolation fence")
	assert.NotEqual(t, c.GateURL(), hb.ConnectedUrl(), "the heartbeat was not carried by another server")
}

// TestAHeartbeatIsNotAcknowledgedWhenNoServerWithAQuorumAnswers: the node's
// own server stops answering and the other two are down. The heartbeat
// connection moves and finds no quorum, so the fence clock keeps running.
func TestAHeartbeatIsNotAcknowledgedWhenNoServerWithAQuorumAnswers(t *testing.T) {
	clustersize.RedeclareForTest(t, 3)
	c := natsgate.StartMutedCluster(t)
	d, hb := mutedServerHeartbeats(t, c)
	shortHeartbeatTimings(t)

	// Muted first, so the connection still knows the two servers it will try.
	c.Mute()
	c.Servers[1].Shutdown()
	c.Servers[2].Shutdown()
	last := d.rejoin.confirmedAt.Load()
	gap := d.rejoin.unconfirmedFor(time.Now())
	for range 3 {
		assert.False(t, d.publishHeartbeat(), "a heartbeat with no quorum reachable must not count")
	}
	assert.Equal(t, last, d.rejoin.confirmedAt.Load(), "a failed heartbeat moved the fence clock")
	assert.Greater(t, d.rejoin.unconfirmedFor(time.Now()), gap, "the fence clock did not keep running without a quorum")
	assert.NotEqual(t, c.GateURL(), hb.ConnectedUrl(), "the connection never left the server that stopped answering")
}

// TestANodeThatReachesNoQuorumFencesItsVolumelessGuestAtTheDeadline: with the
// node's own server muted and no quorum left, the heartbeat connection moves
// and confirms nothing, and the isolation fence stops the guest on time.
func TestANodeThatReachesNoQuorumFencesItsVolumelessGuestAtTheDeadline(t *testing.T) {
	clustersize.RedeclareForTest(t, 3)
	c := natsgate.StartMutedCluster(t)
	d, _ := recoveryDaemon(t, newRecoveryStore(t))
	_, hb := mutedServerHeartbeatsOn(t, c, d)
	shortHeartbeatTimings(t)

	lb := &vm.VM{ID: "i-muted-lb", Status: vm.StateRunning, DesiredState: vm.DesiredRunning,
		Instance: &ec2.Instance{InstanceId: aws.String("i-muted-lb")}}
	d.vmMgr.Insert(lb)
	guest := exec.Command("sleep", "300")
	require.NoError(t, guest.Start())
	t.Cleanup(func() { _ = guest.Process.Kill() })
	go func() { _ = guest.Wait() }()
	require.NoError(t, hostprocess.WritePidFile("i-muted-lb", guest.Process.Pid))

	c.Mute()
	c.Servers[1].Shutdown()
	c.Servers[2].Shutdown()
	fence := time.Unix(0, d.rejoin.confirmedAt.Load()).Add(isolationFenceAfter)
	for range 2 {
		require.False(t, d.publishHeartbeat(), "a heartbeat with no quorum reachable must not count")
	}

	assert.Zero(t, d.checkIsolation(t.Context(), fence.Add(-time.Second)), "the guest was stopped before the deadline")
	assert.Equal(t, 1, d.checkIsolation(t.Context(), fence), "the guest was not stopped at the deadline")
	assert.True(t, hostprocess.ProcessExited(guest.Process.Pid), "the guest is killed before the check returns")
	d.vmMgr.WaitForBackgroundWork()
	assert.True(t, vm.IsolationFenced(lb.Instance))
	assert.NotEqual(t, c.GateURL(), hb.ConnectedUrl(), "the connection never left the server that stopped answering")
}
