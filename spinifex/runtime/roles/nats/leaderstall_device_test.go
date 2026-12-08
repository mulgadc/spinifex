package nats

import (
	"context"
	"fmt"
	"testing"
	"time"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// TestLeaderStall_AStalledApplyMovesTheLeadershipWithNoLearnedGroup holds the
// store of the cluster-state stream's leader while a rewrite of a cold record
// waits on it, on watches that never learn the stream's raft group, as after a
// restart during a stall. The leadership must move while the store is held.
func TestLeaderStall_AStalledApplyMovesTheLeadershipWithNoLearnedGroup(t *testing.T) {
	bucket := clusterv1.ClusterStateBucket
	c := testutil.StartStallCluster(t, func(ctx context.Context, ns *server.Server, opts *server.Options) {
		w, probe := newLeaderStallWatch(ns, opts, bucket)
		// The step-down keeps its own group, which never learns a name.
		w.group = nil
		defer probe.close()
		w.run(ctx, leaderStallEvery)
	})
	ctx := t.Context()
	stream := "KV_" + bucket

	nc0, err := nats.Connect(c.Servers[0].ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc0.Close)
	js0, err := jetstream.New(nc0)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err = js0.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: bucket, History: 1, Replicas: 3})
		return err == nil
	}, 60*time.Second, 500*time.Millisecond)
	var held int
	require.Eventually(t, func() bool { held = c.Leader(stream); return held >= 0 }, 30*time.Second, 200*time.Millisecond)

	// Records written through a healthy server, then left to go cold.
	nc, err := nats.Connect(c.Servers[(held+1)%len(c.Servers)].ClientURL())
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
	rctx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	go func() {
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i += 997 {
			select {
			case <-rctx.Done():
				return
			case <-tick.C:
				_, _ = js.PublishAsync(fmt.Sprintf("$KV.%s.load.%d", bucket, i%records), value)
			}
		}
	}()

	start := time.Now()
	resume := c.Suspend(t, held)
	moved := time.Duration(0)
	for time.Since(start) < c.Hold && moved == 0 {
		<-time.After(time.Second)
		if l := c.Leader(stream); l >= 0 && l != held {
			moved = time.Since(start)
		}
	}
	resume()
	t.Logf("leadership moved at +%s (0: not during the hold)", moved.Round(time.Millisecond))
	require.Positive(t, moved, "the leadership did not move while the store was held")
}
