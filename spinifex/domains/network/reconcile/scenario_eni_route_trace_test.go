package reconcile

import (
	"errors"
	"context"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	ec2projection "github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// eniTraceNet is the records an interface-route trace reconciles: VPCs by
// CIDR, subnets, attached internet gateways, ports, attachments and tables.
type eniTraceNet struct {
	vpcs    map[string]string
	subnets []eniTraceSubnet
	igws    []string
	ports   []topology.PortSpec
	atts    []ec2projection.TransitGatewayAttachment
	tables  []ec2routetable.RouteTableRecord
}

type eniTraceSubnet struct{ id, vpc, cidr string }

func traceSG(vpcID string) string { return "sg-trace-" + vpcID }

// intent builds IntentState through the same route fan-out the KV loader uses.
// Every port is in its VPC's security group, which allows all traffic.
func (n eniTraceNet) intent() IntentState {
	intent := IntentState{
		VPCs: map[string]topology.VPCSpec{}, Subnets: map[string]topology.SubnetSpec{},
		Ports: map[string]topology.PortSpec{}, SGs: map[string]policy.SGSpec{},
		IGWs: map[string]external.IGWSpec{}, EIPs: map[string]policy.EIPSpec{}, NATGWs: map[string]policy.NATGWSpec{},
		IGWRoutes: map[string]SubnetEgressIntent{}, NATGWRoutes: map[string]SubnetEgressIntent{},
		DropGates: map[string]SubnetEgressIntent{},
		PeeringIntent: PeeringIntent{
			PeeringLinks: map[string]PeeringLinkIntent{}, PeeringTeardowns: map[string]PeeringTeardownIntent{},
			PeeringLive: map[string]struct{}{},
		},
	}
	local := map[string]struct{}{}
	vpcIDs := map[string]struct{}{}
	allow := []policy.Rule{{IPProtocol: "-1", FromPort: -1, ToPort: -1, CIDR: "0.0.0.0/0"}}
	for id, cidr := range n.vpcs {
		intent.VPCs[id] = topology.VPCSpec{VPCID: id, CIDR: netip.MustParsePrefix(cidr)}
		intent.SGs[traceSG(id)] = policy.SGSpec{GroupID: traceSG(id), VPCID: id, IngressRules: allow, EgressRules: allow}
		local[id], vpcIDs[id] = struct{}{}, struct{}{}
	}
	azs := map[string]string{}
	for _, s := range n.subnets {
		intent.Subnets[s.id] = topology.SubnetSpec{SubnetID: s.id, VPCID: s.vpc, CIDR: netip.MustParsePrefix(s.cidr)}
		azs[s.id] = "us-east-1a"
	}
	for _, vpcID := range n.igws {
		intent.IGWs[vpcID] = external.IGWSpec{VPCID: vpcID, InternetGatewayID: "igw-" + vpcID}
	}
	for _, p := range n.ports {
		p.SGIDs = []string{traceSG(p.VPCID)}
		intent.Ports[p.PortID] = p
	}
	loadSubnetEgressRoutes(local, intent.Subnets, n.tables, intent.IGWRoutes, intent.NATGWRoutes)
	loadSubnetDropGates(local, intent.Subnets, intent.IGWs, intent.IGWRoutes, intent.NATGWRoutes, intent.DropGates)
	ti := newTransitGatewayIntent(azs)
	if len(n.atts) > 0 {
		classifyTransitGateways(&ti, []ec2projection.TransitGateway{{ID: testTGW, AccountID: testAcct, Available: true}}, n.atts, intent.VPCs, vpcIDs)
	}
	ti.TGWRoutes = loadTGWRoutes(intent.VPCs, intent.Subnets, n.tables)
	intent.TransitGatewayIntent = ti
	intent.ENIRoutes = loadInterfaceRoutes(intent.VPCs, intent.Subnets, n.tables)
	return intent
}

// cleanup removes only what n creates, so a lab shared with other work keeps it.
func (n eniTraceNet) cleanup(lab traceLab) {
	routers := []string{topology.TransitGatewayRouter(testTGW)}
	switches := []string{topology.ExternalSwitchShared()}
	for id := range n.vpcs {
		routers = append(routers, topology.VPCRouter(id))
		lab.nbctl("--if-exists", "destroy", "Port_Group", topology.SecurityGroupPortGroup(traceSG(id)))
	}
	for _, s := range n.subnets {
		switches = append(switches, topology.SubnetSwitch(s.id))
		for uuid := range strings.FieldsSeq(lab.nbctl("--bare", "--columns=_uuid", "find", "DHCP_Options", "external_ids:spinifex\\:subnet_id="+s.id)) {
			lab.nbctl("destroy", "DHCP_Options", uuid)
		}
	}
	for _, lr := range routers {
		lab.nbctl("--if-exists", "lr-del", lr)
	}
	for _, ls := range switches {
		lab.nbctl("--if-exists", "ls-del", ls)
	}
}

// startTraceLab returns the lab and a reconciler on its NB, or skips.
func startTraceLab(t *testing.T) (traceLab, *reconciler, context.Context) {
	t.Helper()
	lab := traceLab{t: t, nb: os.Getenv("SPINIFEX_OVN_TRACE_NB"), sb: os.Getenv("SPINIFEX_OVN_TRACE_SB")}
	if lab.nb == "" || lab.sb == "" {
		t.Skip("SPINIFEX_OVN_TRACE_NB and SPINIFEX_OVN_TRACE_SB name a lab NB and SB with ovn-northd")
	}
	if got := lab.nbctl("lr-list") + lab.nbctl("ls-list"); got != "" {
		t.Fatalf("lab NB is not empty:\n%s", got)
	}
	rec, _ := newReconcilerAt(t, lab.nb)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return lab, rec, ctx
}

// traceFrom sends ICMP into subnetID's switch on inport, whose MAC is mac,
// and returns the port the packet leaves on, or "dropped".
func (l traceLab) traceFrom(subnetID, inport, mac, src, dst string) string {
	l.t.Helper()
	l.nbctl("--wait=sb", "sync")
	flow := `inport == "` + inport + `" && eth.src == ` + mac + ` && eth.dst == ` + networkids.HashMAC(subnetID) +
		` && ip4.src == ` + src + ` && ip4.dst == ` + dst + ` && ip.ttl == 64 && icmp4`
	out, err := exec.Command("ovn-trace", "--db="+l.sb, "--minimal", topology.SubnetSwitch(subnetID), flow).CombinedOutput()
	if err != nil {
		l.t.Fatalf("ovn-trace %s: %v\n%s", flow, err, out)
	}
	m := traceOutput.FindAllStringSubmatch(string(out), -1)
	if len(m) == 0 {
		return "dropped"
	}
	return m[len(m)-1][1]
}

func tracePort(id, subnetID, vpcID, ip, mac string, disabled bool) topology.PortSpec {
	hw, err := net.ParseMAC(mac)
	if err != nil {
		panic(err)
	}
	return topology.PortSpec{
		PortID: id, SubnetID: subnetID, VPCID: vpcID, PrivateIP: netip.MustParseAddr(ip), MAC: hw,
		SourceDestCheckDisabled: disabled,
	}
}

func traceTable(id, vpcID string, main bool, subnets []string, routes ...ec2routetable.RouteRecord) ec2routetable.RouteTableRecord {
	rt := ec2routetable.RouteTableRecord{RouteTableId: id, VpcId: vpcID, IsMain: main, Routes: routes}
	for _, s := range subnets {
		rt.Associations = append(rt.Associations, ec2routetable.AssociationRecord{SubnetId: s})
	}
	return rt
}

const (
	foreignSrc  = "203.0.113.5"
	internetDst = "198.51.100.7"
)

// The external guard drops a foreign source at the gateway only, and a Transit
// Gateway route that claims the packet still reroutes it, also when the
// gateway's default route took it to the policy stage.
func TestScenario_SourceDestGuardTrace(t *testing.T) {
	lab, rec, ctx := startTraceLab(t)
	n := eniTraceNet{
		vpcs: map[string]string{"vpc-g": "10.5.0.0/16", "vpc-h": "10.6.0.0/16"},
		subnets: []eniTraceSubnet{
			{"subnet-g1", "vpc-g", "10.5.1.0/24"}, {"subnet-g2", "vpc-g", "10.5.2.0/24"}, {"subnet-h1", "vpc-h", "10.6.1.0/24"},
		},
		igws:  []string{"vpc-g"},
		ports: []topology.PortSpec{tracePort("eni-appl", "subnet-g1", "vpc-g", "10.5.1.20", "02:00:00:00:05:14", true)},
		atts: []ec2projection.TransitGatewayAttachment{
			traceAttachment("tgw-attach-g", "vpc-g", "subnet-g1", 1, 1, false),
			traceAttachment("tgw-attach-h", "vpc-h", "subnet-h1", 2, 2, false),
		},
		tables: []ec2routetable.RouteTableRecord{
			traceTable("rtb-g", "vpc-g", true, nil, ec2routetable.RouteRecord{DestinationCidrBlock: "0.0.0.0/0", GatewayId: "igw-g"}),
			traceTable("rtb-g1", "vpc-g", false, []string{"subnet-g1"}, tgwRoute("0.0.0.0/0")),
		},
	}
	t.Cleanup(func() { n.cleanup(lab) })
	if err := rec.ReconcileApplyOnly(ctx, n.intent()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// Guests with no port lock stand in for an appliance that forwards.
	for _, s := range n.subnets {
		lab.addVIF(s.id, strings.TrimSuffix(s.cidr, ".0/24")+".10")
	}
	ext := topology.ExternalLocalnetPortShared()
	for _, tc := range []struct{ name, from, src, dst, want string }{
		{"a VPC source still reaches the gateway", "subnet-g2", "10.5.2.10", internetDst, ext},
		{"a foreign source is dropped at the gateway", "subnet-g2", foreignSrc, internetDst, "dropped"},
		{"a Transit Gateway route claims a foreign source first", "subnet-g1", foreignSrc, "10.6.1.10", "vif-subnet-h1"},
	} {
		if got := lab.trace(tc.from, tc.src, tc.dst); got != tc.want {
			t.Errorf("%s: %s → %s left on %s, want %s", tc.name, tc.src, tc.dst, got, tc.want)
		}
	}

	// The pass that restores the port lock keeps the guard; the next removes it.
	n.ports[0].SourceDestCheckDisabled = false
	if err := rec.ReconcileApplyOnly(ctx, n.intent()); !errors.Is(err, ErrPassIncomplete) {
		t.Fatalf("Reconcile enabled = %v, want ErrPassIncomplete while the guard is held", err)
	}
	if err := rec.ReconcileApplyOnly(ctx, n.intent()); err != nil {
		t.Fatalf("Reconcile after the lock returned: %v", err)
	}
	if got := lab.trace("subnet-g2", foreignSrc, internetDst); got != ext {
		t.Errorf("with every check enabled the guard is gone; a foreign source left on %s, want %s", got, ext)
	}
}

func eniRoute(dest, eniID string) ec2routetable.RouteRecord {
	return ec2routetable.RouteRecord{DestinationCidrBlock: dest, NetworkInterfaceId: eniID}
}

// sbAddressSet returns the addresses northd derives for a port group's IPv4 set.
func (l traceLab) sbAddressSet(portGroup string) string {
	l.t.Helper()
	l.nbctl("--wait=sb", "sync")
	out, err := exec.Command("ovn-sbctl", "--db="+l.sb, "--bare", "--columns=addresses", "find", "Address_Set", "name="+portGroup+"_ip4").CombinedOutput()
	if err != nil {
		l.t.Fatalf("ovn-sbctl find Address_Set %s: %v\n%s", portGroup, err, out)
	}
	return string(out)
}

// With an internet gateway, a route to an appliance delivers to its port, which
// forwards a VPC source out while the guard drops a foreign one. A deleted
// appliance drops the route's traffic; a locked one takes no forwarded packet.
func TestScenario_InterfaceRouteTrace(t *testing.T) {
	lab, rec, ctx := startTraceLab(t)
	const applMAC = "02:00:00:00:07:14"
	appl := tracePort("eni-r", "subnet-r1", "vpc-r", "10.7.1.20", applMAC, true)
	n := eniTraceNet{
		vpcs: map[string]string{"vpc-r": "10.7.0.0/16"},
		subnets: []eniTraceSubnet{
			{"subnet-r1", "vpc-r", "10.7.1.0/24"}, {"subnet-r2", "vpc-r", "10.7.2.0/24"}, {"subnet-r3", "vpc-r", "10.7.3.0/24"},
		},
		igws:  []string{"vpc-r"},
		ports: []topology.PortSpec{appl},
		tables: []ec2routetable.RouteTableRecord{
			traceTable("rtb-r", "vpc-r", true, nil, ec2routetable.RouteRecord{DestinationCidrBlock: "0.0.0.0/0", GatewayId: "igw-r"}),
			traceTable("rtb-r2", "vpc-r", false, []string{"subnet-r2"},
				ec2routetable.RouteRecord{DestinationCidrBlock: "0.0.0.0/0", GatewayId: "igw-r"}, eniRoute("8.8.8.0/24", "eni-r")),
		},
	}
	t.Cleanup(func() { n.cleanup(lab) })
	if err := rec.ReconcileApplyOnly(ctx, n.intent()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	lab.addVIF("subnet-r2", "10.7.2.10")
	lab.addVIF("subnet-r3", "10.7.3.10")
	ext, applPort := topology.ExternalLocalnetPortShared(), topology.Port("eni-r")
	for _, tc := range []struct{ name, from, src, dst, want string }{
		{"the private subnet reaches the appliance", "subnet-r2", "10.7.2.10", "8.8.8.8", applPort},
		{"the private subnet's other traffic uses the gateway", "subnet-r2", "10.7.2.10", internetDst, ext},
		{"a subnet without the route uses the gateway", "subnet-r3", "10.7.3.10", "8.8.8.8", ext},
		{"local traffic is not rerouted", "subnet-r2", "10.7.2.10", "10.7.3.10", "vif-subnet-r3"},
	} {
		if got := lab.trace(tc.from, tc.src, tc.dst); got != tc.want {
			t.Errorf("%s: %s → %s left on %s, want %s", tc.name, tc.src, tc.dst, got, tc.want)
		}
	}
	for _, tc := range []struct{ name, src, want string }{
		{"the appliance forwards a VPC source", "10.7.2.10", ext},
		{"the guard drops a foreign source from the appliance", foreignSrc, "dropped"},
	} {
		if got := lab.traceFrom("subnet-r1", applPort, applMAC, tc.src, "8.8.8.8"); got != tc.want {
			t.Errorf("%s: %s → 8.8.8.8 left on %s, want %s", tc.name, tc.src, got, tc.want)
		}
	}
	if got := lab.sbAddressSet(topology.SecurityGroupPortGroup(traceSG("vpc-r"))); !strings.Contains(got, "10.7.1.20") {
		t.Errorf("the security group address set lost the appliance address: %q", got)
	}

	// The port stays in NB on an apply-only pass with its MAC lock only, so
	// the guard is held. The table's gateway route would take the packet, so
	// only the drop row stops it.
	n.ports = nil
	if err := rec.ReconcileApplyOnly(ctx, n.intent()); !errors.Is(err, ErrPassIncomplete) {
		t.Fatalf("Reconcile without the appliance = %v, want ErrPassIncomplete while the guard is held", err)
	}
	if got := lab.traceFrom("subnet-r1", applPort, applMAC, foreignSrc, "8.8.8.8"); got != "dropped" {
		t.Errorf("with the relaxed port still in NB a foreign source left on %s, want dropped", got)
	}
	if got := lab.trace("subnet-r2", "10.7.2.10", "8.8.8.8"); got != "dropped" {
		t.Errorf("with the appliance gone the route's traffic left on %s, want dropped", got)
	}

	appl.SourceDestCheckDisabled = false
	n.ports = []topology.PortSpec{appl}
	if err := rec.ReconcileApplyOnly(ctx, n.intent()); !errors.Is(err, ErrPassIncomplete) {
		t.Fatalf("Reconcile with the check enabled = %v, want ErrPassIncomplete while the guard is held", err)
	}
	if got := lab.trace("subnet-r2", "10.7.2.10", "8.8.8.8"); got != "dropped" {
		t.Errorf("an appliance with the check enabled took a forwarded packet: left on %s, want dropped", got)
	}
}

// In a VPC with no internet gateway, two tables route 0.0.0.0/0 to two
// appliances: the one entry route takes both subnets to the policy stage, each
// reaches its own appliance, and a subnet without the route drops.
func TestScenario_InterfaceRouteNoGatewayTrace(t *testing.T) {
	lab, rec, ctx := startTraceLab(t)
	n := eniTraceNet{
		vpcs: map[string]string{"vpc-n": "10.8.0.0/16"},
		subnets: []eniTraceSubnet{
			{"subnet-n1", "vpc-n", "10.8.1.0/24"}, {"subnet-n2", "vpc-n", "10.8.2.0/24"}, {"subnet-n3", "vpc-n", "10.8.3.0/24"},
			{"subnet-n4", "vpc-n", "10.8.4.0/24"}, {"subnet-n5", "vpc-n", "10.8.5.0/24"},
		},
		ports: []topology.PortSpec{
			tracePort("eni-na", "subnet-n1", "vpc-n", "10.8.1.20", "02:00:00:00:08:14", true),
			tracePort("eni-nb", "subnet-n3", "vpc-n", "10.8.3.20", "02:00:00:00:08:34", true),
		},
		tables: []ec2routetable.RouteTableRecord{
			traceTable("rtb-n", "vpc-n", true, nil),
			traceTable("rtb-n2", "vpc-n", false, []string{"subnet-n2"}, eniRoute("0.0.0.0/0", "eni-na")),
			traceTable("rtb-n4", "vpc-n", false, []string{"subnet-n4"}, eniRoute("0.0.0.0/0", "eni-nb")),
		},
	}
	t.Cleanup(func() { n.cleanup(lab) })
	if err := rec.ReconcileApplyOnly(ctx, n.intent()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	for _, s := range []string{"subnet-n2", "subnet-n4", "subnet-n5"} {
		lab.addVIF(s, "10.8."+s[len(s)-1:]+".10")
	}
	for _, tc := range []struct{ name, from, src, dst, want string }{
		{"the first subnet reaches its appliance", "subnet-n2", "10.8.2.10", "8.8.8.8", topology.Port("eni-na")},
		{"the second subnet reaches its own appliance", "subnet-n4", "10.8.4.10", "8.8.8.8", topology.Port("eni-nb")},
		{"a subnet without the route drops", "subnet-n5", "10.8.5.10", "8.8.8.8", "dropped"},
		{"the no-route drop leaves the appliance subnet reachable", "subnet-n5", "10.8.5.10", "10.8.1.20", topology.Port("eni-na")},
		{"local traffic is not rerouted", "subnet-n2", "10.8.2.10", "10.8.4.10", "vif-subnet-n4"},
	} {
		if got := lab.trace(tc.from, tc.src, tc.dst); got != tc.want {
			t.Errorf("%s: %s → %s left on %s, want %s", tc.name, tc.src, tc.dst, got, tc.want)
		}
	}
}
