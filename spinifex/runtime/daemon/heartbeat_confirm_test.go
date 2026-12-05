package daemon

import (
	"context"
	"encoding/base64"
	"fmt"
	"sync/atomic"
	"net/url"
	"strings"
	"testing"
	"time"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	instancecache "github.com/mulgadc/spinifex/spinifex/runtime/compute/cache"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAFailedHeartbeatIsRetriedBeforeTheNextTick: a heartbeat that fails is
// sent again within heartbeatRetry, not a whole interval later.
func TestAFailedHeartbeatIsRetriedBeforeTheNextTick(t *testing.T) {
	t.Parallel()
	jsm, f := newFaultInjectedJSM(t)
	puts := &countingPutKV{KeyValue: f}
	jsm.clusterKV = puts
	d := heartbeatDaemon(t, "hb-retry-node")
	d.jsManager = jsm
	d.ctx = t.Context()

	f.setFail("Put", true)
	d.startHeartbeat()
	require.Eventually(t, func() bool { return puts.n.Load() >= 2 }, heartbeatRetry+2*time.Second, 50*time.Millisecond,
		"a failed heartbeat waited for the next tick")
	f.setFail("Put", false)
	require.Eventually(t, func() bool { return d.rejoin.confirmedAt.Load() > 0 }, heartbeatRetry+2*time.Second, 50*time.Millisecond,
		"the retry after the store recovered was not confirmed")
}

// countingPutKV counts heartbeat writes.
type countingPutKV struct {
	jetstream.KeyValue

	n atomic.Int64
}

func (k *countingPutKV) Put(ctx context.Context, key string, value []byte) (uint64, error) {
	k.n.Add(1)
	return k.KeyValue.Put(ctx, key, value)
}

// staleHeartbeatStore is a second JetStream server that holds an old copy of
// node's heartbeat, as a deposed or lagging server does.
func staleHeartbeatStore(t *testing.T, bucket, node string, at time.Time) jetstream.JetStream {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: bucket, History: 1})
	require.NoError(t, err)
	beat := fmt.Sprintf(`{"node":%q,"timestamp":%q}`, node, at.UTC().Format(time.RFC3339))
	_, err = kv.Put(t.Context(), clusterv1.HeartbeatKey(node), []byte(beat))
	require.NoError(t, err)
	return js
}

// TestAClaimDoesNotActOnAStaleCopyOfALiveOwnersHeartbeat: the claim's leader
// read is answered by a server holding an old beat, while the current leader
// holds a fresh one. The check write is refused, so nothing is claimed.
func TestAClaimDoesNotActOnAStaleCopyOfALiveOwnersHeartbeat(t *testing.T) {
	s := newRecoveryStore(t)
	d, r := recoveryDaemon(t, s)
	s.put(t, "i-1", "node-dead", schedulableType(t, d))
	candidate := recoveryCandidate{record: s.load(t, "i-1"), from: "node-dead"}

	// The current leader has the owner beating now; the reader sees a copy from
	// an hour ago, behind that.
	s.beat(t, "node-dead", time.Now())
	stale := staleHeartbeatStore(t, s.m.clusterKV.Bucket(), "node-dead", time.Now().Add(-time.Hour))
	r.liveness = instancecache.NewLiveness(stale, kvstore.Config{Name: s.m.clusterKV.Bucket(), History: 1})
	state, _, _ := r.liveness.Read(t.Context(), "node-dead")
	require.Equal(t, instancecache.NodeStale, state, "the stale copy must read as stale for the test to mean anything")

	r.attempt(t.Context(), candidate)

	assert.NotContains(t, r.backoff, "i-1", "no claim, so no launch was attempted")
	assert.Equal(t, "node-dead", s.load(t, "i-1").Status.LastNode, "a stale copy took the instance from a live owner")
	assertVMNotPresent(t, d, "i-1")
}

// TestLastSeenDoesNotReportAStaleCopyOfALiveNode: the leader read is answered
// first by a server holding an old beat while the store has a fresh one.
func TestLastSeenDoesNotReportAStaleCopyOfALiveNode(t *testing.T) {
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: clusterv1.ClusterStateBucket, History: 1})
	require.NoError(t, err)
	node := "uefi-holder"
	fresh := fmt.Sprintf(`{"node":%q,"timestamp":%q}`, node, time.Now().UTC().Format(time.RFC3339))
	for range 3 {
		_, err = kv.Put(t.Context(), clusterv1.HeartbeatKey(node), []byte(fresh))
		require.NoError(t, err)
	}

	// The stale server answers every read of this node's heartbeat at once,
	// direct or from the leader, with an hour-old beat at revision 1.
	staleConn, err := nats.Connect(nc.ConnectedUrl())
	require.NoError(t, err)
	t.Cleanup(staleConn.Close)
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	oldBeat := fmt.Sprintf(`{"node":%q,"timestamp":%q}`, node, old)
	_, err = staleConn.Subscribe("$JS.API.DIRECT.GET.KV_"+clusterv1.ClusterStateBucket+".>", func(m *nats.Msg) {
		r := nats.NewMsg(m.Reply)
		r.Header.Set("Nats-Sequence", "1")
		r.Header.Set("Nats-Subject", "$KV."+clusterv1.ClusterStateBucket+"."+clusterv1.HeartbeatKey(node))
		r.Header.Set("Nats-Time-Stamp", old)
		r.Header.Set("Nats-Stream", "KV_"+clusterv1.ClusterStateBucket)
		r.Data = []byte(oldBeat)
		_ = staleConn.PublishMsg(r)
	})
	require.NoError(t, err)
	_, err = staleConn.Subscribe("$JS.API.STREAM.MSG.GET.KV_"+clusterv1.ClusterStateBucket, func(m *nats.Msg) {
		if strings.Contains(string(m.Data), node) {
			_ = m.Respond([]byte(fmt.Sprintf(`{"type":"io.nats.jetstream.api.v1.stream_msg_get_response","message":{"subject":%q,"seq":1,"data":%q,"time":%q}}`,
				"$KV."+clusterv1.ClusterStateBucket+"."+clusterv1.HeartbeatKey(node), base64.StdEncoding.EncodeToString([]byte(oldBeat)), old)))
		}
	})
	require.NoError(t, err)
	require.NoError(t, staleConn.Flush())

	seen, found, err := clusterHeartbeats{kv: kv, js: js}.LastSeen(t.Context(), node)
	if err == nil {
		assert.True(t, found && clusterv1.LiveAt(seen, time.Now()), "a live node was reported dead from a stale copy: seen %s found %v", seen, found)
	}
}


// splitCluster is three in-process servers routed to each other.
func splitCluster(t *testing.T) []*server.Server {
	t.Helper()
	seed := []*url.URL{{Scheme: "nats", Host: "127.0.0.1:1"}}
	var servers []*server.Server
	for i := range 3 {
		opts := &server.Options{
			ServerName: fmt.Sprintf("split-%d", i), Host: "127.0.0.1", Port: server.RANDOM_PORT,
			JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
			Cluster: server.ClusterOpts{Name: "split", Host: "127.0.0.1", Port: server.RANDOM_PORT},
			Routes:  seed,
		}
		ns, err := server.NewServer(opts)
		require.NoError(t, err)
		ns.Start()
		require.True(t, ns.ReadyForConnections(10*time.Second))
		t.Cleanup(ns.Shutdown)
		if i == 0 {
			seed = []*url.URL{{Scheme: "nats", Host: ns.ClusterAddr().String()}}
		}
		servers = append(servers, ns)
	}
	return servers
}

// TestAHeartbeatNeedsAQuorumWhicheverServerCarriesIt: the shared connection
// is on server A and the heartbeat connection on B, as after an asymmetric
// reconnect. With B and C down no quorum is left, and no heartbeat counts.
func TestAHeartbeatNeedsAQuorumWhicheverServerCarriesIt(t *testing.T) {
	clustersize.RedeclareForTest(t, 3)
	servers := splitCluster(t)
	nc, err := nats.Connect(servers[0].ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	jsm, err := NewJetStreamManager(nc)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return jsm.InitClusterStateBucket() == nil }, 60*time.Second, 200*time.Millisecond)
	hb, err := nats.Connect(servers[1].ClientURL()+","+servers[0].ClientURL(), nats.DontRandomize(), nats.MaxReconnects(-1), nats.ReconnectWait(50*time.Millisecond))
	require.NoError(t, err)
	t.Cleanup(hb.Close)
	require.NoError(t, jsm.SetHeartbeatConn(hb))

	d := heartbeatDaemon(t, "split-node")
	d.jsManager = jsm
	require.Eventually(t, func() bool { return d.publishHeartbeat() }, 30*time.Second, 200*time.Millisecond,
		"a heartbeat through B with all three servers up was not acknowledged")

	servers[2].Shutdown()
	require.Eventually(t, func() bool { return d.publishHeartbeat() }, 30*time.Second, 200*time.Millisecond,
		"A and B hold a quorum, so a heartbeat through B counts")

	servers[1].Shutdown()
	require.Eventually(t, func() bool { return hb.ConnectedUrl() == servers[0].ClientURL() }, 10*time.Second, 50*time.Millisecond)
	for range 3 {
		assert.False(t, d.publishHeartbeat(), "a heartbeat with no quorum must not count")
	}
}
