package daemon

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	natsrole "github.com/mulgadc/spinifex/spinifex/runtime/roles/nats"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// TestHeartbeatSurvivesItsOwnStoreStall holds the store of the server a
// daemon talks to, as on dev-prod F6. The node must keep confirming its
// heartbeat, or its isolation fence stops guests no survivor is about to take.
func TestHeartbeatSurvivesItsOwnStoreStall(t *testing.T) {
	// The held server follows the cluster-state stream, and the daemon's other
	// work reads KV over its connection, as the ELBv2 agent heartbeat does.
	t.Run("follower with reads", func(t *testing.T) { heartbeatStall(t, false, true) })
	// The held server leads the cluster-state stream; the daemon reads nothing else.
	t.Run("leader", func(t *testing.T) { heartbeatStall(t, true, false) })
}

func heartbeatStall(t *testing.T, holdLeader, reads bool) {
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
	var leader int
	require.Eventually(t, func() bool { leader = c.Leader(stream); return leader >= 0 }, 30*time.Second, 200*time.Millisecond)
	held := leader
	if !holdLeader {
		held = (leader + 1) % len(c.Servers)
	}

	// The node talks to its own server, the one whose store is held.
	nc, err := nats.Connect(c.Servers[held].ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	jsm, err := NewJetStreamManager(nc)
	require.NoError(t, err)
	require.NoError(t, jsm.InitClusterStateBucket())
	// The feature-level tick reads the cluster-config bucket on the shared
	// connection, as on a host, so its waits are part of the case.
	require.NoError(t, jsm.InitClusterConfigBucket())
	d := heartbeatDaemon(t, "stalled-node")
	d.jsManager = jsm
	d.natsConn = nc
	// As configured on a host: the daemon dials its own server.
	d.config.NATS.Host = strings.TrimPrefix(c.Servers[held].ClientURL(), "nats://")
	dctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	d.ctx = dctx
	d.startHeartbeat()
	require.Eventually(t, func() bool { return d.rejoin.confirmedAt.Load() > 0 }, 10*time.Second, 50*time.Millisecond)

	var readFailures atomic.Int64
	if reads {
		js, err := jetstream.New(nc)
		require.NoError(t, err)
		kv, err := js.KeyValue(ctx, "stall-other")
		require.NoError(t, err)
		go func() {
			tick := time.NewTicker(2 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-dctx.Done():
					return
				case <-tick.C:
					go func() {
						rctx, rcancel := context.WithTimeout(dctx, 5*time.Second)
						defer rcancel()
						if _, err := kv.Get(rctx, "lb"); err != nil && dctx.Err() == nil {
							readFailures.Add(1)
						}
					}()
				}
			}
		}()
	}

	// Held just before the next scheduled heartbeat, so the last confirmed one
	// is already almost an interval old when the stall begins.
	<-time.After(heartbeatInterval - 500*time.Millisecond)
	start := time.Now()
	resume := c.Suspend(t, held)
	t.Logf("holding %s (leads %s: %v) for %s", c.Servers[held].Name(), stream, holdLeader, c.Hold)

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
		case now := <-check.C:
			worst = max(worst, d.rejoin.unconfirmedFor(now))
		}
	}
	t.Logf("longest time without a confirmed heartbeat: %s; failed reads on the shared connection: %d", worst.Round(time.Millisecond), readFailures.Load())
	if reads {
		require.Positive(t, readFailures.Load(), "no read on the shared connection failed, so the case did not block it")
	}
	require.Less(t, worst, isolationFenceAfter,
		"the node would have fenced its guests while only its own store was held")
}
