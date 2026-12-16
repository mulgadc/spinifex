package reconcile

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"

	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/mock"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// applianceIntent is vpc-a with the appliance eni-a in subnet-a and the
// private subnet-b with host eni-b, whose table routes dest to eni-a.
func applianceIntent(t *testing.T, dest string) IntentState {
	t.Helper()
	intent := freshIntent(t)
	port := intent.Ports["eni-a"]
	port.SourceDestCheckDisabled = true
	intent.Ports["eni-a"] = port
	intent.Subnets["subnet-b"] = topology.SubnetSpec{SubnetID: "subnet-b", VPCID: "vpc-a", CIDR: netip.MustParsePrefix("10.0.2.0/24")}
	mac, _ := net.ParseMAC("02:00:00:00:00:02")
	intent.Ports["eni-b"] = topology.PortSpec{PortID: "eni-b", SubnetID: "subnet-b", VPCID: "vpc-a",
		PrivateIP: netip.MustParseAddr("10.0.2.10"), MAC: mac, SGIDs: []string{"sg-a"}}
	intent.ENIRoutes = loadInterfaceRoutes(intent.VPCs, intent.Subnets, []ec2routetable.RouteTableRecord{
		{RouteTableId: "rtb-main", VpcId: "vpc-a", IsMain: true},
		applianceTable("rtb-b", "subnet-b", dest, "eni-a"),
	})
	return intent
}

func applianceTable(id, subnetID, dest, eniID string) ec2routetable.RouteTableRecord {
	return ec2routetable.RouteTableRecord{
		RouteTableId: id, VpcId: "vpc-a",
		Associations: []ec2routetable.AssociationRecord{{SubnetId: subnetID}},
		Routes:       []ec2routetable.RouteRecord{{DestinationCidrBlock: dest, NetworkInterfaceId: eniID}},
	}
}

// reroutes lists each interface reroute as "<subnet> -> <nexthop>".
func reroutes(t *testing.T, m *mock.Client) []string {
	t.Helper()
	var out []string
	for _, p := range policiesWith(t, m, topology.VPCRouter("vpc-a"), policy.InterfaceRerouteRole) {
		out = append(out, p.ExternalIDs["spinifex:subnet"]+" -> "+p.Nexthops[0])
	}
	slices.Sort(out)
	return out
}

// noRouteDrops lists the match of each interface no-route drop.
func noRouteDrops(t *testing.T, m *mock.Client) []string {
	t.Helper()
	var out []string
	for _, p := range policiesWith(t, m, topology.VPCRouter("vpc-a"), policy.InterfaceNoRouteRole) {
		out = append(out, p.Match)
	}
	slices.Sort(out)
	return out
}

// In a VPC with no internet gateway the route gets its reroute, an entry
// route and a no-route drop. With the interface gone only the drop row stays,
// and with the route gone nothing stays.
func TestApplyInterfaceRoutes_FollowsTheInterface(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	router := topology.VPCRouter("vpc-a")
	intent := applianceIntent(t, "0.0.0.0/0")
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := reroutes(t, m); !slices.Equal(got, []string{"subnet-b -> 10.0.1.10"}) {
		t.Errorf("reroutes = %v", got)
	}
	drops := policiesWith(t, m, router, policy.InterfaceRouteDropRole)
	if len(drops) != 1 || drops[0].Priority != 1300 || drops[0].Match != `inport == "rtr-subnet-b" && ip4.dst == 0.0.0.0/0 && ip4.dst != 10.0.0.0/16` {
		t.Errorf("drops = %+v", drops)
	}
	if got := routesWith(t, m, router, policy.InterfaceEntryRole); !slices.Equal(got, []string{"0.0.0.0/0 via 10.0.1.10"}) {
		t.Errorf("entry routes = %v", got)
	}
	if got := noRouteDrops(t, m); !slices.Equal(got, []string{`outport == "rtr-subnet-a" && ip4.dst != 10.0.1.0/24`}) {
		t.Errorf("no-route drops = %v", got)
	}
	writes := m.SyncInterfaceRouteEntriesWrites
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile steady: %v", err)
	}
	if m.SyncInterfaceRouteEntriesWrites != writes {
		t.Errorf("steady pass rewrote the entry rows: %d writes, want %d", m.SyncInterfaceRouteEntriesWrites, writes)
	}

	// The ENI delete path removes the port, then the record.
	if err := rec.topology.DeletePort(ctx, intent.Ports["eni-a"]); err != nil {
		t.Fatalf("DeletePort: %v", err)
	}
	delete(intent.Ports, "eni-a")
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile without the interface: %v", err)
	}
	if got := reroutes(t, m); len(got) != 0 {
		t.Errorf("reroutes with the interface gone = %v, want none", got)
	}
	if got := policiesWith(t, m, router, policy.InterfaceRouteDropRole); len(got) != 1 {
		t.Errorf("drops with the interface gone = %d, want 1", len(got))
	}
	if got := routesWith(t, m, router, policy.InterfaceEntryRole); len(got) != 0 {
		t.Errorf("entry routes with the interface gone = %v, want none", got)
	}
	if got := noRouteDrops(t, m); len(got) != 0 {
		t.Errorf("no-route drops with the interface gone = %v, want none", got)
	}

	intent.ENIRoutes = nil
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile without the route: %v", err)
	}
	if got := policiesWith(t, m, router, policy.InterfaceRouteDropRole); len(got) != 0 {
		t.Errorf("drops with the route gone = %d, want none", len(got))
	}
}

// The internet gateway's default route already takes outside destinations to
// the policy stage, so a VPC with one gets no entry route; the reroute stays.
// A subnet-CIDR destination is connected and gets none either.
func TestApplyInterfaceRoutes_EntryOnlyWithoutGateway(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	rec, m := newTestReconciler(t)
	intent := applianceIntent(t, "0.0.0.0/0")
	intent.IGWs["vpc-a"] = external.IGWSpec{VPCID: "vpc-a", InternetGatewayID: "igw-a"}
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile with gateway: %v", err)
	}
	router := topology.VPCRouter("vpc-a")
	if got := routesWith(t, m, router, policy.InterfaceEntryRole); len(got) != 0 {
		t.Errorf("entry routes with a gateway = %v, want none", got)
	}
	if got := noRouteDrops(t, m); len(got) != 0 {
		t.Errorf("no-route drops with a gateway = %v, want none", got)
	}
	if got := reroutes(t, m); !slices.Equal(got, []string{"subnet-b -> 10.0.1.10"}) {
		t.Errorf("reroutes with a gateway = %v", got)
	}

	rec, m = newTestReconciler(t)
	intent = applianceIntent(t, "10.0.1.0/24")
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile subnet-CIDR route: %v", err)
	}
	if got := routesWith(t, m, router, policy.InterfaceEntryRole); len(got) != 0 {
		t.Errorf("entry routes for a subnet-CIDR route = %v, want none", got)
	}
	if got := reroutes(t, m); !slices.Equal(got, []string{"subnet-b -> 10.0.1.10"}) {
		t.Errorf("subnet-CIDR reroutes = %v", got)
	}
}

// Two tables route one destination to two appliances: each subnet reroutes to
// its own, and the appliance with the lowest ID gives the one entry route.
func TestApplyInterfaceRoutes_LowestInterfaceGivesTheEntry(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	router := topology.VPCRouter("vpc-a")
	intent := applianceIntent(t, "0.0.0.0/0")
	mac, _ := net.ParseMAC("02:00:00:00:00:03")
	intent.Subnets["subnet-c"] = topology.SubnetSpec{SubnetID: "subnet-c", VPCID: "vpc-a", CIDR: netip.MustParsePrefix("10.0.3.0/24")}
	intent.Subnets["subnet-d"] = topology.SubnetSpec{SubnetID: "subnet-d", VPCID: "vpc-a", CIDR: netip.MustParsePrefix("10.0.4.0/24")}
	intent.Ports["eni-c"] = topology.PortSpec{PortID: "eni-c", SubnetID: "subnet-c", VPCID: "vpc-a",
		PrivateIP: netip.MustParseAddr("10.0.3.10"), MAC: mac, SGIDs: []string{"sg-a"}, SourceDestCheckDisabled: true}
	intent.ENIRoutes = loadInterfaceRoutes(intent.VPCs, intent.Subnets, []ec2routetable.RouteTableRecord{
		{RouteTableId: "rtb-main", VpcId: "vpc-a", IsMain: true},
		applianceTable("rtb-d", "subnet-d", "0.0.0.0/0", "eni-c"),
		applianceTable("rtb-b", "subnet-b", "0.0.0.0/0", "eni-a"),
	})
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := reroutes(t, m); !slices.Equal(got, []string{"subnet-b -> 10.0.1.10", "subnet-d -> 10.0.3.10"}) {
		t.Errorf("reroutes = %v", got)
	}
	if got := routesWith(t, m, router, policy.InterfaceEntryRole); !slices.Equal(got, []string{"0.0.0.0/0 via 10.0.1.10"}) {
		t.Errorf("entry routes = %v, want one from eni-a", got)
	}
	if got := noRouteDrops(t, m); !slices.Equal(got, []string{`outport == "rtr-subnet-a" && ip4.dst != 10.0.1.0/24`}) {
		t.Errorf("no-route drops = %v", got)
	}

	// With eni-a gone the next appliance gives the entry route.
	delete(intent.Ports, "eni-a")
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile without eni-a: %v", err)
	}
	if got := routesWith(t, m, router, policy.InterfaceEntryRole); !slices.Equal(got, []string{"0.0.0.0/0 via 10.0.3.10"}) {
		t.Errorf("entry routes without eni-a = %v, want one from eni-c", got)
	}
	if got := noRouteDrops(t, m); !slices.Equal(got, []string{`outport == "rtr-subnet-c" && ip4.dst != 10.0.3.0/24`}) {
		t.Errorf("no-route drops without eni-a = %v", got)
	}
}

// An incomplete intent can hide the appliance, so the stage keeps every row.
func TestApplyInterfaceRoutes_IncompleteIntentChangesNothing(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	intent := applianceIntent(t, "0.0.0.0/0")
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	delete(intent.Ports, "eni-a")
	intent.TopologyIncomplete = errors.New("1 topology record(s) unusable")
	actual, err := scanActual(ctx, rec.ovn)
	if err != nil {
		t.Fatalf("scanActual: %v", err)
	}
	rec.applyInterfaceRoutes(ctx, intent, actual, &passResult{})
	if got := reroutes(t, m); len(got) != 1 {
		t.Errorf("reroutes after an incomplete read = %v, want the one kept", got)
	}
	if got := routesWith(t, m, topology.VPCRouter("vpc-a"), policy.InterfaceEntryRole); len(got) != 1 {
		t.Errorf("entry routes after an incomplete read = %v, want the one kept", got)
	}
}

// A failed sync fails the pass under its own class.
func TestApplyInterfaceRoutes_SyncFailureFailsThePass(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	intent := applianceIntent(t, "0.0.0.0/0")
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	m.SyncInterfaceRouteEntriesErr = errors.New("ovsdb transact failed")
	actual, err := scanActual(ctx, rec.ovn)
	if err != nil {
		t.Fatalf("scanActual: %v", err)
	}
	res := &passResult{}
	rec.applyInterfaceRoutes(ctx, intent, actual, res)
	if len(res.failures) != 1 || res.failures[0].class != classENIRoute {
		t.Errorf("failures = %+v, want one %s", res.failures, classENIRoute)
	}
}
