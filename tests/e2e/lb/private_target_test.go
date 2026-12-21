//go:build e2e

package lb

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// lbPrivSubnetCIDR is a subnet of the shared VPC whose route table has no
	// default route, so the VPC router drops its egress to the internet.
	lbPrivSubnetCIDR = "10.200.2.0/24"

	// egressDstPort is the peer port that the private target tries to reach.
	egressDstPort = 22

	// egressChecks is how many egress attempts after the inbound check must
	// all be blocked.
	egressChecks = 3
)

// createPrivateSubnet adds a subnet in the zone of the shared subnet, with its
// own route table that holds only the local route.
func createPrivateSubnet(t *testing.T, c *harness.AWSClient, f *sharedFixture) {
	t.Helper()
	pub, err := c.EC2.DescribeSubnets(&ec2.DescribeSubnetsInput{SubnetIds: []*string{aws.String(f.SubnetID)}})
	require.NoError(t, err)
	require.Len(t, pub.Subnets, 1)
	sn, err := c.EC2.CreateSubnet(&ec2.CreateSubnetInput{
		VpcId:            aws.String(f.VPCID),
		CidrBlock:        aws.String(lbPrivSubnetCIDR),
		AvailabilityZone: pub.Subnets[0].AvailabilityZone,
	})
	require.NoError(t, err)
	f.PrivSubnetID = aws.StringValue(sn.Subnet.SubnetId)
	rt, err := c.EC2.CreateRouteTable(&ec2.CreateRouteTableInput{VpcId: aws.String(f.VPCID)})
	require.NoError(t, err)
	f.PrivRouteTableID = aws.StringValue(rt.RouteTable.RouteTableId)
	assoc, err := c.EC2.AssociateRouteTable(&ec2.AssociateRouteTableInput{
		RouteTableId: aws.String(f.PrivRouteTableID),
		SubnetId:     aws.String(f.PrivSubnetID),
	})
	require.NoError(t, err)
	f.privAssociationID = aws.StringValue(assoc.AssociationId)
	t.Logf("private subnet: %s (route table %s, no default route)", f.PrivSubnetID, f.PrivRouteTableID)
}

func deletePrivateSubnet(t *testing.T, c *harness.AWSClient, f *sharedFixture) {
	t.Helper()
	if f.privAssociationID != "" {
		if _, err := c.EC2.DisassociateRouteTable(&ec2.DisassociateRouteTableInput{AssociationId: aws.String(f.privAssociationID)}); err != nil {
			t.Logf("disassociate private route table: %v", err)
		}
	}
	if f.PrivRouteTableID != "" {
		if _, err := c.EC2.DeleteRouteTable(&ec2.DeleteRouteTableInput{RouteTableId: aws.String(f.PrivRouteTableID)}); err != nil {
			t.Logf("delete private route table: %v", err)
		}
	}
	if f.PrivSubnetID != "" {
		if _, err := c.EC2.DeleteSubnet(&ec2.DeleteSubnetInput{SubnetId: aws.String(f.PrivSubnetID)}); err != nil {
			t.Logf("delete private subnet: %v", err)
		}
	}
}

// launchPrivateTarget starts the app responder in the private subnet and does
// not wait for it, so it boots while the other fixture instances do.
func launchPrivateTarget(t *testing.T, c *harness.AWSClient, f *sharedFixture, peer string) {
	t.Helper()
	out, err := c.EC2.RunInstances(&ec2.RunInstancesInput{
		ImageId:      aws.String(f.AMIID),
		InstanceType: aws.String(f.InstanceType),
		KeyName:      aws.String(lbKeyName),
		SubnetId:     aws.String(f.PrivSubnetID),
		MinCount:     aws.Int64(1),
		MaxCount:     aws.Int64(1),
		UserData:     aws.String(base64Encode(privateTargetUserData(peer, egressDstPort))),
	})
	require.NoError(t, err, "run-instances private target")
	require.NotEmpty(t, out.Instances)
	f.PrivTargetID = aws.StringValue(out.Instances[0].InstanceId)
	t.Logf("private target: %s", f.PrivTargetID)
}

// privateTargetUserData is the app responder plus a loop that tries, every
// 2 s, to open a TCP connection from the listener port to dst. Each attempt
// writes one console line: blocked (no answer), open (an answer or a reset,
// so the packet left the VPC), or an error that proves nothing.
func privateTargetUserData(dst string, port int) string {
	return appUserData + fmt.Sprintf(`
echo "LBHOST $(hostname)" > /dev/console
cat > /tmp/egress.py << 'PYEOF'
import socket, sys, time
dst, port, src = sys.argv[1], int(sys.argv[2]), %d
for n in range(1, 901):
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEPORT, 1)
    s.settimeout(2)
    try:
        s.bind(("0.0.0.0", src))
    except OSError as e:
        r = "bind-error " + type(e).__name__
    else:
        try:
            s.connect((dst, port))
            r = "open connected"
        except (socket.timeout, TimeoutError):
            r = "blocked"
        except ConnectionRefusedError:
            r = "open refused"
        except OSError as e:
            r = "error " + type(e).__name__
    s.close()
    with open("/dev/console", "w") as c:
        c.write("LBEGRESS %%d %%s\n" %% (n, r))
    time.sleep(2)
PYEOF
nohup python3 /tmp/egress.py %s %d > /dev/null 2>&1 &
`, tcpPort, dst, port)
}

var (
	egressLine = regexp.MustCompile(`LBEGRESS (\d+) (\S+)`)
	hostLine   = regexp.MustCompile(`LBHOST (\S+)`)
)

// egressResults returns the result of each egress attempt by number, and the
// hostname of the target.
func egressResults(c *harness.AWSClient, id string) (map[int]string, string, error) {
	out, err := harness.InstanceConsole(c, id)
	if err != nil {
		return nil, "", err
	}
	res := make(map[int]string)
	for _, m := range egressLine.FindAllStringSubmatch(out, -1) {
		n, _ := strconv.Atoi(m[1])
		res[n] = m[2]
	}
	host := ""
	if m := hostLine.FindStringSubmatch(out); m != nil {
		host = m[1]
	}
	return res, host, nil
}

func lastAttempt(res map[int]string) int {
	last := 0
	for n := range res {
		last = max(last, n)
	}
	return last
}

// checkPrivateTarget proves the reply path of a target in a subnet with no
// default route: the external client got answers from it through the VIP, and
// it cannot open a new connection to the internet from the listener port.
func checkPrivateTarget(t *testing.T, c *harness.AWSClient, f *sharedFixture, peer, vip, label string, remote harness.TrafficResult) {
	t.Helper()
	start := time.Now()
	defer func() {
		t.Logf("OBSERVATION nlb-private-target: %s check took %d ms", label, time.Since(start).Milliseconds())
	}()
	var host string
	harness.EventuallyErr(t, func() error {
		_, h, err := egressResults(c, f.PrivTargetID)
		if err != nil {
			return err
		}
		if h == "" {
			return fmt.Errorf("private target has not written its hostname")
		}
		host = h
		return nil
	}, 2*time.Minute, 2*time.Second)

	require.Positivef(t, remote.Distribution[host], "%s: the external client got no answer from the private target %s: %d of %d succeeded: %v",
		label, host, remote.Successful, remote.Total, remote.Distribution)
	assert.Equalf(t, remote.Total, remote.Successful, "%s: every external request must be answered: %v", label, remote.Distribution)

	res, _, err := egressResults(c, f.PrivTargetID)
	require.NoError(t, err)
	from := lastAttempt(res)
	require.Positive(t, from, "%s: the private target made no egress attempt", label)
	harness.EventuallyErr(t, func() error {
		var err error
		if res, _, err = egressResults(c, f.PrivTargetID); err != nil {
			return err
		}
		if got := lastAttempt(res) - from; got < egressChecks {
			return fmt.Errorf("%d of %d egress attempts after the inbound check", got, egressChecks)
		}
		return nil
	}, 30*time.Second, 2*time.Second)
	for n := from + 1; n <= from+egressChecks; n++ {
		assert.Equalf(t, "blocked", res[n], "%s: egress attempt %d from port %d of the private target must get no answer", label, n, tcpPort)
	}
}

// onPrivateTargetFailure dumps the console of the private target and its
// reply path when the test fails.
func onPrivateTargetFailure(t *testing.T, c *harness.AWSClient, f *sharedFixture, peer, vip string) {
	t.Helper()
	harness.OnFailure(t, func() {
		harness.DumpInstanceConsole(t, c, f.PrivTargetID, harness.ArtifactDir(t, harness.LoadEnv(t)), "private-target-console.log")
		dumpNLBReplyPath(t, c, f, vip, peer)
	})
}

// lbPublicVIP returns the public address of each subnet mapping.
func lbPublicVIP(t *testing.T, c *harness.AWSClient, arn string) []string {
	t.Helper()
	out, err := c.ELBv2.DescribeLoadBalancers(&elbv2.DescribeLoadBalancersInput{LoadBalancerArns: []*string{aws.String(arn)}})
	require.NoError(t, err)
	require.Len(t, out.LoadBalancers, 1)
	var vips []string
	for _, az := range out.LoadBalancers[0].AvailabilityZones {
		for _, a := range az.LoadBalancerAddresses {
			if v := aws.StringValue(a.IpAddress); v != "" {
				vips = append(vips, v)
			}
		}
	}
	return vips
}

// externalPoolOwnsByToken reports whether the cluster's external pool can find
// an address by owner. A DHCP pool cannot, so an internet-facing NLB on OVN
// needs an Elastic IP there. The runner sets SPINIFEX_E2E_EXTERNAL_POOL.
func externalPoolOwnsByToken() bool {
	return !strings.EqualFold(os.Getenv("SPINIFEX_E2E_EXTERNAL_POOL"), "dhcp")
}

func allocatePublicAddress(t *testing.T, c *harness.AWSClient, f *sharedFixture) {
	t.Helper()
	out, err := c.EC2.AllocateAddress(&ec2.AllocateAddressInput{Domain: aws.String("vpc")})
	require.NoError(t, err, "allocate-address for the internet-facing NLB")
	f.PublicAllocationID = aws.StringValue(out.AllocationId)
	t.Logf("NLB Elastic IP: %s", f.PublicAllocationID)
}

// releasePublicAddress retries while the load balancer delete still holds the
// address.
func releasePublicAddress(t *testing.T, c *harness.AWSClient, f *sharedFixture) {
	t.Helper()
	if f.PublicAllocationID == "" {
		return
	}
	deadline := time.Now().Add(sgDependencyBound)
	for {
		_, err := c.EC2.ReleaseAddress(&ec2.ReleaseAddressInput{AllocationId: aws.String(f.PublicAllocationID)})
		if err == nil || time.Now().After(deadline) {
			if err != nil {
				t.Logf("release address %s: %v", f.PublicAllocationID, err)
			}
			return
		}
		time.Sleep(5 * time.Second)
	}
}

// dumpNLBReplyPath logs on every node what decides the reply of the private
// target: the QoS rows and their flows on its switch, the router policies and
// their flows, a trace of a reply and of a new connection from the listener
// port, and the conntrack entries of the target.
func dumpNLBReplyPath(t *testing.T, c *harness.AWSClient, f *sharedFixture, vip, peer string) {
	t.Helper()
	cluster, err := harness.ClusterFromEnv()
	if err != nil {
		t.Logf("NLB reply path dump skipped: %v", err)
		return
	}
	eni := harness.InstanceENI(t, c, f.PrivTargetID)
	target, mac := privateIP(eni), aws.StringValue(eni.MacAddress)
	eniID := aws.StringValue(eni.NetworkInterfaceId)
	for _, a := range []string{target, vip, peer} {
		if _, err := netip.ParseAddr(a); err != nil {
			t.Logf("NLB reply path dump skipped: bad address %q", a)
			return
		}
	}
	if !ovnIDRegex.MatchString(f.VPCID) || !ovnIDRegex.MatchString(f.PrivSubnetID) || !ovnIDRegex.MatchString(eniID) ||
		!regexp.MustCompile(`^[0-9a-f:]{17}$`).MatchString(mac) {
		t.Logf("NLB reply path dump skipped: VPC %q subnet %q ENI %q MAC %q", f.VPCID, f.PrivSubnetID, eniID, mac)
		return
	}
	router, sw := "vpc-"+f.VPCID, "subnet-"+f.PrivSubnetID
	rtrMAC := "RTRMAC=$(sudo -n ovn-nbctl get Logical_Router_Port rtr-" + f.PrivSubnetID + " mac | tr -d '\"'); echo router port MAC $RTRMAC; "
	flow := func(flags int) string {
		return fmt.Sprintf(`inport == "port-%s" && eth.src == %s && eth.dst == '"$RTRMAC"' && ip4.src == %s && ip4.dst == %s && ip.ttl == 64 && tcp.src == %d && tcp.dst == 40000 && tcp.flags == %d`,
			eniID, mac, target, peer, tcpPort, flags)
	}
	cmds := []string{
		"sudo -n ovn-nbctl --columns=match,action,priority,direction,external_ids list QoS",
		"sudo -n ovn-nbctl lr-policy-list " + router,
		"sudo -n ovn-sbctl lflow-list " + sw + " | grep -E 'ls_in_qos' | head -50",
		"sudo -n ovn-sbctl lflow-list " + router + " | grep -E 'lr_in_policy' | head -80",
		rtrMAC + "sudo -n ovn-trace --ct=est,rpl " + sw + " '" + flow(16) + "' 2>&1 | head -200",
		rtrMAC + "sudo -n ovn-trace --ct=new " + sw + " '" + flow(2) + "' 2>&1 | head -200",
		"sudo -n ovs-appctl dpctl/dump-conntrack | grep -F " + target + " | head -50",
		"sudo -n ovs-appctl dpctl/dump-flows | grep -F " + target + " | head -50",
	}
	ssh := harness.NewPeerSSH()
	for _, n := range cluster.Nodes {
		for _, cmd := range cmds {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			out, err := ssh.Run(ctx, n.Addr, cmd)
			cancel()
			t.Logf("NLB REPLY DIAG %s $ %s\n%s(err %v)", n.Name, cmd, out, err)
		}
	}
}
