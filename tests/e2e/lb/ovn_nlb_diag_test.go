//go:build e2e

package lb

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
)

// nlbPath names one client to VIP path for the data path dump.
type nlbPath struct {
	vpcID, clientID, vip string
	port                 int
	backends             []string
}

var ovnIDRegex = regexp.MustCompile(`^[a-z]+-[0-9a-f]+$`)

// dumpNLBDataPath logs the OVN state of the path from the client to the VIP on
// every node: NAT and load balancer rows, the router NAT stage flows for the
// VIP, a trace of a SYN and an ACK, and the conntrack entries of the flow.
func dumpNLBDataPath(t *testing.T, c *harness.AWSClient, p nlbPath) {
	t.Helper()
	cluster, err := harness.ClusterFromEnv()
	if err != nil {
		t.Logf("NLB data path dump skipped: %v", err)
		return
	}
	addrs := append([]string{p.vip}, p.backends...)
	for _, a := range addrs {
		if _, err := netip.ParseAddr(a); err != nil {
			t.Logf("NLB data path dump skipped: bad address %q", a)
			return
		}
	}
	if !ovnIDRegex.MatchString(p.vpcID) || !ovnIDRegex.MatchString(p.clientID) {
		t.Logf("NLB data path dump skipped: bad ID %q or %q", p.vpcID, p.clientID)
		return
	}
	eni := harness.InstanceENI(t, c, p.clientID)
	clientIP, mac := privateIP(eni), aws.StringValue(eni.MacAddress)
	eniID, subnetID := aws.StringValue(eni.NetworkInterfaceId), aws.StringValue(eni.SubnetId)
	if _, err := netip.ParseAddr(clientIP); err != nil || !ovnIDRegex.MatchString(eniID) || !ovnIDRegex.MatchString(subnetID) ||
		!regexp.MustCompile(`^[0-9a-f:]{17}$`).MatchString(mac) {
		t.Logf("NLB data path dump skipped: client ENI %q subnet %q address %q MAC %q", eniID, subnetID, clientIP, mac)
		return
	}

	router := "vpc-" + p.vpcID
	addrRe := strings.Join(addrs, "|")
	flow := func(flags int) string {
		return fmt.Sprintf(`inport == "port-%s" && eth.src == %s && eth.dst == '"$RTRMAC"' && ip4.src == %s && ip4.dst == %s && ip.ttl == 64 && tcp.src == 40000 && tcp.dst == %d && tcp.flags == %d`,
			eniID, mac, clientIP, p.vip, p.port, flags)
	}
	cmds := []string{
		"sudo -n ovn-nbctl lr-nat-list " + router,
		"sudo -n ovn-nbctl lb-list | grep -F " + p.vip,
		"sudo -n ovn-sbctl lflow-list " + router + " | grep -E 'lr_(in|out)_[a-z_]*(nat|defrag|lb)' | grep -F " + p.vip + " | head -100",
		"RTRMAC=$(sudo -n ovn-nbctl get Logical_Router_Port rtr-" + subnetID + " mac | tr -d '\"'); echo router port MAC $RTRMAC; " +
			"sudo -n ovn-trace --ct=new subnet-" + subnetID + " '" + flow(2) + "' 2>&1 | head -150",
		"RTRMAC=$(sudo -n ovn-nbctl get Logical_Router_Port rtr-" + subnetID + " mac | tr -d '\"'); " +
			"sudo -n ovn-trace --ct=est subnet-" + subnetID + " '" + flow(16) + "' 2>&1 | head -150",
		"sudo -n ovs-appctl dpctl/dump-conntrack | grep -E '" + addrRe + "' | head -100",
	}
	ssh := harness.NewPeerSSH()
	for _, n := range cluster.Nodes {
		for _, cmd := range cmds {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			out, err := ssh.Run(ctx, n.Addr, cmd)
			cancel()
			t.Logf("NLB DIAG %s $ %s\n%s(err %v)", n.Name, cmd, out, err)
		}
	}
}
