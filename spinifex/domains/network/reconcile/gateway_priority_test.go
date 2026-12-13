package reconcile

import (
	"context"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/mock"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// rebindPriorities runs one rebind of vpcID's gateway with the given chassis
// list and returns the priority written for each chassis.
func rebindPriorities(t *testing.T, vpcID string, chassis []string) map[string]int {
	t.Helper()
	r, m := newTestReconciler(t)
	r.chassis = chassis
	r.gatewayFence = func(write func(spread bool) error) error { return write(true) }
	ctx := context.Background()
	router := topology.VPCRouter(vpcID)
	if err := m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: router}); err != nil {
		t.Fatalf("CreateLogicalRouter: %v", err)
	}
	if err := m.CreateLogicalRouterPort(ctx, router, &nbdb.LogicalRouterPort{
		Name: topology.GatewayRouterPort(vpcID), MAC: "02:00:00:00:00:01", Networks: []string{"169.254.0.1/30"},
	}); err != nil {
		t.Fatalf("CreateLogicalRouterPort: %v", err)
	}
	if !r.rebindGatewayChassis(ctx, vpcID, "", &passResult{}) {
		t.Fatalf("rebindGatewayChassis did not converge")
	}
	return gatewayPriorities(m, vpcID)
}

func gatewayPriorities(m *mock.Client, vpcID string) map[string]int {
	prefix := topology.GatewayRouterPort(vpcID) + "-"
	out := map[string]int{}
	m.Mu.Lock()
	defer m.Mu.Unlock()
	for _, gc := range m.GatewayChassis {
		if strings.HasPrefix(gc.Name, prefix) {
			out[gc.ChassisName] = gc.Priority
		}
	}
	return out
}

// Two vpcd writers can know different chassis sets, for example when one still
// lists a stale row after a system-ID change. They must write the same priority
// for every chassis they share, or they overwrite each other on each pass.
func TestRebindGatewayChassis_WritersWithDifferentSetsAgree(t *testing.T) {
	const vpc = "vpc-0a1b2c3d4e5f60718"
	a := rebindPriorities(t, vpc, []string{"node1", "node2", "node3"})
	b := rebindPriorities(t, vpc, []string{"node3", "stale-node2", "node1", "node2"})
	for _, c := range []string{"node1", "node2", "node3"} {
		if a[c] != b[c] {
			t.Errorf("chassis %s: writer A wrote %d, writer B wrote %d", c, a[c], b[c])
		}
	}
}

// The reconcile pass must write what AttachIGW writes, or every pass moves a
// gateway that attach placed. Both run against their own fake OVN client.
func TestRebindGatewayChassis_MatchesAttachIGW(t *testing.T) {
	const vpc = "vpc-0f1e2d3c4b5a69788"
	chassis := []string{"node1", "node2", "node3", "node4"}
	rebound := rebindPriorities(t, vpc, chassis)

	m := mock.New()
	ctx := context.Background()
	if err := m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{
		Name: topology.VPCRouter(vpc), ExternalIDs: map[string]string{"spinifex:vpc_id": vpc, "spinifex:cidr": "10.0.0.0/16"},
	}); err != nil {
		t.Fatalf("CreateLogicalRouter: %v", err)
	}
	nat, err := policy.NewNATManager(m, policy.NATModeDistributed)
	if err != nil {
		t.Fatalf("NewNATManager: %v", err)
	}
	igw, err := external.NewIGWManager(external.IGWManagerConfig{
		OVN: m, Routes: policy.NewRouteManager(m), NAT: nat,
		Pool:      &external.ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24},
		Allocator: external.LinkLocalAllocator{}, Chassis: chassis, NATMode: policy.NATModeDistributed,
		FlowsBarrier: func() error { return nil },
		GatewayFence: func(write func(spread bool) error) error { return write(true) },
	})
	if err != nil {
		t.Fatalf("NewIGWManager: %v", err)
	}
	if err := igw.AttachIGW(ctx, external.IGWSpec{VPCID: vpc, InternetGatewayID: "igw-1"}); err != nil {
		t.Fatalf("AttachIGW: %v", err)
	}
	attached := gatewayPriorities(m, vpc)

	if len(attached) != len(chassis) || len(rebound) != len(chassis) {
		t.Fatalf("want a row per chassis: attach wrote %v, rebind wrote %v", attached, rebound)
	}
	for _, c := range chassis {
		if attached[c] != rebound[c] {
			t.Errorf("chassis %s: AttachIGW wrote %d, rebind wrote %d", c, attached[c], rebound[c])
		}
	}
}
