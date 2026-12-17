package reconcile

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"testing"

	"github.com/mulgadc/spinifex/internal/testkit"
	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	ec2vpcendpoint "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	svc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpointservice"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/mock"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
)

// gwlbIntent is vpc-a with the node of lb1 in subnet-a and endpoint vpce-1,
// interface eni-e, in subnet-b on VLAN 7.
func gwlbIntent(t *testing.T, available bool) IntentState {
	t.Helper()
	intent := freshIntent(t)
	intent.Subnets["subnet-b"] = topology.SubnetSpec{SubnetID: "subnet-b", VPCID: "vpc-a", CIDR: netip.MustParsePrefix("10.0.2.0/24")}
	intent.Trunks = map[string]TrunkIntent{"lb1": {LBID: "lb1", SubnetID: "subnet-a", MAC: topology.TrunkMAC("lb1")}}
	intent.GWLBEndpoints = map[string]GWLBEndpointIntent{"vpce-1": {
		EndpointID: "vpce-1", ConnectionID: "vpce-con-1", ENIID: "eni-e", VPCID: "vpc-a", SubnetID: "subnet-b",
		MAC: "02:00:00:00:00:0e", IP: netip.MustParseAddr("10.0.2.20"), LBID: "lb1", VLAN: 7, Available: available,
	}}
	return intent
}

func gwlbLSPs(t *testing.T, m *mock.Client) map[string]nbdb.LogicalSwitchPort {
	t.Helper()
	lsps, err := m.ListLogicalSwitchPorts(context.Background())
	if err != nil {
		t.Fatalf("ListLogicalSwitchPorts: %v", err)
	}
	out := map[string]nbdb.LogicalSwitchPort{}
	for _, lsp := range lsps {
		if lsp.ExternalIDs[extIDGWLBTrunk] != "" || lsp.ExternalIDs[extIDGWLBEndpoint] != "" {
			out[lsp.Name] = lsp
		}
	}
	return out
}

// The endpoint interface is a child of the node's trunk on its VLAN; a port
// left out of intent goes, unless intent is incomplete.
func TestApplyGWLBPorts_ChildOfTheTrunk(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	intent := gwlbIntent(t, false)
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	ports := gwlbLSPs(t, m)
	trunk, ok := ports["trunk-lb1"]
	if !ok || !slices.Equal(trunk.Addresses, []string{topology.TrunkMAC("lb1")}) || trunk.ParentName != nil {
		t.Fatalf("trunk = %+v (present %v)", trunk, ok)
	}
	child, ok := ports["port-eni-e"]
	if !ok || child.ParentName == nil || *child.ParentName != "trunk-lb1" || child.TagRequest == nil || *child.TagRequest != 7 ||
		!slices.Equal(child.Addresses, []string{"02:00:00:00:00:0e 10.0.2.20"}) || child.ExternalIDs["spinifex:eni_id"] != "" {
		t.Fatalf("child = %+v (present %v)", child, ok)
	}

	// A changed tag is written over the port.
	e := intent.GWLBEndpoints["vpce-1"]
	e.VLAN = 9
	intent.GWLBEndpoints["vpce-1"] = e
	if err := rec.Reconcile(ctx, intent); err != nil {
		t.Fatalf("Reconcile with VLAN 9: %v", err)
	}
	if got := gwlbLSPs(t, m)["port-eni-e"]; got.TagRequest == nil || *got.TagRequest != 9 {
		t.Fatalf("child tag after update = %v", got.TagRequest)
	}

	incomplete := gwlbIntent(t, false)
	incomplete.GWLBEndpoints, incomplete.Trunks = map[string]GWLBEndpointIntent{}, map[string]TrunkIntent{}
	incomplete.TopologyIncomplete = errors.New("one record did not decode")
	if err := rec.Reconcile(ctx, incomplete); err == nil {
		t.Fatalf("Reconcile incomplete: no error")
	}
	if got := gwlbLSPs(t, m); len(got) != 2 {
		t.Fatalf("ports after an incomplete pass = %v, want both kept", slices.Collect(maps.Keys(got)))
	}

	incomplete.TopologyIncomplete = nil
	if err := rec.Reconcile(ctx, incomplete); err != nil {
		t.Fatalf("Reconcile without the endpoint: %v", err)
	}
	if got := gwlbLSPs(t, m); len(got) != 0 {
		t.Fatalf("ports without the endpoint = %v, want none", slices.Collect(maps.Keys(got)))
	}
}

// A port in another AZ's subnet is not this reconciler's to remove.
func TestApplyGWLBPorts_KeepsForeignSubnets(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	if err := rec.Reconcile(ctx, gwlbIntent(t, false)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	other := freshIntent(t)
	other.Trunks, other.GWLBEndpoints = map[string]TrunkIntent{}, map[string]GWLBEndpointIntent{}
	if err := rec.Reconcile(ctx, other); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := gwlbLSPs(t, m)
	if _, ok := got["port-eni-e"]; !ok {
		t.Errorf("child port in subnet-b, not in intent, was removed")
	}
	if _, ok := got["trunk-lb1"]; ok {
		t.Errorf("trunk in subnet-a, in intent, was kept")
	}
}

// A VpcEndpointId route reroutes to the endpoint interface only while the
// connection is available; before that the destination drops.
func TestApplyEndpointRoutes_RerouteOnlyWhenAvailable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	router := topology.VPCRouter("vpc-a")
	for _, available := range []bool{false, true} {
		rec, m := newTestReconciler(t)
		intent := gwlbIntent(t, available)
		intent.ENIRoutes = loadInterfaceRoutes(intent.VPCs, intent.Subnets, []ec2routetable.RouteTableRecord{
			{RouteTableId: "rtb-main", VpcId: "vpc-a", IsMain: true},
			{RouteTableId: "rtb-a", VpcId: "vpc-a",
				Associations: []ec2routetable.AssociationRecord{{SubnetId: "subnet-a"}},
				Routes:       []ec2routetable.RouteRecord{{DestinationCidrBlock: "0.0.0.0/0", VpcEndpointId: "vpce-1"}}},
		})
		if err := rec.Reconcile(ctx, intent); err != nil {
			t.Fatalf("Reconcile (available %v): %v", available, err)
		}
		drops := policiesWith(t, m, router, policy.EndpointRouteDropRole)
		if len(drops) != 1 {
			t.Errorf("available %v: drops = %+v", available, drops)
		}
		reroutes := policiesWith(t, m, router, policy.EndpointRerouteRole)
		switch {
		case !available && len(reroutes) != 0:
			t.Errorf("reroutes before the connection is available = %+v", reroutes)
		case available && (len(reroutes) != 1 || !slices.Equal(reroutes[0].Nexthops, []string{"10.0.2.20"}) ||
			reroutes[0].ExternalIDs["spinifex:vpce_id"] != "vpce-1"):
			t.Errorf("reroutes when available = %+v", reroutes)
		}
		if got := policiesWith(t, m, router, policy.InterfaceRerouteRole); len(got) != 0 {
			t.Errorf("endpoint route took the interface role: %+v", got)
		}
	}
}

// gwlbKV seeds an endpoint, its connection and its interface, after edit.
func gwlbKV(t *testing.T, edit func(*ec2vpcendpoint.EndpointRecord, *svc.ConnectionRecord, *ec2vpc.ENIRecord)) IntentState {
	t.Helper()
	js := startKV(t)
	rec := ec2vpcendpoint.EndpointRecord{
		ID: "vpce-1", AccountID: testAcct, VpcID: "vpc-a", Type: ec2vpcendpoint.TypeGatewayLoadBalancer,
		State: ec2vpcendpoint.StateAvailable, SubnetID: "subnet-b", NetworkInterfaceID: "eni-e",
		ServiceID: "vpce-svc-1", ConnectionID: "vpce-con-1",
	}
	conn := svc.ConnectionRecord{
		ConnectionID: "vpce-con-1", ServiceID: "vpce-svc-1", EndpointID: "vpce-1", EndpointOwner: testAcct,
		State: svc.ConnectionAvailable, NetworkInterfaceID: "eni-e", SubnetID: "subnet-b",
		GatewayLoadBalancerArns: []string{"arn:aws:elasticloadbalancing:us-east-1:" + testAcct + ":loadbalancer/gwy/g/lb1"},
		LoadBalancerSubnet:      "subnet-a", VLAN: 7,
	}
	eni := ec2vpc.ENIRecord{
		NetworkInterfaceId: "eni-e", VpcId: "vpc-a", SubnetId: "subnet-b", PrivateIpAddress: "10.0.2.20",
		MacAddress: "02:00:00:00:00:0e", AttachmentId: ec2vpcendpoint.AttachmentID("vpce-con-1"),
	}
	edit(&rec, &conn, &eni)
	testutil.SeedKV(t, js, ec2vpcendpoint.KVBucketVpcEndpoints, map[string][]byte{
		kvstore.AccountKey(testAcct, "vpce-1"): mustJSON(t, rec),
	})
	testutil.SeedKV(t, js, svc.KVBucketEndpointServices, map[string][]byte{
		"conn.vpce-svc-1.vpce-1": mustJSON(t, conn),
	})
	testutil.SeedKV(t, js, ec2vpc.KVBucketENIs, map[string][]byte{
		kvstore.AccountKey(testAcct, "eni-e"): mustJSON(t, eni),
	})
	subnets := map[string]topology.SubnetSpec{"subnet-a": {SubnetID: "subnet-a"}, "subnet-b": {SubnetID: "subnet-b"}}
	intent := IntentState{Subnets: subnets, Trunks: map[string]TrunkIntent{}, GWLBEndpoints: map[string]GWLBEndpointIntent{}}
	var skips skipLog
	if err := loadGWLBEndpoints(context.Background(), js, map[string]struct{}{"vpc-a": {}}, &intent, &skips); err != nil {
		t.Fatalf("loadGWLBEndpoints: %v", err)
	}
	intent.TopologyIncomplete = skips.err()
	return intent
}

func TestLoadGWLBEndpoints_Binds(t *testing.T) {
	t.Parallel()
	intent := gwlbKV(t, func(*ec2vpcendpoint.EndpointRecord, *svc.ConnectionRecord, *ec2vpc.ENIRecord) {})
	e, ok := intent.GWLBEndpoints["vpce-1"]
	if !ok || e.LBID != "lb1" || e.VLAN != 7 || !e.Available || e.ENIID != "eni-e" || e.IP.String() != "10.0.2.20" {
		t.Fatalf("endpoint = %+v (bound %v)", e, ok)
	}
	if tr := intent.Trunks["lb1"]; tr.SubnetID != "subnet-a" || tr.MAC != topology.TrunkMAC("lb1") {
		t.Fatalf("trunk = %+v", tr)
	}
}

// Each case is a record the provider did not accept, or an interface that
// does not carry the connection; none binds, and intent stays complete so a
// port bound before is removed.
func TestLoadGWLBEndpoints_Refuses(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*ec2vpcendpoint.EndpointRecord, *svc.ConnectionRecord, *ec2vpc.ENIRecord){
		"rejected": func(_ *ec2vpcendpoint.EndpointRecord, c *svc.ConnectionRecord, _ *ec2vpc.ENIRecord) {
			c.State = svc.ConnectionRejected
		},
		"pendingAcceptance": func(_ *ec2vpcendpoint.EndpointRecord, c *svc.ConnectionRecord, _ *ec2vpc.ENIRecord) {
			c.State = svc.ConnectionPendingAcceptance
		},
		"deleting": func(r *ec2vpcendpoint.EndpointRecord, _ *svc.ConnectionRecord, _ *ec2vpc.ENIRecord) {
			r.State = ec2vpcendpoint.StateDeleting
		},
		"other attachment": func(_ *ec2vpcendpoint.EndpointRecord, _ *svc.ConnectionRecord, e *ec2vpc.ENIRecord) {
			e.AttachmentId = ec2vpcendpoint.AttachmentID("vpce-con-2")
		},
		"other connection": func(_ *ec2vpcendpoint.EndpointRecord, c *svc.ConnectionRecord, _ *ec2vpc.ENIRecord) {
			c.ConnectionID = "vpce-con-2"
		},
		"other interface": func(_ *ec2vpcendpoint.EndpointRecord, c *svc.ConnectionRecord, _ *ec2vpc.ENIRecord) {
			c.NetworkInterfaceID = "eni-x"
		},
		"no node": func(_ *ec2vpcendpoint.EndpointRecord, c *svc.ConnectionRecord, _ *ec2vpc.ENIRecord) {
			c.VLAN, c.LoadBalancerSubnet = 0, ""
		},
		"other subnet": func(_ *ec2vpcendpoint.EndpointRecord, _ *svc.ConnectionRecord, e *ec2vpc.ENIRecord) {
			e.SubnetId = "subnet-a"
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			intent := gwlbKV(t, edit)
			if len(intent.GWLBEndpoints) != 0 || len(intent.Trunks) != 0 {
				t.Errorf("bound %+v / %+v", intent.GWLBEndpoints, intent.Trunks)
			}
			if intent.TopologyIncomplete != nil {
				t.Errorf("TopologyIncomplete = %v", intent.TopologyIncomplete)
			}
		})
	}
}

// A route of the table associated with the internet gateway matches traffic
// that enters at the gateway port, for the subnet CIDR it names.
func TestApplyEndpointRoutes_EdgeTableMatchesTheGatewayPort(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	intent := gwlbIntent(t, true)
	intent.ENIRoutes = loadInterfaceRoutes(intent.VPCs, intent.Subnets, []ec2routetable.RouteTableRecord{
		{RouteTableId: "rtb-main", VpcId: "vpc-a", IsMain: true},
		{RouteTableId: "rtb-edge", VpcId: "vpc-a",
			Associations: []ec2routetable.AssociationRecord{{AssociationId: "rtbassoc-1", GatewayId: "igw-a"}},
			Routes:       []ec2routetable.RouteRecord{{DestinationCidrBlock: "10.0.1.0/24", VpcEndpointId: "vpce-1"}}},
	})
	if err := rec.Reconcile(context.Background(), intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	router := topology.VPCRouter("vpc-a")
	drops := policiesWith(t, m, router, policy.EndpointRouteDropRole)
	if len(drops) != 1 || drops[0].Match != `inport == "gw-vpc-a" && ip4.dst == 10.0.1.0/24` {
		t.Errorf("drops = %+v", drops)
	}
	reroutes := policiesWith(t, m, router, policy.EndpointRerouteRole)
	if len(reroutes) != 1 || reroutes[0].Match != `inport == "gw-vpc-a" && ip4.dst == 10.0.1.0/24` ||
		!slices.Equal(reroutes[0].Nexthops, []string{"10.0.2.20"}) {
		t.Errorf("reroutes = %+v", reroutes)
	}
}

// A deleting endpoint is retiring until network confirms its port is gone.
func TestLoadGWLBEndpoints_Retiring(t *testing.T) {
	t.Parallel()
	intent := gwlbKV(t, func(r *ec2vpcendpoint.EndpointRecord, _ *svc.ConnectionRecord, _ *ec2vpc.ENIRecord) {
		r.State = ec2vpcendpoint.StateDeleting
	})
	want := []GWLBRetiringIntent{{EndpointID: "vpce-1", AccountID: testAcct, VPCID: "vpc-a", SubnetID: "subnet-b", ENIID: "eni-e"}}
	if !slices.Equal(intent.GWLBRetiring, want) {
		t.Fatalf("retiring = %+v, want %+v", intent.GWLBRetiring, want)
	}
	released := gwlbKV(t, func(r *ec2vpcendpoint.EndpointRecord, _ *svc.ConnectionRecord, _ *ec2vpc.ENIRecord) {
		r.State, r.PortReleased = ec2vpcendpoint.StateDeleting, true
	})
	if len(released.GWLBRetiring) != 0 {
		t.Fatalf("a released endpoint is still retiring: %+v", released.GWLBRetiring)
	}
}

// The reconciler confirms a deleting endpoint's port gone only after its
// delete succeeds; a failed delete leaves the ENI and VLAN held.
func TestApplyGWLBPorts_ConfirmsARetiredPortOnlyOnceGone(t *testing.T) {
	t.Parallel()
	rec, m := newTestReconciler(t)
	ctx := context.Background()
	if err := rec.Reconcile(ctx, gwlbIntent(t, true)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var marked []string
	rec.markGWLBPortReleased = func(_ context.Context, acct, id string) error {
		marked = append(marked, acct+"/"+id)
		return nil
	}
	retiring := gwlbIntent(t, true)
	retiring.GWLBEndpoints, retiring.Trunks = map[string]GWLBEndpointIntent{}, map[string]TrunkIntent{}
	retiring.GWLBRetiring = []GWLBRetiringIntent{{EndpointID: "vpce-1", AccountID: testAcct, VPCID: "vpc-a", SubnetID: "subnet-b", ENIID: "eni-e"}}

	m.DeleteLogicalSwitchPortErr = errors.New("injected delete failure")
	if err := rec.Reconcile(ctx, retiring); err == nil {
		t.Fatalf("Reconcile with a failing delete: no error")
	}
	if len(marked) != 0 {
		t.Fatalf("marked %v while the child port remains", marked)
	}

	m.DeleteLogicalSwitchPortErr = nil
	if err := rec.Reconcile(ctx, retiring); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if _, ok := gwlbLSPs(t, m)["port-eni-e"]; ok {
		t.Fatalf("child port still present")
	}
	if !slices.Equal(marked, []string{testAcct + "/vpce-1"}) {
		t.Fatalf("marked = %v", marked)
	}
}
