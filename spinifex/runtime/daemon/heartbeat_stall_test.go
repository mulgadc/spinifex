package daemon

import (
	"context"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	natsrole "github.com/mulgadc/spinifex/spinifex/runtime/roles/nats"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// TestHeartbeatSurvivesItsOwnStoreStall holds the store of the node's own
// NATS server, which also leads the cluster-state stream, as on dev-prod F6.
// The node's other work keeps reading KV over its connection, as the ELBv2
// agent heartbeat does. The node must keep confirming its heartbeat, or its
// isolation fence stops guests that no survivor is about to relaunch.
func TestHeartbeatSurvivesItsOwnStoreStall(t *testing.T) {
	c := testutil.StartStallCluster(t, natsrole.WatchLeaderStall)
	clustersize.RedeclareForTest(t, 3)
	ctx := t.Context()

	nc0, err := nats.Connect(c.Servers[0].ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc0.Close)
	setup, err := NewJetStreamManager(nc0)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return setup.InitClusterStateBucket() == nil }, 60*time.Second, 500*time.Millisecond)
	js0, err := jetstream.New(nc0)
	require.NoError(t, err)
	var other jetstream.KeyValue
	require.Eventually(t, func() bool {
		other, err = js0.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "stall-other", History: 1, Replicas: 3})
		return err == nil
	}, 60*time.Second, 500*time.Millisecond)
	_, err = other.Put(ctx, "lb", []byte("x"))
	require.NoError(t, err)

	stream := "KV_" + ClusterStateBucket
	var held int
	require.Eventually(t, func() bool { held = c.Leader(stream); return held >= 0 }, 30*time.Second, 200*time.Millisecond)

	// The node talks to its own server, the one whose store is held.
	nc, err := nats.Connect(c.Servers[held].ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	jsm, err := NewJetStreamManager(nc)
	require.NoError(t, err)
	require.NoError(t, jsm.InitClusterStateBucket())
	d := heartbeatDaemon(t, "stalled-node")
	d.jsManager = jsm
	d.publishHeartbeat()
	require.Positive(t, d.rejoin.confirmedAt.Load(), "no heartbeat before the stall")

	js, err := jetstream.New(nc)
	require.NoError(t, err)
	reads, err := js.KeyValue(ctx, "stall-other")
	require.NoError(t, err)

	start := time.Now()
	resume := c.Suspend(t, held)
	t.Logf("holding %s, which leads %s, for %s", c.Servers[held].Name(), stream, c.Hold)

	beat := time.NewTicker(heartbeatInterval)
	defer beat.Stop()
	read := time.NewTicker(2 * time.Second)
	defer read.Stop()
	check := time.NewTicker(time.Second)
	defer check.Stop()
	end := time.After(c.Hold + 2*heartbeatInterval)
	resumeAt := time.After(c.Hold)
	var worst time.Duration
	for over := false; !over; {
		select {
		case <-end:
			over = true
		case <-resumeAt:
			resume()
			t.Logf("+%s device resumed", time.Since(start).Round(time.Millisecond))
		case <-beat.C:
			go d.publishHeartbeat()
		case <-read.C:
			go func() {
				rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				_, _ = reads.Get(rctx, "lb")
			}()
		case now := <-check.C:
			if gap := d.rejoin.unconfirmedFor(now); gap > worst {
				worst = gap
			}
		}
	}
	t.Logf("longest time without a confirmed heartbeat: %s", worst.Round(time.Millisecond))
	require.Less(t, worst, isolationFenceAfter,
		"the node would have fenced its guests while only its own store was held")
}
