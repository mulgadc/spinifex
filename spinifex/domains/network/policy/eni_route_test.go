package policy

import (
	"context"
	"net/netip"
	"slices"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/mock"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

func applianceReroute() *InterfaceReroute {
	return &InterfaceReroute{ENIID: "eni-appl", Nexthop: netip.MustParseAddr("10.0.1.20"), SubnetID: "subnet-appl"}
}

// A route compiles to a drop at its prefix priority and, while the interface
// exists, a reroute to it one above, with the same excludes.
func TestInterfaceRouteRows(t *testing.T) {
	t.Parallel()
	spec := InterfaceRouteSpec{
		RouteTableID: "rtb-b", SubnetID: "subnet-b", Dest: netip.MustParsePrefix("0.0.0.0/0"),
		Exclude: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/16"), netip.MustParsePrefix("198.51.100.0/24")},
	}
	match := `inport == "rtr-subnet-b" && ip4.dst == 0.0.0.0/0 && ip4.dst != 10.0.0.0/16 && ip4.dst != 198.51.100.0/24`
	rows := InterfaceRouteRows(spec)
	if len(rows) != 1 || rows[0].Priority != 1300 || rows[0].Action != "drop" || rows[0].Match != match {
		t.Fatalf("rows with the interface gone = %+v, want one drop at 1300 %q", rows, match)
	}

	spec.Reroute = applianceReroute()
	rows = InterfaceRouteRows(spec)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want a drop and a reroute", len(rows))
	}
	r := rows[1]
	if r.Priority != 1301 || r.Action != "reroute" || r.Match != match || !slices.Equal(r.Nexthops, []string{"10.0.1.20"}) {
		t.Errorf("reroute = %d %s %q %v", r.Priority, r.Action, r.Match, r.Nexthops)
	}
	if r.ExternalIDs["spinifex:output_port"] != "rtr-subnet-appl" || r.ExternalIDs["spinifex:eni_id"] != "eni-appl" {
		t.Errorf("reroute ids = %v", r.ExternalIDs)
	}
	for i := range rows {
		if !isInterfaceRouteRow(&rows[i]) || isPeeringRouteRow(&rows[i]) || isTransitGatewayRouteRow(&rows[i]) || isSourceDestGuardRow(&rows[i]) {
			t.Errorf("row %d must sync only under the interface predicate", i)
		}
	}

	// A subnet-CIDR destination ranks above a /16 and carries no exclude.
	inside := InterfaceRouteRows(InterfaceRouteSpec{
		RouteTableID: "rtb-b", SubnetID: "subnet-b", Dest: netip.MustParsePrefix("10.0.3.0/24"), Reroute: applianceReroute(),
	})
	if inside[0].Priority != 1348 || inside[0].Match != `inport == "rtr-subnet-b" && ip4.dst == 10.0.3.0/24` {
		t.Errorf("subnet-CIDR drop = %d %q", inside[0].Priority, inside[0].Match)
	}
}

// The entry route reaches the appliance subnet; the no-route drop takes what
// no reroute claims and leaves traffic to that subnet alone.
func TestInterfaceEntryRows(t *testing.T) {
	t.Parallel()
	route := InterfaceEntryRoute("vpc-a", *applianceReroute(), netip.MustParsePrefix("0.0.0.0/0"))
	if route.IPPrefix != "0.0.0.0/0" || route.Nexthop != "10.0.1.20" || route.OutputPort == nil || *route.OutputPort != "rtr-subnet-appl" {
		t.Errorf("entry route = %+v", route)
	}
	if route.ExternalIDs[ovn.ExternalIDENIRouteVPC] != "vpc-a" {
		t.Errorf("entry route owner = %v, want vpc-a", route.ExternalIDs)
	}
	drop := InterfaceNoRoute("vpc-a", topology.SubnetSpec{SubnetID: "subnet-appl", CIDR: netip.MustParsePrefix("10.0.1.0/24")})
	if drop.Priority != PeeringNoRoutePriority || drop.Action != "drop" ||
		drop.Match != `outport == "rtr-subnet-appl" && ip4.dst != 10.0.1.0/24` || drop.ExternalIDs[ovn.ExternalIDENIRouteVPC] != "vpc-a" {
		t.Errorf("no-route drop = %+v", drop)
	}
}

// Sync writes the wanted rows, deletes stale interface rows, and leaves a
// Transit Gateway row alone.
func TestSyncInterfaceRoutes_DeletesStaleRowsOfItsKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := mock.New()
	router := topology.VPCRouter("vpc-a")
	if err := m.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: router}); err != nil {
		t.Fatalf("CreateLogicalRouter: %v", err)
	}
	tgw := TransitGatewayRouteRows(TransitGatewayRouteSpec{RouteTableID: "rtb-c", SubnetID: "subnet-c", Dest: netip.MustParsePrefix("192.0.2.0/24")})
	if err := m.AddLogicalRouterPolicy(ctx, router, &tgw[0]); err != nil {
		t.Fatalf("seed TGW row: %v", err)
	}
	mgr := NewPeeringRouteManager(m)
	spec := InterfaceRouteSpec{RouteTableID: "rtb-b", SubnetID: "subnet-b", Dest: netip.MustParsePrefix("0.0.0.0/0"), Reroute: applianceReroute()}
	if err := mgr.SyncInterfaceRoutes(ctx, "vpc-a", InterfaceRouteRows(spec)); err != nil {
		t.Fatalf("SyncInterfaceRoutes: %v", err)
	}
	spec.Reroute = nil
	if err := mgr.SyncInterfaceRoutes(ctx, "vpc-a", InterfaceRouteRows(spec)); err != nil {
		t.Fatalf("SyncInterfaceRoutes without the interface: %v", err)
	}
	rows, err := m.ListLogicalRouterPolicies(ctx, router)
	if err != nil {
		t.Fatalf("ListLogicalRouterPolicies: %v", err)
	}
	roles := map[string]int{}
	for _, p := range rows {
		roles[p.ExternalIDs[ovn.ExternalIDRole]]++
	}
	want := map[string]int{InterfaceRouteDropRole: 1, TransitGatewayRouteDropRole: 1}
	if len(roles) != len(want) || roles[InterfaceRouteDropRole] != 1 || roles[TransitGatewayRouteDropRole] != 1 {
		t.Errorf("rows by role = %v, want %v", roles, want)
	}
	if err := mgr.SyncInterfaceRoutes(ctx, "vpc-a", nil); err != nil {
		t.Fatalf("SyncInterfaceRoutes empty: %v", err)
	}
	if rows, _ = m.ListLogicalRouterPolicies(ctx, router); len(rows) != 1 || rows[0].ExternalIDs[ovn.ExternalIDRole] != TransitGatewayRouteDropRole {
		t.Errorf("rows after the route is gone = %+v, want only the TGW row", rows)
	}
}
