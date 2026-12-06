package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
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
	t.Run("follower with reads", func(t *testing.T) { heartbeatStall(t, false, true, false) })
	// The held server leads the cluster-state stream; the daemon reads nothing else.
	t.Run("leader", func(t *testing.T) { heartbeatStall(t, true, false, false) })
	// The held server leads the cluster-state stream, whose older records have
	// gone cold, and the nodes on the other servers write through it, as two
	// healthy hosts did on dev-prod.
	t.Run("leader with healthy writers", func(t *testing.T) { heartbeatStall(t, true, false, true) })
}

func heartbeatStall(t *testing.T, holdLeader, reads, healthy bool) {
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

	// A node talks to its own server: the held one, or each healthy one.
	homes := []int{held}
	if healthy {
		homes = []int{(held + 1) % len(c.Servers), (held + 2) % len(c.Servers)}
	}
	dctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	var nodes []*Daemon
	for _, home := range homes {
		nodes = append(nodes, stallNode(t, dctx, c.Servers[home].ClientURL(), "node-"+c.Servers[home].Name()))
	}
	nc := nodes[0].natsConn

	if healthy {
		stallRecords(t, dctx, c.Servers[homes[0]].ClientURL(), ClusterStateBucket)
	}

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
	var stepDownAt atomic.Int64
	if healthy {
		prev := slog.Default()
		// A new handler: wrapping the default one deadlocks once it is the default.
		slog.SetDefault(slog.New(stepDownCounter{Handler: slog.NewTextHandler(os.Stderr, nil), server: c.Servers[held].Name(), stream: stream, start: start, n: &stepDownAt}))
		t.Cleanup(func() { slog.SetDefault(prev) })
	}
	resume := c.Suspend(t, held)
	t.Logf("holding %s (leads %s: %v) for %s; nodes on the healthy servers: %v", c.Servers[held].Name(), stream, holdLeader, c.Hold, healthy)

	check := time.NewTicker(time.Second)
	defer check.Stop()
	end := time.After(c.Hold + 2*heartbeatInterval)
	resumeAt := time.After(c.Hold)
	var worst, moved time.Duration
	for over := false; !over; {
		select {
		case <-end:
			over = true
		case <-resumeAt:
			if healthy {
				// A heartbeat sent and acknowledged while the store is still held.
				for _, d := range nodes {
					require.Greater(t, d.rejoin.confirmedAt.Load(), start.UnixNano(),
						"%s got no heartbeat acknowledged during the hold", d.node)
				}
			}
			resume()
			t.Logf("+%s device resumed", time.Since(start).Round(time.Millisecond))
		case now := <-check.C:
			if l := c.Leader(stream); holdLeader && moved == 0 && l >= 0 && l != held {
				moved = time.Since(start).Round(time.Millisecond)
			}
			for _, d := range nodes {
				worst = max(worst, d.rejoin.unconfirmedFor(now))
			}
		}
	}
	t.Logf("longest time without a confirmed heartbeat: %s; failed reads on the shared connection: %d; leadership moved at +%s (0: never)",
		worst.Round(time.Millisecond), readFailures.Load(), moved)
	if reads {
		require.Positive(t, readFailures.Load(), "no read on the shared connection failed, so the case did not block it")
	}
	require.Less(t, worst, isolationFenceAfter,
		"a node would have fenced its guests while only one store was held")
	if healthy {
		stepAt := time.Duration(stepDownAt.Load())
		require.Positive(t, stepAt, "the held leader's watch never stepped down")
		require.LessOrEqual(t, stepAt, moved, "the leadership moved before the held server's watch stepped down")
		require.Positive(t, moved, "the leadership never moved")
		require.Less(t, moved, c.Hold, "the leadership moved only after the store resumed")
	}
}

// stepDownCounter records when the held server's leader-stall watch first
// stepped down from stream, as time since start (0: never).
type stepDownCounter struct {
	slog.Handler

	server string
	stream string
	start  time.Time
	n      *atomic.Int64
}

func (h stepDownCounter) Handle(ctx context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "steps down from its leadership") {
		var server, stream string
		r.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "server":
				server = a.Value.String()
			case "stream":
				stream = a.Value.String()
			}
			return true
		})
		if server == h.server && stream == h.stream {
			h.n.CompareAndSwap(0, int64(time.Since(h.start)))
		}
	}
	return h.Handler.Handle(ctx, r)
}

// stallNode starts the heartbeat of a node whose daemon dials url, as
// configured on a host, and waits for its first confirmed heartbeat.
func stallNode(t *testing.T, ctx context.Context, url, node string) *Daemon {
	t.Helper()
	nc, err := nats.Connect(url)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	jsm, err := NewJetStreamManager(nc)
	require.NoError(t, err)
	require.NoError(t, jsm.InitClusterStateBucket())
	// The feature-level tick reads the cluster-config bucket on the shared
	// connection, as on a host, so its waits are part of the case.
	require.NoError(t, jsm.InitClusterConfigBucket())
	d := heartbeatDaemon(t, node)
	d.jsManager = jsm
	d.natsConn = nc
	d.config.NATS.Host = strings.TrimPrefix(url, "nats://")
	d.ctx = ctx
	d.startHeartbeat()
	require.Eventually(t, func() bool { return d.rejoin.confirmedAt.Load() > 0 }, 10*time.Second, 50*time.Millisecond)
	return d
}

// stallRecords fills bucket with records that go cold, then rewrites one every
// 500 ms, as daemons update theirs. A rewrite removes the old copy, so the
// leader reads a block from disk, and a held store stops it there.
func stallRecords(t *testing.T, ctx context.Context, url, bucket string) {
	t.Helper()
	nc, err := nats.Connect(url)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	value := make([]byte, 1024)
	const records = 40000
	for i := range records {
		_, err := js.PublishAsync(fmt.Sprintf("$KV.%s.load.%d", bucket, i), value)
		require.NoError(t, err)
		if i%256 == 255 {
			<-js.PublishAsyncComplete()
		}
	}
	<-js.PublishAsyncComplete()
	go func() {
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i += 997 {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				_, _ = js.PublishAsync(fmt.Sprintf("$KV.%s.load.%d", bucket, i%records), value)
			}
		}
	}()
}
