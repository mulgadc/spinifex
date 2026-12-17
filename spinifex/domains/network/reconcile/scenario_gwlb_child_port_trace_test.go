package reconcile

import (
	"os/exec"
	"strings"
	"testing"

	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

const (
	gwlbAppMAC  = "02:00:00:00:08:0a"
	gwlbVpceMAC = "02:00:00:00:08:14"
	gwlbEIP     = "198.51.100.50"
	gwlbTrunk   = "gwlb-trunk-lab"
	gwlbTag     = "101"
)

// traceFull runs ovn-trace on datapath with flow and returns the whole output.
func (l traceLab) traceFull(datapath, flow string) string {
	l.t.Helper()
	l.nbctl("--wait=sb", "sync")
	out, err := exec.Command("ovn-trace", "--db="+l.sb, "--minimal", datapath, flow).CombinedOutput()
	if err != nil {
		l.t.Fatalf("ovn-trace %s: %v\n%s", flow, err, out)
	}
	return string(out)
}

func lastOutput(out string) string {
	m := traceOutput.FindAllStringSubmatch(out, -1)
	if len(m) == 0 {
		return "dropped"
	}
	return m[len(m)-1][1]
}

// A GWLB endpoint realised as an OVN child port of a provider trunk takes a
// consumer's routed traffic, returns it to the gateway with the Elastic IP
// translation, and takes ingress to the Elastic IP after the translation.
func TestScenario_GWLBChildPortTrace(t *testing.T) {
	for _, distributed := range []bool{true, false} {
		name := "centralised EIP"
		if distributed {
			name = "distributed EIP"
		}
		t.Run(name, func(t *testing.T) { gwlbChildPortTrace(t, distributed) })
	}
}

func gwlbChildPortTrace(t *testing.T, distributed bool) {
	lab, rec, ctx := startTraceLab(t)
	app := tracePort("eni-gapp", "subnet-ga", "vpc-gc", "10.8.1.10", gwlbAppMAC, false)
	vpce := tracePort("eni-gvpce", "subnet-ge", "vpc-gc", "10.8.2.20", gwlbVpceMAC, true)
	n := eniTraceNet{
		vpcs:    map[string]string{"vpc-gc": "10.8.0.0/16", "vpc-gp": "10.9.0.0/16"},
		subnets: []eniTraceSubnet{{"subnet-ga", "vpc-gc", "10.8.1.0/24"}, {"subnet-ge", "vpc-gc", "10.8.2.0/24"}, {"subnet-gp", "vpc-gp", "10.9.1.0/24"}},
		igws:    []string{"vpc-gc"},
		ports:   []topology.PortSpec{app, vpce},
		tables: []ec2routetable.RouteTableRecord{
			traceTable("rtb-gc", "vpc-gc", true, nil, ec2routetable.RouteRecord{DestinationCidrBlock: "0.0.0.0/0", GatewayId: "igw-gc"}),
			traceTable("rtb-ga", "vpc-gc", false, []string{"subnet-ga"}, eniRoute("0.0.0.0/0", "eni-gvpce")),
		},
	}
	t.Cleanup(func() { n.cleanup(lab) })
	intent := n.intent()
	eip := policy.EIPSpec{VPCID: "vpc-gc", ExternalIP: gwlbEIP, LogicalIP: "10.8.1.10"}
	if distributed {
		eip.PortName, eip.MAC = topology.Port("eni-gapp"), gwlbAppMAC
	}
	intent.EIPs[gwlbEIP] = eip
	if err := rec.ReconcileApplyOnly(ctx, intent); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// A gateway chassis makes the gateway port distributed, so its NAT stages apply.
	gw := topology.GatewayRouterPort("vpc-gc")
	lab.nbctl("lrp-set-gateway-chassis", gw, "gwlb-lab-chassis", "1")
	t.Cleanup(func() { lab.nbctl("lrp-del-gateway-chassis", gw, "gwlb-lab-chassis") })
	// The node's trunk sits in the provider subnet; the endpoint port becomes its child.
	lab.nbctl("lsp-add", topology.SubnetSwitch("subnet-gp"), gwlbTrunk)
	vpcePort, appPort := topology.Port("eni-gvpce"), topology.Port("eni-gapp")
	lab.nbctl("set", "Logical_Switch_Port", vpcePort, "parent_name="+gwlbTrunk, "tag_request="+gwlbTag)
	// The edge association rows: the gateway's traffic for the app subnet goes to the endpoint.
	router := topology.VPCRouter("vpc-gc")
	edge := `inport == "` + topology.GatewayRouterPort("vpc-gc") + `" && ip4.dst == 10.8.1.0/24`
	lab.nbctl("lr-policy-add", router, "1250", edge, "reroute", "10.8.2.20")
	t.Cleanup(func() { lab.nbctl("--if-exists", "lr-policy-del", router, "1250", edge) })

	lab.nbctl("--wait=sb", "sync")
	pb, err := exec.Command("ovn-sbctl", "--db="+lab.sb, "--bare", "--columns=parent_port,tag", "find", "Port_Binding", "logical_port="+vpcePort).CombinedOutput()
	if err != nil {
		t.Fatalf("ovn-sbctl: %v\n%s", err, pb)
	}
	if got := strings.Fields(string(pb)); len(got) != 2 || got[0] != gwlbTrunk || got[1] != gwlbTag {
		t.Fatalf("endpoint Port_Binding parent and tag = %q, want %s %s", got, gwlbTrunk, gwlbTag)
	}

	ext := topology.ExternalLocalnetPortShared()
	if got := lab.traceFrom("subnet-ga", appPort, gwlbAppMAC, "10.8.1.10", internetDst); got != vpcePort {
		t.Errorf("egress: the app's packet left on %s, want the endpoint child port %s", got, vpcePort)
	}
	flow := `inport == "` + vpcePort + `" && eth.src == ` + gwlbVpceMAC + ` && eth.dst == ` + networkids.HashMAC("subnet-ge") +
		` && ip4.src == 10.8.1.10 && ip4.dst == ` + internetDst + ` && ip.ttl == 64 && icmp4`
	out := lab.traceFull(topology.SubnetSwitch("subnet-ge"), flow)
	if got := lastOutput(out); got != ext {
		t.Errorf("egress return: the appliance's packet left on %s, want %s\n%s", got, ext, out)
	}
	if !strings.Contains(out, "ct_snat(ip4.src="+gwlbEIP+")") {
		t.Errorf("egress return: the gateway did not translate the source to the Elastic IP %s\n%s", gwlbEIP, out)
	}

	gwMAC := strings.Trim(lab.nbctl("get", "Logical_Router_Port", topology.GatewayRouterPort("vpc-gc"), "mac"), "\"\n ")
	flow = `inport == "` + ext + `" && eth.src == 02:00:00:00:99:01 && eth.dst == ` + gwMAC +
		` && ip4.src == ` + internetDst + ` && ip4.dst == ` + gwlbEIP + ` && ip.ttl == 64 && icmp4`
	out = lab.traceFull(topology.ExternalSwitchShared(), flow)
	if !strings.Contains(out, "ct_dnat(ip4.dst=10.8.1.10)") {
		t.Errorf("ingress: the gateway did not translate the Elastic IP before the edge row\n%s", out)
	}
	if got := lastOutput(out); got != vpcePort {
		t.Errorf("ingress: the packet to the Elastic IP left on %s, want the endpoint child port %s\n%s", got, vpcePort, out)
	}
	if got := lab.traceFrom("subnet-ge", vpcePort, gwlbVpceMAC, internetDst, "10.8.1.10"); got != appPort {
		t.Errorf("ingress return: the appliance's packet left on %s, want the app port %s", got, appPort)
	}
}
