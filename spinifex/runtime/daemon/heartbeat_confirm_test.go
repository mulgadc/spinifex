package daemon

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"sync/atomic"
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
	shortHeartbeatTimings(t)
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

// staleBeatEntry is an old heartbeat as a lagging replica returns it.
type staleBeatEntry struct {
	jetstream.KeyValueEntry

	value []byte
	rev   uint64
}

func (e staleBeatEntry) Value() []byte    { return e.value }
func (e staleBeatEntry) Revision() uint64 { return e.rev }

// staleReadKV answers every direct read with the old beat.
type staleReadKV struct {
	jetstream.KeyValue

	entry staleBeatEntry
}

func (k staleReadKV) Get(context.Context, string) (jetstream.KeyValueEntry, error) {
	return k.entry, nil
}

// TestLastSeenDoesNotReportAStaleCopyOfALiveNode: the direct read and the
// leader read both return an hour-old beat, as from a lagging replica and a
// deposed leader, while the current leader holds a fresh one. The check write
// is refused, so LastSeen reports an error and no claim is taken over; the
// start path's refusal on that error is ADR-0003:S7's "heartbeat unreadable".
func TestLastSeenDoesNotReportAStaleCopyOfALiveNode(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: clusterv1.ClusterStateBucket, History: 1})
	require.NoError(t, err)
	node := "uefi-holder"
	beat := func(at time.Time) []byte {
		return []byte(fmt.Sprintf(`{"node":%q,"timestamp":%q}`, node, at.UTC().Format(time.RFC3339)))
	}
	old, err := kv.Put(t.Context(), clusterv1.HeartbeatKey(node), beat(time.Now().Add(-time.Hour)))
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), clusterv1.HeartbeatKey(node), beat(time.Now()))
	require.NoError(t, err)

	stale := staleBeatEntry{value: beat(time.Now().Add(-time.Hour)), rev: old}
	h := clusterHeartbeats{
		kv: staleReadKV{KeyValue: kv, entry: stale},
		js: js,
		leaderRead: func(context.Context, jetstream.JetStream, string, kvstore.MsgGetRequest) (*jetstream.RawStreamMsg, error) {
			return &jetstream.RawStreamMsg{Sequence: old, Data: stale.value}, nil
		},
	}
	_, _, err = h.LastSeen(t.Context(), node, time.Now())
	require.ErrorIs(t, err, kvstore.ErrChanged, "a stale copy of a live node's heartbeat was not refused")

	// The same old beat, when it really is the latest, is confirmed and counts.
	h.kv = kv
	fresh, err := kv.Put(t.Context(), clusterv1.HeartbeatKey(node), stale.value)
	require.NoError(t, err)
	h.leaderRead = func(context.Context, jetstream.JetStream, string, kvstore.MsgGetRequest) (*jetstream.RawStreamMsg, error) {
		return &jetstream.RawStreamMsg{Sequence: fresh, Data: stale.value}, nil
	}
	seen, found, err := h.LastSeen(t.Context(), node, time.Now())
	require.NoError(t, err)
	assert.True(t, found)
	assert.False(t, clusterv1.LiveAt(seen, time.Now()), "a confirmed hour-old beat is stale")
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
	// A bucket created before the meta leader is elected waits out its timeout.
	require.Eventually(t, func() bool {
		return slices.ContainsFunc(servers, (*server.Server).JetStreamIsLeader)
	}, 30*time.Second, 20*time.Millisecond, "no JetStream meta leader was elected")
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

	last := d.rejoin.confirmedAt.Load()
	servers[1].Shutdown()
	require.Eventually(t, func() bool { return hb.ConnectedUrl() == servers[0].ClientURL() }, 10*time.Second, 50*time.Millisecond)
	shortHeartbeatTimings(t)
	gap := d.rejoin.unconfirmedFor(time.Now())
	for range 3 {
		assert.False(t, d.publishHeartbeat(), "a heartbeat with no quorum must not count")
	}
	assert.Equal(t, last, d.rejoin.confirmedAt.Load(), "a failed heartbeat moved the fence clock")
	assert.Greater(t, d.rejoin.unconfirmedFor(time.Now()), gap, "the fence clock did not keep running without a quorum")
}
