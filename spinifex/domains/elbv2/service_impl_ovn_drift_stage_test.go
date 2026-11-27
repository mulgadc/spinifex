//test:in-package — the stage source wraps the unexported projectOVNFixture and the package
//ovnCreateHarness.

package elbv2

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/mock"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixtureNLBSource gives the network stage the projection of one named load
// balancer as the network contract, so the stage sees no ELBv2 record.
type fixtureNLBSource struct {
	svc       *ELBv2ServiceImpl
	arn       string
	accountID string
}

var _ reconcile.NLBSource = (*fixtureNLBSource)(nil)

func (s *fixtureNLBSource) NLBCandidate(ctx context.Context) (*reconcile.NLBCandidate, error) {
	c, err := s.svc.projectOVNFixture(ctx, s.arn, s.accountID)
	if err != nil || c == nil {
		return nil, err
	}
	targets := make([]reconcile.NLBTarget, 0, len(c.Targets))
	for _, t := range c.Targets {
		targets = append(targets, reconcile.NLBTarget{InstanceID: t.InstanceID, Port: t.Port})
	}
	return &reconcile.NLBCandidate{
		AccountID: c.AccountID, Region: c.Region, LoadBalancerID: c.LoadBalancerID,
		VpcID: c.VpcID, SubnetID: c.SubnetID, OwnerRevision: c.OwnerRevision,
		AllocationToken: c.AllocationToken, VIP: c.VIP,
		ListenerArn: c.ListenerArn, ListenerPort: c.ListenerPort,
		TargetGroupArn: c.TargetGroupArn, TargetPort: c.TargetPort, Digest: c.Digest,
		Targets: targets, SecurityGroups: c.SecurityGroups,
	}, nil
}

// nlbRecorder keeps the candidates the stage observes, in memory only.
type nlbRecorder struct{ seen chan reconcile.NLBCandidate }

var _ reconcile.NLBObserver = (*nlbRecorder)(nil)

func (r *nlbRecorder) ObserveNLB(_ context.Context, c reconcile.NLBCandidate) { r.seen <- c }

// warmSync opens the sync bucket, as the daemon's earlier lease users have by
// the time the selected stage runs, so its first pass is not the cold one.
func (h *ovnCreateHarness) warmSync() {
	h.t.Helper()
	_, err := kvstore.OpenSyncBucket(h.js).KV(h.t.Context())
	require.NoError(h.t, err)
}

// networkReconciler is the concrete network reconciler over an in-memory OVN,
// with the load balancer stage selected.
func networkReconciler(t *testing.T, stage *reconcile.NLBStage) reconcile.Reconciler {
	t.Helper()
	return networkReconcilerOn(t, mock.New(), stage)
}

func networkReconcilerOn(t *testing.T, m *mock.Client, stage *reconcile.NLBStage) reconcile.Reconciler {
	t.Helper()
	nat, err := policy.NewNATManager(m, policy.NATModeDistributed)
	require.NoError(t, err)
	routes := policy.NewRouteManager(m)
	igw, err := external.NewIGWManager(external.IGWManagerConfig{
		OVN: m, Routes: routes, NAT: nat, Allocator: external.LinkLocalAllocator{}, NATMode: policy.NATModeDistributed,
	})
	require.NoError(t, err)
	rec, err := reconcile.New(reconcile.Config{
		OVN: m, SG: policy.NewSecurityGroupManager(m, policy.EgressPolicy{}), NAT: nat, Routes: routes, IGW: igw,
		Topology: topology.NewLiveManager(m), LocalAZ: "us-east-1a", NodeHostname: "test-host", NLB: stage,
	})
	require.NoError(t, err)
	return rec
}

// ovnState is a detached copy of the in-memory OVN rows and write counters, with
// the number of candidates the stage had observed when it was taken.
type ovnState struct {
	rows     string
	routers  []string
	counters map[string]int
	observed int
}

func snapshotOVN(t *testing.T, m *mock.Client) ovnState {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	rows, err := json.Marshal(map[string]any{
		"switches": m.Switches, "ports": m.Ports, "routers": m.Routers, "routerPorts": m.RouterPorts,
		"dhcp": m.DHCPOpts, "nats": m.NATs, "routes": m.StaticRoutes, "policies": m.LRPolicies,
		"portGroups": m.PortGroups, "acls": m.ACLs, "chassis": m.GatewayChassis, "addressSets": m.AddressSets,
	})
	assert.NoError(t, err)
	routers := make([]string, 0, len(m.Routers))
	for name := range m.Routers {
		routers = append(routers, name)
	}
	return ovnState{rows: string(rows), routers: routers, counters: map[string]int{
		"UpdateLogicalSwitchPort": m.UpdateLogicalSwitchPortCalls, "UpdateLogicalRouterPort": m.UpdateLogicalRouterPortCalls,
		"SetGatewayChassis": m.SetGatewayChassisCalls, "DeleteGatewayChassis": m.DeleteGatewayChassisCalls,
		"UpdateGatewayChassisPriority": m.UpdateGatewayChassisPriorityCalls, "AddACL": m.AddACLCalls,
		"ClearACL": m.ClearACLCalls, "ReplaceACL": m.ReplaceACLCalls, "EnsurePeeringLink": m.EnsurePeeringLinkCalls,
		"EnsureTransitGatewayLink": m.EnsureTransitGatewayLinkWrites,
	}}
}

// snapshotSource snapshots the OVN at the first candidate read of each pass,
// after the ordinary stages, and edits the candidate at read refuse.
type snapshotSource struct {
	reconcile.NLBSource

	t       *testing.T
	ovn     *mock.Client
	seen    chan reconcile.NLBCandidate
	refuse  int
	snaps   chan ovnState
	refused chan struct{}

	mu    sync.Mutex
	reads int
}

func (s *snapshotSource) NLBCandidate(ctx context.Context) (*reconcile.NLBCandidate, error) {
	s.mu.Lock()
	s.reads++
	n := s.reads
	s.mu.Unlock()
	if n%2 == 1 {
		state := snapshotOVN(s.t, s.ovn)
		state.observed = len(s.seen)
		select {
		case s.snaps <- state:
		default:
		}
	}
	c, err := s.NLBSource.NLBCandidate(ctx)
	if err == nil && c != nil && n == s.refuse {
		c.ListenerPort++
		close(s.refused)
	}
	return c, err
}

// snapshotObserver snapshots the OVN when the stage observes a candidate, which
// is the last step of an accepted pass.
type snapshotObserver struct {
	*nlbRecorder

	t   *testing.T
	ovn *mock.Client
	at  chan ovnState
}

var _ reconcile.NLBObserver = (*snapshotObserver)(nil)

func (o *snapshotObserver) ObserveNLB(ctx context.Context, c reconcile.NLBCandidate) {
	state := snapshotOVN(o.t, o.ovn)
	state.observed = len(o.seen)
	select {
	case o.at <- state:
	default:
	}
	o.nlbRecorder.ObserveNLB(ctx, c)
}

func TestOVNFixtureProjection_ElectedDriftPassObservesTheCandidate(t *testing.T) {
	h := newOVNCreateHarness(t)
	p := h.projected(true)
	h.restart()
	h.openVIPs()
	want, err := h.svc.projectOVNFixture(t.Context(), p.root.LoadBalancerArn, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, want)

	m := mock.New()
	obs := &snapshotObserver{nlbRecorder: &nlbRecorder{seen: make(chan reconcile.NLBCandidate, 8)}, t: t, ovn: m, at: make(chan ovnState, 8)}
	src := &snapshotSource{
		NLBSource: &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID},
		t:         t, ovn: m, seen: obs.seen, refuse: 4, snaps: make(chan ovnState, 8), refused: make(chan struct{}),
	}
	lease := reconcile.NewLeaderLease(kvstore.OpenSyncBucket(h.js), reconcile.KeyVPCDReconcile, "vpcd-a")
	h.warmSync()
	trigger, stop := h.drift(networkReconcilerOn(t, m, &reconcile.NLBStage{Source: src, Observer: obs}), lease)

	// Pass 1 snapshots at read 1 and at its observation. Pass 2, at least the
	// drift floor later, snapshots at read 3 and its re-read differs.
	trigger <- struct{}{}
	var reads []ovnState
	deadline := time.After(2 * intentDeadline)
	for len(reads) < 2 {
		select {
		case state := <-src.snaps:
			reads = append(reads, state)
			trigger <- struct{}{}
		case <-deadline:
			t.Fatalf("the elected passes took %d of 2 snapshots", len(reads))
		}
	}
	select {
	case <-src.refused:
	case <-deadline:
		t.Fatal("pass 2 did not re-read its candidate")
	}
	stop()
	refused := snapshotOVN(t, m)
	refused.observed = len(obs.seen)
	require.Len(t, obs.at, 1, "only pass 1 observed a candidate")
	observed := <-obs.at

	// Each stage interval runs from the first read to the end of that stage.
	base, second := reads[0], reads[1]
	assert.Contains(t, base.routers, "vpc-"+h.vpcID, "the ordinary stages built the VPC router first")
	assert.Equal(t, 0, observed.observed)
	assert.Equal(t, base.rows, observed.rows, "an observed candidate writes no OVN row")
	assert.Equal(t, base.counters, observed.counters)
	assert.Equal(t, 1, second.observed)
	assert.Equal(t, 1, refused.observed, "pass 2 observed no changed candidate")
	assert.Equal(t, second.rows, refused.rows, "a refused candidate writes no OVN row")
	assert.Equal(t, second.counters, refused.counters)

	got := <-obs.seen
	assert.Equal(t, reconcile.NLBCandidate{
		AccountID: testAccountID, Region: fixtureRegion, LoadBalancerID: p.root.LoadBalancerID,
		VpcID: h.vpcID, SubnetID: h.subnetID, OwnerRevision: 3,
		AllocationToken: p.root.LoadBalancerID, VIP: p.vip,
		ListenerArn: want.ListenerArn, ListenerPort: 80,
		TargetGroupArn: p.tgArn, TargetPort: 8080,
		Digest: fixtureDigest(want.ListenerArn, 80, p.tgArn, 8080, tuple(targetID(1), 8080), tuple(targetID(2), 9000)),
		Targets: []reconcile.NLBTarget{
			{InstanceID: targetID(1), Port: 8080}, {InstanceID: targetID(2), Port: 9000},
		},
		SecurityGroups: []string{h.groups[0]},
	}, got)
}
