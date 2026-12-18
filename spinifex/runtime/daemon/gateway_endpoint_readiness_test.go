package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	instancecache "github.com/mulgadc/spinifex/spinifex/runtime/compute/cache"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The node reports ready only while its vpcd can capture, its gate serves
// endpoint proxies and enforces their policies, and its own prefix-list entry
// is the one every node derives.
func TestLocalGatewayEndpointsReady_FollowsLocalVpcd(t *testing.T) {
	advertised := &config.ClusterConfig{Node: "n1", Nodes: map[string]config.Config{"n1": {AdvertiseIP: "10.0.0.2"}}}
	unadvertised := &config.ClusterConfig{Node: "n1", Nodes: map[string]config.Config{
		"n1": {Predastore: config.PredastoreConfig{Host: "0.0.0.0:8443"}},
	}}
	reboundGateway := &config.ClusterConfig{Node: "n1", Nodes: map[string]config.Config{
		"n1": {AdvertiseIP: "10.0.0.2", AWSGW: config.AWSGWConfig{Host: "10.0.0.9:9999"}},
	}}
	peerOnly := &config.ClusterConfig{Node: "n1", Nodes: map[string]config.Config{
		"n1": {}, "n2": {AdvertiseIP: "10.0.0.3"},
	}}
	ready := projection.EndpointProxyStatus{Node: "n1", ProbePassed: true, GateReady: true, GateContract: 2}
	with := func(f func(*projection.EndpointProxyStatus)) *projection.EndpointProxyStatus {
		st := ready
		f(&st)
		return &st
	}
	cases := []struct {
		name    string
		reply   *projection.EndpointProxyStatus
		cluster *config.ClusterConfig
		mgmt    string
		want    bool
	}{
		{"ready", &ready, advertised, config.DefaultMgmtBridgeIP, true},
		{"no capture", with(func(s *projection.EndpointProxyStatus) { s.ProbePassed = false }), advertised, config.DefaultMgmtBridgeIP, false},
		{"gate without endpoint policies", with(func(s *projection.EndpointProxyStatus) { s.GateContract = 1 }), advertised, config.DefaultMgmtBridgeIP, false},
		{"no gate listener", with(func(s *projection.EndpointProxyStatus) { s.GateReady, s.GateContract = false, 0 }), advertised, config.DefaultMgmtBridgeIP, false},
		{"another node answered", with(func(s *projection.EndpointProxyStatus) { s.Node = "n2" }), advertised, config.DefaultMgmtBridgeIP, false},
		{"refused", with(func(s *projection.EndpointProxyStatus) { s.Error = "no" }), advertised, config.DefaultMgmtBridgeIP, false},
		{"vpcd silent", nil, advertised, config.DefaultMgmtBridgeIP, false},
		{"entry only at the bridge address", &ready, unadvertised, config.DefaultMgmtBridgeIP, false},
		{"no entry of its own in either derivation", &ready, peerOnly, "", false},
		{"gateway bound away from its advertise address", &ready, reboundGateway, config.DefaultMgmtBridgeIP, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, nc := testutil.StartTestNATS(t)
			if tc.reply != nil {
				sub, err := nc.Subscribe(projection.EndpointProxyStatusSubject("n1"), func(m *nats.Msg) {
					data, _ := json.Marshal(tc.reply)
					_ = m.Respond(data)
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = sub.Unsubscribe() })
			}
			d := &Daemon{node: "n1", natsConn: nc, clusterConfig: tc.cluster, mgmtBridgeIP: tc.mgmt}
			assert.Equal(t, tc.want, d.localGatewayEndpointsReady())
		})
	}
}

func TestLocalGatewayEndpointsReady_NoNATSIsNotReady(t *testing.T) {
	t.Parallel()
	d := &Daemon{node: "n1"}
	assert.False(t, d.localGatewayEndpointsReady())
}

// The demux matches the gossiped derivation, so a node rebound away from its
// advertise address demuxes the addresses vpcd captures.
func TestEndpointEntries_AreTheGossipedDerivation(t *testing.T) {
	t.Parallel()
	cc := &config.ClusterConfig{Node: "n1", Nodes: map[string]config.Config{
		"n1": {Predastore: config.PredastoreConfig{Host: "0.0.0.0:8443"}},
		"n2": {AdvertiseIP: "10.0.0.3", Predastore: config.PredastoreConfig{Host: "0.0.0.0:8443"}},
	}}
	d := &Daemon{node: "n1", clusterConfig: cc, mgmtBridgeIP: config.DefaultMgmtBridgeIP}
	got := d.endpointEntries()
	require.Len(t, got, 1, "the node's own bridge entry is not listed")
	assert.Equal(t, "10.0.0.3", got[0].Addr().String())
}

// Gateway endpoints are offered only while every configured node has a
// current heartbeat reporting ready.
func TestAllGatewayEndpointsReady(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	beat := func(age time.Duration, ready bool) *Heartbeat {
		return &Heartbeat{Timestamp: now.Add(-age).Format(time.RFC3339), Build: "v1.27.0", GatewayEndpointsReady: ready}
	}
	fresh := beat(5*time.Second, true)
	cases := []struct {
		name  string
		beats map[string]*Heartbeat
		err   error
		want  bool
	}{
		{name: "every node ready", beats: map[string]*Heartbeat{"n1": fresh, "n2": fresh}, want: true},
		{name: "one node not ready", beats: map[string]*Heartbeat{"n1": fresh, "n2": beat(5*time.Second, false)}},
		{name: "one node stale", beats: map[string]*Heartbeat{"n1": fresh, "n2": beat(instancecache.NodeStaleAfter+time.Second, true)}},
		{name: "one node without a heartbeat", beats: map[string]*Heartbeat{"n1": fresh}},
		{name: "a heartbeat unreadable", beats: map[string]*Heartbeat{"n1": fresh}, err: errors.New("no quorum")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			read := func(_ context.Context, node string) (*Heartbeat, error) {
				if h, ok := tc.beats[node]; ok {
					return h, nil
				}
				if tc.err != nil {
					return nil, tc.err
				}
				return nil, jetstream.ErrKeyNotFound
			}
			got, _, err := allGatewayEndpointsReady(t.Context(), read, []string{"n1", "n2"}, now)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, got)
		})
	}
	got, _, err := allGatewayEndpointsReady(t.Context(), nil, nil, now)
	require.NoError(t, err)
	assert.False(t, got, "a formation with no configured node offers nothing")
}

// A ready result holds only until its oldest heartbeat goes stale, so a
// request never reads readiness older than its evidence.
func TestAllGatewayEndpointsReady_HoldsUntilTheOldestHeartbeatIsStale(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	read := func(_ context.Context, node string) (*Heartbeat, error) {
		age := map[string]time.Duration{"n1": 2 * time.Second, "n2": 20 * time.Second}[node]
		return &Heartbeat{Timestamp: now.Add(-age).Format(time.RFC3339), GatewayEndpointsReady: true}, nil
	}
	ready, until, err := allGatewayEndpointsReady(t.Context(), read, []string{"n1", "n2"}, now)
	require.NoError(t, err)
	require.True(t, ready)

	var r formationReadiness
	r.set(ready, until)
	assert.True(t, r.holds(now.Add(instancecache.NodeStaleAfter-21*time.Second)))
	assert.False(t, r.holds(now.Add(instancecache.NodeStaleAfter-20*time.Second)), "n2's heartbeat is stale by then")
	assert.False(t, (&formationReadiness{}).holds(now), "nothing is ready before the first evaluation")
}
