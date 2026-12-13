package reconcile

import (
	"context"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/mock"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// rebindPriorities runs one rebind of vpcID's gateway with the given chassis
// list and returns the priority written for each chassis.
func rebindPriorities(t *testing.T, vpcID string, chassis []string) map[string]int {
	t.Helper()
	r, m := newTestReconciler(t)
	r.chassis = chassis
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
// gateway that attach placed.
func TestRebindGatewayChassis_MatchesAttachPriorities(t *testing.T) {
	const vpc = "vpc-0f1e2d3c4b5a69788"
	got := rebindPriorities(t, vpc, []string{"node1", "node2", "node3", "node4"})
	for c, p := range got {
		if want := topology.GatewayChassisPriority(vpc, c); p != want {
			t.Errorf("chassis %s: rebind wrote %d, attach writes %d", c, p, want)
		}
	}
}
