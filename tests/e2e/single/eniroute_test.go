//go:build e2e

package single

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/require"
)

const (
	eniRouteVPCCIDR    = "10.98.0.0/16"
	eniRoutePubCIDR    = "10.98.1.0/24"
	eniRoutePrivCIDR   = "10.98.2.0/24"
	eniRouteInsideCIDR = "10.98.3.0/24"
	eniRouteProbeDst  = "8.8.8.8"
	// eniRouteConverge bounds how long a route or attribute change takes to
	// reach the datapath.
	eniRouteConverge = 90 * time.Second
)

// runENIRoute routes a private subnet's default route to the inside interface
// of an appliance instance that does its own NAT. The appliance is also the
// bastion. Stages after RouteReachesAppliance need the route; DeleteRoute runs last.
func runENIRoute(t *testing.T, fix *Fixture) {
	if !fix.PublicPool {
		t.Skip("the appliance is reached through a public address, which needs a public pool")
	}
	harness.Phase(t, "Single — route to a network interface: an appliance with its source/destination check disabled")
	c := fix.AWS
	amiID := needAMI(t, fix)
	instType, _ := harness.DiscoverNanoInstanceType(t, fix.Harness)
	keyName, keyPath := harness.EnsureKeyPair(t, fix.Harness)

	harness.Step(t, "create the VPC, its subnets and its internet gateway")
	vpcID := harness.CreateVPC(t, c, eniRouteVPCCIDR)
	t.Cleanup(func() { harness.DeleteVPC(t, c, vpcID) })
	pubSubnetID := harness.CreateSubnet(t, c, vpcID, eniRoutePubCIDR)
	t.Cleanup(func() { harness.DeleteSubnet(t, c, pubSubnetID) })
	privSubnetID := harness.CreateSubnet(t, c, vpcID, eniRoutePrivCIDR)
	t.Cleanup(func() { harness.DeleteSubnet(t, c, privSubnetID) })
	insideSubnetID := harness.CreateSubnet(t, c, vpcID, eniRouteInsideCIDR)
	t.Cleanup(func() { harness.DeleteSubnet(t, c, insideSubnetID) })
	_, err := c.EC2.ModifySubnetAttribute(&ec2.ModifySubnetAttributeInput{
		SubnetId: aws.String(pubSubnetID), MapPublicIpOnLaunch: &ec2.AttributeBooleanValue{Value: aws.Bool(true)},
	})
	require.NoError(t, err, "modify-subnet-attribute MapPublicIpOnLaunch")

	igwOut, err := c.EC2.CreateInternetGateway(&ec2.CreateInternetGatewayInput{})
	require.NoError(t, err, "create-internet-gateway")
	igwID := aws.StringValue(igwOut.InternetGateway.InternetGatewayId)
	t.Cleanup(func() {
		_, _ = c.EC2.DeleteInternetGateway(&ec2.DeleteInternetGatewayInput{InternetGatewayId: aws.String(igwID)})
	})
	_, err = c.EC2.AttachInternetGateway(&ec2.AttachInternetGatewayInput{InternetGatewayId: aws.String(igwID), VpcId: aws.String(vpcID)})
	require.NoError(t, err, "attach-internet-gateway")
	t.Cleanup(func() {
		_, _ = c.EC2.DetachInternetGateway(&ec2.DetachInternetGatewayInput{InternetGatewayId: aws.String(igwID), VpcId: aws.String(vpcID)})
	})
	pubRTB := eniRouteTable(t, c, vpcID, pubSubnetID)
	_, err = c.EC2.CreateRoute(&ec2.CreateRouteInput{
		RouteTableId: aws.String(pubRTB), DestinationCidrBlock: aws.String("0.0.0.0/0"), GatewayId: aws.String(igwID),
	})
	require.NoError(t, err, "create-route 0.0.0.0/0 -> %s", igwID)
	t.Cleanup(func() {
		_, _ = c.EC2.DeleteRoute(&ec2.DeleteRouteInput{RouteTableId: aws.String(pubRTB), DestinationCidrBlock: aws.String("0.0.0.0/0")})
	})

	sgOut, err := c.EC2.DescribeSecurityGroups(&ec2.DescribeSecurityGroupsInput{Filters: []*ec2.Filter{
		{Name: aws.String("vpc-id"), Values: []*string{aws.String(vpcID)}},
		{Name: aws.String("group-name"), Values: []*string{aws.String("default")}},
	}})
	require.NoError(t, err, "describe-security-groups default")
	require.NotEmpty(t, sgOut.SecurityGroups, "no default security group in %s", vpcID)
	sgID := aws.StringValue(sgOut.SecurityGroups[0].GroupId)
	harness.AuthorizeSSHIngress(t, c, sgID)
	// Forwarded traffic is admitted by address, as AWS requires; a group
	// reference does not admit traffic that an appliance forwards.
	_, err = c.EC2.AuthorizeSecurityGroupIngress(&ec2.AuthorizeSecurityGroupIngressInput{
		GroupId: aws.String(sgID),
		IpPermissions: []*ec2.IpPermission{{
			IpProtocol: aws.String("-1"), IpRanges: []*ec2.IpRange{{CidrIp: aws.String(eniRouteVPCCIDR)}},
		}},
	})
	require.NoError(t, err, "authorize all traffic from %s", eniRouteVPCCIDR)

	harness.Step(t, "run the appliance and the private instance")
	applianceID := eniRouteRunInstance(t, c, amiID, instType, keyName, pubSubnetID)
	privID := eniRouteRunInstance(t, c, amiID, instType, keyName, privSubnetID)
	appliance := harness.WaitForInstanceState(t, c, applianceID, "running")
	pubIP := aws.StringValue(appliance.PublicIpAddress)
	appliancePriv := aws.StringValue(appliance.PrivateIpAddress)
	require.NotEmpty(t, pubIP, "the appliance %s has no public address", applianceID)
	privIP := aws.StringValue(harness.WaitForInstanceState(t, c, privID, "running").PrivateIpAddress)
	require.NotEmpty(t, privIP, "the private instance %s has no private address", privID)
	harness.Detail(t, "appliance", applianceID, "public_ip", pubIP, "private_instance", privID, "private_ip", privIP)

	if !sshHealth.TryReady(t, pubIP, 22, keyPath, harness.SSHReadyBudget) {
		t.Fatalf("SSH to the appliance %s:22 never became ready within %s", pubIP, harness.SSHReadyBudget)
	}
	bastion := harness.SSHTarget{User: "ubuntu", Host: pubIP, Port: 22, KeyPath: keyPath}
	scpKey(t, keyPath, pubIP)
	_ = harness.RunSSH(t, bastion, "chmod 600 /tmp/key.pem")

	harness.Step(t, "attach the inside interface and disable its source/destination check")
	insideENI, insideIP, insideMAC := eniRouteInsideInterface(t, c, applianceID, insideSubnetID, sgID)
	_, err = c.EC2.ModifyNetworkInterfaceAttribute(&ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(insideENI), SourceDestCheck: &ec2.AttributeBooleanValue{Value: aws.Bool(false)},
	})
	require.NoError(t, err, "modify-network-interface-attribute SourceDestCheck=false %s", insideENI)
	attr, err := c.EC2.DescribeNetworkInterfaceAttribute(&ec2.DescribeNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(insideENI), Attribute: aws.String(ec2.NetworkInterfaceAttributeSourceDestCheck),
	})
	require.NoError(t, err, "describe-network-interface-attribute %s", insideENI)
	require.False(t, aws.BoolValue(attr.SourceDestCheck.Value), "the inside interface must report SourceDestCheck false")

	harness.Step(t, "configure the appliance to forward and translate")
	insideGW := strings.TrimSuffix(eniRouteInsideCIDR, "0/24") + "1"
	cfg := fmt.Sprintf(`set -e; IF=; for d in /sys/class/net/*; do [ "$(cat "$d/address" 2>/dev/null)" = %[1]s ] && IF=${d##*/}; done; `+
		`[ -n "$IF" ] || { echo "appliance-config missing"; exit 0; }; PRI=$(ip -4 route show default | awk '{print $5; exit}'); `+
		`sudo ip link set "$IF" up; sudo ip addr replace %[2]s/24 dev "$IF"; `+
		`sudo sysctl -qw net.ipv4.ip_forward=1 net.ipv4.conf.all.rp_filter=2 "net.ipv4.conf.$IF.rp_filter=2" "net.ipv4.conf.$PRI.rp_filter=2"; `+
		`sudo ip route replace %[3]s via %[4]s dev "$IF" table 4243; `+
		`sudo ip rule del iif "$PRI" lookup 4243 2>/dev/null || true; sudo ip rule add iif "$PRI" lookup 4243 priority 4243; `+
		`if command -v nft >/dev/null; then sudo nft delete table ip nva 2>/dev/null || true; sudo nft add table ip nva; `+
		`sudo nft add chain ip nva post '{ type nat hook postrouting priority 100; }'; sudo nft add rule ip nva post oifname "$PRI" masquerade; `+
		`else sudo iptables -t nat -C POSTROUTING -o "$PRI" -j MASQUERADE 2>/dev/null || sudo iptables -t nat -A POSTROUTING -o "$PRI" -j MASQUERADE; fi; `+
		`echo "appliance-config ok $IF $PRI"`, harness.ShellQuote(insideMAC), insideIP, eniRoutePrivCIDR, insideGW)
	var ifaces []string
	harness.EventuallyErr(t, func() error {
		out, rerr := runSSHQuiet(bastion, cfg)
		if rerr != nil {
			return fmt.Errorf("%w: %s", rerr, strings.TrimSpace(out))
		}
		i := strings.Index(out, "appliance-config ok ")
		if i < 0 {
			return fmt.Errorf("appliance not configured yet: %s", strings.TrimSpace(out))
		}
		ifaces = strings.Fields(out[i+len("appliance-config ok "):])
		return nil
	}, 90*time.Second, 3*time.Second)
	require.Len(t, ifaces, 2, "the appliance reports its inside and primary interface names")
	insideIF, primaryIF := ifaces[0], ifaces[1]

	harness.Step(t, "wait for SSH to the private instance through the appliance")
	harness.EventuallyErr(t, func() error {
		out, gerr := harness.GuestExecViaBastion(bastion, privIP, "hostname", 30*time.Second)
		if gerr != nil || strings.TrimSpace(out) == "" {
			return fmt.Errorf("private instance not reachable yet: %v %q", gerr, strings.TrimSpace(out))
		}
		return nil
	}, 3*time.Minute, 5*time.Second)

	harness.Step(t, "route the private subnet's default route to %s", insideENI)
	privRTB := eniRouteTable(t, c, vpcID, privSubnetID)
	_, err = c.EC2.CreateRoute(&ec2.CreateRouteInput{
		RouteTableId: aws.String(privRTB), DestinationCidrBlock: aws.String("0.0.0.0/0"), NetworkInterfaceId: aws.String(insideENI),
	})
	require.NoError(t, err, "create-route 0.0.0.0/0 -> %s", insideENI)
	routeDeleted := false
	t.Cleanup(func() {
		if !routeDeleted {
			_, _ = c.EC2.DeleteRoute(&ec2.DeleteRouteInput{RouteTableId: aws.String(privRTB), DestinationCidrBlock: aws.String("0.0.0.0/0")})
		}
	})
	route := eniRouteDescribe(t, c, privRTB)
	require.Equal(t, insideENI, aws.StringValue(route.NetworkInterfaceId))
	require.Equal(t, applianceID, aws.StringValue(route.InstanceId))
	require.Equal(t, ec2.RouteStateActive, aws.StringValue(route.State))

	ping := fmt.Sprintf("ping -c 2 -W 3 %s >/dev/null 2>&1 && echo ping-ok || echo ping-fail", eniRouteProbeDst)
	capture := func(iface, filter string, send func()) bool {
		start := fmt.Sprintf("sudo rm -f /tmp/eniroute.cap; (sudo timeout 20 tcpdump -lni %s -c 1 %s </dev/null >/tmp/eniroute.cap 2>&1 &); sleep 2; echo started",
			iface, harness.ShellQuote(filter))
		out, serr := runSSHQuiet(bastion, start)
		require.NoErrorf(t, serr, "start tcpdump on the appliance: %s", out)
		send()
		out, _ = runSSHQuiet(bastion, "sleep 3; sudo pkill -INT -f '[t]cpdump -lni' 2>/dev/null; sleep 1; cat /tmp/eniroute.cap")
		require.Containsf(t, out, " captured", "tcpdump did not run on the appliance: %s", out)
		return !strings.Contains(out, "0 packets captured")
	}
	sendPing := func() { _, _ = harness.GuestExecViaBastion(bastion, privIP, ping, 30*time.Second) }

	routed := t.Run("RouteReachesAppliance", func(t *testing.T) {
		out, err := runSSHQuiet(bastion, "command -v tcpdump")
		require.NoErrorf(t, err, "the guest image has no tcpdump: %s", out)
		filter := fmt.Sprintf("icmp and src %s and dst %s", privIP, eniRouteProbeDst)
		harness.EventuallyErr(t, func() error {
			if !capture(insideIF, filter, sendPing) {
				return fmt.Errorf("no packet from %s to %s reached %s on the appliance", privIP, eniRouteProbeDst, insideIF)
			}
			return nil
		}, eniRouteConverge, 5*time.Second)
	})
	if !routed {
		t.Fatalf("the route never delivered to the appliance; the stages that need it would only time out")
	}

	t.Run("InternetThroughAppliance", func(t *testing.T) {
		out, _ := runSSHQuiet(bastion, ping)
		if !strings.Contains(out, "ping-ok") {
			t.Skip("the appliance itself has no internet egress on this host network")
		}
		harness.EventuallyErr(t, func() error {
			got, gerr := harness.GuestExecViaBastion(bastion, privIP, ping, 30*time.Second)
			if gerr != nil || !strings.Contains(got, "ping-ok") {
				return fmt.Errorf("private instance cannot reach %s through the appliance: %v %q", eniRouteProbeDst, gerr, strings.TrimSpace(got))
			}
			return nil
		}, eniRouteConverge, 5*time.Second)
	})

	// The private guest forges the inside interface's address, which the default
	// group admits by its self-reference and the VPC CIDR rule. No ACL refuses it,
	// so only the address lock on the sender's port can drop it.
	t.Run("ForgedSourceDropped", func(t *testing.T) {
		dev := "$(ip -4 route show default | awk '{print $5; exit}')"
		add := fmt.Sprintf("sudo ip addr replace %s/32 dev %s && echo forged-ok", insideIP, dev)
		out, err := harness.GuestExecViaBastion(bastion, privIP, add, 30*time.Second)
		require.NoErrorf(t, err, "add the forged address on the private instance: %s", out)
		require.Contains(t, out, "forged-ok")
		t.Cleanup(func() {
			_, _ = harness.GuestExecViaBastion(bastion, privIP, fmt.Sprintf("sudo ip addr del %s/32 dev %s", insideIP, dev), 30*time.Second)
		})
		send := func(src string) func() {
			return func() { _, _ = vpceTCPProbe(bastion, privIP, src, appliancePriv, 22) }
		}
		filter := func(src string) string { return fmt.Sprintf("tcp dst port 22 and src %s", src) }
		require.True(t, capture(primaryIF, filter(privIP), send(privIP)), "control: a packet from the private instance's own address must reach the appliance")
		require.False(t, capture(primaryIF, filter(insideIP), send(insideIP)),
			"a packet from %s, a member of the default group that the sender does not hold, must not leave a port with the check enabled", insideIP)
	})

	t.Run("DeleteRoute", func(t *testing.T) {
		_, err := c.EC2.DeleteRoute(&ec2.DeleteRouteInput{RouteTableId: aws.String(privRTB), DestinationCidrBlock: aws.String("0.0.0.0/0")})
		require.NoError(t, err, "delete-route 0.0.0.0/0")
		routeDeleted = true
		filter := fmt.Sprintf("icmp and src %s and dst %s", privIP, eniRouteProbeDst)
		harness.EventuallyErr(t, func() error {
			if capture(insideIF, filter, sendPing) {
				return fmt.Errorf("a packet from %s still reaches the appliance after the route was deleted", privIP)
			}
			return nil
		}, eniRouteConverge, 5*time.Second)
		got, _ := harness.GuestExecViaBastion(bastion, privIP, ping, 30*time.Second)
		require.NotContains(t, got, "ping-ok", "the private instance must have no internet egress without the route")
	})
}

// eniRouteTable creates a route table in vpcID associated with subnetID.
func eniRouteTable(t *testing.T, c *harness.AWSClient, vpcID, subnetID string) string {
	t.Helper()
	out, err := c.EC2.CreateRouteTable(&ec2.CreateRouteTableInput{VpcId: aws.String(vpcID)})
	require.NoError(t, err, "create-route-table")
	rtbID := aws.StringValue(out.RouteTable.RouteTableId)
	t.Cleanup(func() { _, _ = c.EC2.DeleteRouteTable(&ec2.DeleteRouteTableInput{RouteTableId: aws.String(rtbID)}) })
	assoc, err := c.EC2.AssociateRouteTable(&ec2.AssociateRouteTableInput{RouteTableId: aws.String(rtbID), SubnetId: aws.String(subnetID)})
	require.NoError(t, err, "associate-route-table %s <- %s", rtbID, subnetID)
	t.Cleanup(func() {
		_, _ = c.EC2.DisassociateRouteTable(&ec2.DisassociateRouteTableInput{AssociationId: assoc.AssociationId})
	})
	return rtbID
}

// eniRouteRunInstance launches one instance into subnetID and terminates it at cleanup.
func eniRouteRunInstance(t *testing.T, c *harness.AWSClient, amiID, instType, keyName, subnetID string) string {
	t.Helper()
	out, err := c.EC2.RunInstances(&ec2.RunInstancesInput{
		ImageId: aws.String(amiID), InstanceType: aws.String(instType), KeyName: aws.String(keyName),
		SubnetId: aws.String(subnetID), MinCount: aws.Int64(1), MaxCount: aws.Int64(1),
	})
	require.NoError(t, err, "run-instances in %s", subnetID)
	require.NotEmpty(t, out.Instances, "run-instances returned no instance")
	id := aws.StringValue(out.Instances[0].InstanceId)
	t.Cleanup(func() {
		_, _ = c.EC2.TerminateInstances(&ec2.TerminateInstancesInput{InstanceIds: []*string{aws.String(id)}})
		_ = harness.WaitForInstanceStateSoft(c, id, "terminated", 5*time.Minute)
	})
	return id
}

// eniRouteInsideInterface creates an interface in subnetID and attaches it to
// instanceID as device 1. Cleanup detaches and deletes it.
func eniRouteInsideInterface(t *testing.T, c *harness.AWSClient, instanceID, subnetID, sgID string) (id, ip, mac string) {
	t.Helper()
	out, err := c.EC2.CreateNetworkInterface(&ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetID), Groups: []*string{aws.String(sgID)}, Description: aws.String("eniroute-e2e-inside"),
	})
	require.NoError(t, err, "create-network-interface")
	id = aws.StringValue(out.NetworkInterface.NetworkInterfaceId)
	ip = aws.StringValue(out.NetworkInterface.PrivateIpAddress)
	mac = strings.ToLower(aws.StringValue(out.NetworkInterface.MacAddress))
	t.Cleanup(func() {
		_, _ = c.EC2.DeleteNetworkInterface(&ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: aws.String(id)})
	})
	att, err := c.EC2.AttachNetworkInterface(&ec2.AttachNetworkInterfaceInput{
		NetworkInterfaceId: aws.String(id), InstanceId: aws.String(instanceID), DeviceIndex: aws.Int64(1),
	})
	require.NoError(t, err, "attach-network-interface %s", id)
	t.Cleanup(func() {
		_, _ = c.EC2.DetachNetworkInterface(&ec2.DetachNetworkInterfaceInput{AttachmentId: att.AttachmentId})
		_ = waitForENIStatusSoft(c, id, "available", 2*time.Minute)
	})
	waitForENIAttached(t, c, id, instanceID)
	harness.Detail(t, "inside_eni", id, "inside_ip", ip, "inside_mac", mac)
	return id, ip, mac
}

// eniRouteDescribe returns rtbID's 0.0.0.0/0 route.
func eniRouteDescribe(t *testing.T, c *harness.AWSClient, rtbID string) *ec2.Route {
	t.Helper()
	out, err := c.EC2.DescribeRouteTables(&ec2.DescribeRouteTablesInput{RouteTableIds: []*string{aws.String(rtbID)}})
	require.NoError(t, err, "describe-route-tables %s", rtbID)
	require.Len(t, out.RouteTables, 1)
	for _, r := range out.RouteTables[0].Routes {
		if aws.StringValue(r.DestinationCidrBlock) == "0.0.0.0/0" {
			return r
		}
	}
	t.Fatalf("route table %s has no 0.0.0.0/0 route", rtbID)
	return nil
}
