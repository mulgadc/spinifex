//test:in-package — the stage source wraps the unexported projectOVNFixture
//and the package ovnCreateHarness.

package elbv2

import (
	"context"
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
	m := mock.New()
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

func TestOVNFixtureProjection_ElectedDriftPassObservesTheCandidate(t *testing.T) {
	h := newOVNCreateHarness(t)
	p := h.projected(true)
	h.restart()
	h.openVIPs()
	listenerArn := h.owner("ovn-nlb").Listener.ListenerArn

	obs := &nlbRecorder{seen: make(chan reconcile.NLBCandidate, 4)}
	src := &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}
	lease := reconcile.NewLeaderLease(kvstore.OpenSyncBucket(h.js), reconcile.KeyVPCDReconcile, "vpcd-a")
	h.warmSync()
	trigger, _ := h.drift(networkReconciler(t, &reconcile.NLBStage{Source: src, Observer: obs}), lease)
	trigger <- struct{}{}

	var got reconcile.NLBCandidate
	select {
	case got = <-obs.seen:
	case <-time.After(intentDeadline):
		t.Fatal("the elected pass observed no candidate")
	}
	assert.Equal(t, reconcile.NLBCandidate{
		AccountID: testAccountID, Region: fixtureRegion, LoadBalancerID: p.root.LoadBalancerID,
		VpcID: h.vpcID, SubnetID: h.subnetID, OwnerRevision: 3,
		AllocationToken: p.root.LoadBalancerID, VIP: p.vip,
		ListenerArn: listenerArn, ListenerPort: 80,
		TargetGroupArn: p.tgArn, TargetPort: 8080,
		Digest: fixtureDigest(listenerArn, 80, p.tgArn, 8080, tuple(targetID(1), 8080), tuple(targetID(2), 9000)),
		Targets: []reconcile.NLBTarget{
			{InstanceID: targetID(1), Port: 8080}, {InstanceID: targetID(2), Port: 9000},
		},
		SecurityGroups: []string{h.groups[0]},
	}, got)
}
