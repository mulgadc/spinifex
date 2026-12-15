package reconcile

import (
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

	n.ports[0].SourceDestCheckDisabled = false
	if err := rec.ReconcileApplyOnly(ctx, n.intent()); err != nil {
		t.Fatalf("Reconcile enabled: %v", err)
	}
	if got := lab.trace("subnet-g2", foreignSrc, internetDst); got != ext {
		t.Errorf("with every check enabled the guard is gone; a foreign source left on %s, want %s", got, ext)
	}
}
