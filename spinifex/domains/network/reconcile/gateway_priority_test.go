package reconcile

import (
	"context"
	"fmt"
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
	return rebindWith(t, vpcID, chassis, true)
}

// rebindWith is rebindPriorities at a given level view: spread is level 4.
func rebindWith(t *testing.T, vpcID string, chassis []string, spread bool) map[string]int {
	t.Helper()
	r, m := newTestReconciler(t)
	r.chassis = chassis
	r.gatewayFence = func(write func(spread bool) error) error { return write(spread) }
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

// activeOf is the chassis OVN makes active: the highest priority wins.
func activeOf(prios map[string]int) string {
	best, bestPrio := "", 0
	for c, p := range prios {
		if p > bestPrio || (p == bestPrio && c < best) {
			best, bestPrio = c, p
		}
	}
	return best
}

func testVPCIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("vpc-%017x", 0x5eed0000+i*7919)
	}
	return ids
}

// One host must not be the active gateway for every VPC: prod had all 13
// active on one node, so all north-south traffic rode one 1 GbE uplink.
func TestRebindGatewayChassis_ActiveGatewaysSpreadAcrossChassis(t *testing.T) {
	chassis := []string{"node4", "node2", "node3", "node1"}
	lead := map[string]int{}
	for _, vpc := range testVPCIDs(16) {
		lead[activeOf(rebindPriorities(t, vpc, chassis))]++
	}
	for _, c := range chassis {
		if lead[c] < 1 || lead[c] > 8 {
			t.Errorf("chassis %s leads %d of 16 gateways, want 1 to 8: %v", c, lead[c], lead)
		}
	}
}

// The active chassis must not depend on the order the Southbound database
// lists the chassis in.
func TestRebindGatewayChassis_ActiveGatewayIndependentOfDiscoveryOrder(t *testing.T) {
	for _, vpc := range testVPCIDs(16) {
		a := activeOf(rebindPriorities(t, vpc, []string{"node4", "node2", "node3", "node1"}))
		b := activeOf(rebindPriorities(t, vpc, []string{"node1", "node2", "node3", "node4"}))
		if a != b {
			t.Errorf("%s: active on %s in one order and %s in the other", vpc, a, b)
		}
	}
}

// Below level 4 every gateway keeps the legacy order an older vpcd writes, so
// mixed versions never move a gateway.
func TestRebindGatewayChassis_LegacyOrderBelowSpreadLevel(t *testing.T) {
	for _, vpc := range testVPCIDs(4) {
		if got := activeOf(rebindWith(t, vpc, []string{"node4", "node2", "node3", "node1"}, false)); got != "node4" {
			t.Errorf("%s: legacy order made %s active, want the first listed chassis", vpc, got)
		}
	}
}
