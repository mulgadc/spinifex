//go:build e2e

package gwlb

import (
	_ "embed"
	"encoding/base64"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

//go:embed testdata/appliance-userdata.sh
var applianceUserData string

const (
	providerCIDR      = "10.230.0.0/16"
	applianceSubnet   = "10.230.1.0/24"
	consumerCIDR      = "10.231.0.0/16"
	endpointSubnet    = "10.231.1.0/24"
	appSubnet         = "10.231.2.0/24"
	clientSubnet      = "10.231.3.0/24"
	gwlbHeaderBytes   = 68
	failoverWindow    = 3 * time.Minute
	clientLoopSeconds = 1500
)

// world is the provider and consumer state that the phases share.
type world struct {
	provider, consumer *harness.AWSClient
	consumerAccount    string
	amiID, instType    string

	providerVPC, applianceSubnetID, providerSG string
	appliances                                 []string
	tgArn, lbArn, serviceID, serviceName       string

	consumerVPC, endpointSubnetID, appSubnetID, clientSubnetID string
	endpointID, appIP                                          string
	appRTB, clientRTB                                          string
	app, client                                                string
}

// TestGatewayLoadBalancer sends east-west traffic between two subnets of a
// consumer VPC through a gateway load balancer endpoint, to appliances behind a
// gateway load balancer in another account, and checks the options, the MTU
// boundary, health failover, the edge association rules and the delete order.
func TestGatewayLoadBalancer(t *testing.T) {
	env := harness.LoadEnv(t)
	artifacts := harness.ArtifactDir(t, env)
	w := &world{provider: harness.NewAWSClient(t, env)}
	w.amiID = harness.PreferredAMI(t, w.provider)
	w.instType = harness.FirstNanoInstanceType(t, w.provider)

	harness.Phase(t, "Creating the consumer account")
	carousel := harness.NewAccountCarousel()
	consumer := carousel.Add(t, env, "gwlb-e2e-consumer",
		harness.SpxAdminAccountCreate(t, fmt.Sprintf("GWLB E2E Consumer %d", time.Now().Unix()), ""))
	w.consumer, w.consumerAccount = consumer.Client, consumer.AccountID

	w.setupProvider(t)
	w.setupConsumer(t)
	harness.OnFailure(t, func() {
		for _, id := range w.appliances {
			harness.DumpInstanceConsole(t, w.provider, id, artifacts, "appliance-"+id+".log")
		}
		if w.client != "" {
			harness.DumpInstanceConsole(t, w.consumer, w.client, artifacts, "client.log")
		}
	})

	t.Run("EastWestThroughTheAppliance", w.eastWest)
	t.Run("MTUBoundary", w.mtuBoundary)
	t.Run("EdgeAssociationRules", w.edgeAssociation)
	t.Run("HealthFailover", w.failover)
	t.Run("DeleteOrder", w.deleteOrder)
}

func (w *world) setupProvider(t *testing.T) {
	c := w.provider
	harness.Phase(t, "Provider VPC %s with two appliances", providerCIDR)
	w.providerVPC = createVPC(t, c, providerCIDR)
	w.applianceSubnetID = createSubnet(t, c, w.providerVPC, applianceSubnet)
	w.providerSG = defaultSG(t, c, w.providerVPC)
	harness.AuthorizeTCPIngress(t, c, w.providerSG, 80)
	_, err := c.EC2.AuthorizeSecurityGroupIngress(&ec2.AuthorizeSecurityGroupIngressInput{
		GroupId: aws.String(w.providerSG),
		IpPermissions: []*ec2.IpPermission{{
			IpProtocol: aws.String("udp"), FromPort: aws.Int64(6081), ToPort: aws.Int64(6081),
			IpRanges: []*ec2.IpRange{{CidrIp: aws.String(providerCIDR)}},
		}},
	})
	require.NoError(t, err)

	for range 2 {
		w.appliances = append(w.appliances, runInstance(t, c, w.amiID, w.instType, w.applianceSubnetID, applianceUserData))
	}

	tg, err := c.ELBv2.CreateTargetGroup(&elbv2.CreateTargetGroupInput{
		Name: aws.String("gwlb-e2e-tg"), Protocol: aws.String("GENEVE"), Port: aws.Int64(6081),
		VpcId: aws.String(w.providerVPC), HealthCheckProtocol: aws.String("TCP"), HealthCheckPort: aws.String("80"),
	})
	skipIfNotOffered(t, err)
	require.NoError(t, err)
	w.tgArn = aws.StringValue(tg.TargetGroups[0].TargetGroupArn)
	t.Cleanup(func() {
		_, _ = c.ELBv2.DeleteTargetGroup(&elbv2.DeleteTargetGroupInput{TargetGroupArn: aws.String(w.tgArn)})
	})
	targets := make([]*elbv2.TargetDescription, len(w.appliances))
	for i, id := range w.appliances {
		targets[i] = &elbv2.TargetDescription{Id: aws.String(id)}
	}
	_, err = c.ELBv2.RegisterTargets(&elbv2.RegisterTargetsInput{TargetGroupArn: aws.String(w.tgArn), Targets: targets})
	require.NoError(t, err)

	lb, err := c.ELBv2.CreateLoadBalancer(&elbv2.CreateLoadBalancerInput{
		Name: aws.String("gwlb-e2e"), Type: aws.String("gateway"), Subnets: []*string{aws.String(w.applianceSubnetID)},
	})
	skipIfNotOffered(t, err)
	require.NoError(t, err)
	w.lbArn = aws.StringValue(lb.LoadBalancers[0].LoadBalancerArn)
	t.Cleanup(func() {
		_, _ = c.ELBv2.DeleteLoadBalancer(&elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(w.lbArn)})
	})
	_, err = c.ELBv2.CreateListener(&elbv2.CreateListenerInput{
		LoadBalancerArn: aws.String(w.lbArn),
		DefaultActions:  []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: aws.String(w.tgArn)}},
	})
	require.NoError(t, err)
	harness.WaitForLBActive(t, c, w.lbArn, "gwlb", 10*time.Minute)
	harness.WaitForTargetsHealthy(t, c, w.tgArn, 2, "gwlb", 5*time.Minute)

	svc, err := c.EC2.CreateVpcEndpointServiceConfiguration(&ec2.CreateVpcEndpointServiceConfigurationInput{
		GatewayLoadBalancerArns: []*string{aws.String(w.lbArn)}, AcceptanceRequired: aws.Bool(true),
	})
	require.NoError(t, err)
	w.serviceID = aws.StringValue(svc.ServiceConfiguration.ServiceId)
	w.serviceName = aws.StringValue(svc.ServiceConfiguration.ServiceName)
	t.Cleanup(func() {
		_, _ = c.EC2.DeleteVpcEndpointServiceConfigurations(&ec2.DeleteVpcEndpointServiceConfigurationsInput{
			ServiceIds: []*string{aws.String(w.serviceID)},
		})
	})
	_, err = c.EC2.ModifyVpcEndpointServicePermissions(&ec2.ModifyVpcEndpointServicePermissionsInput{
		ServiceId:            aws.String(w.serviceID),
		AddAllowedPrincipals: []*string{aws.String("arn:aws:iam::" + w.consumerAccount + ":root")},
	})
	require.NoError(t, err)
}

func (w *world) setupConsumer(t *testing.T) {
	c := w.consumer
	harness.Phase(t, "Consumer VPC %s with an endpoint, an app and a client", consumerCIDR)
	w.consumerVPC = createVPC(t, c, consumerCIDR)
	w.endpointSubnetID = createSubnet(t, c, w.consumerVPC, endpointSubnet)
	w.appSubnetID = createSubnet(t, c, w.consumerVPC, appSubnet)
	w.clientSubnetID = createSubnet(t, c, w.consumerVPC, clientSubnet)

	ep, err := c.EC2.CreateVpcEndpoint(&ec2.CreateVpcEndpointInput{
		VpcEndpointType: aws.String("GatewayLoadBalancer"), VpcId: aws.String(w.consumerVPC),
		ServiceName: aws.String(w.serviceName), SubnetIds: []*string{aws.String(w.endpointSubnetID)},
	})
	require.NoError(t, err)
	w.endpointID = aws.StringValue(ep.VpcEndpoint.VpcEndpointId)
	assert.Equal(t, "pendingAcceptance", aws.StringValue(ep.VpcEndpoint.State))
	t.Cleanup(func() { w.deleteEndpoint(t) })

	acc, err := w.provider.EC2.AcceptVpcEndpointConnections(&ec2.AcceptVpcEndpointConnectionsInput{
		ServiceId: aws.String(w.serviceID), VpcEndpointIds: []*string{aws.String(w.endpointID)},
	})
	require.NoError(t, err)
	require.Empty(t, acc.Unsuccessful)
	waitEndpointState(t, c, w.endpointID, "available", 5*time.Minute)

	w.app = runInstance(t, c, w.amiID, w.instType, w.appSubnetID, appUserData)
	w.appIP = harness.InstancePrivateIP(t, c, w.app)

	w.appRTB = routeTableVia(t, c, w.consumerVPC, w.appSubnetID, clientSubnet, w.endpointID)
	w.clientRTB = routeTableVia(t, c, w.consumerVPC, w.clientSubnetID, appSubnet, w.endpointID)

	w.client = runInstance(t, c, w.amiID, w.instType, w.clientSubnetID, clientUserData(w.appIP))
}

// eastWest checks that both directions of a flow cross an appliance with the
// endpoint ID, attachment 0 and a flow cookie.
func (w *world) eastWest(t *testing.T) {
	waitConsole(t, w.consumer, w.client, "GWLBPROBE done", 10*time.Minute)
	out, err := harness.InstanceConsole(w.consumer, w.client)
	require.NoError(t, err)
	require.Contains(t, out, "GWLBPROBE ok", "the client never reached the app through the endpoint")

	vpce := endpointOptionHex(t, w.endpointID)
	clientIP := harness.InstancePrivateIP(t, w.consumer, w.client)
	seen := map[string]bool{}
	for _, id := range w.appliances {
		log, err := harness.InstanceConsole(w.provider, id)
		require.NoError(t, err)
		for _, m := range optLine.FindAllStringSubmatch(log, -1) {
			assert.Equal(t, vpce, m[1], "option 1 is the endpoint ID")
			assert.Equal(t, "0000000000000000", m[2], "option 2 is attachment 0")
			assert.NotEmpty(t, m[3], "option 3 is the flow cookie")
			seen[m[4]+">"+m[5]] = true
		}
	}
	assert.True(t, seen[clientIP+">"+w.appIP], "the request crossed an appliance")
	assert.True(t, seen[w.appIP+">"+clientIP], "the reply crossed an appliance")
}

// mtuBoundary checks that the largest packet a node can encapsulate passes,
// and one byte more is dropped with no fragmentation.
func (w *world) mtuBoundary(t *testing.T) {
	waitConsole(t, w.consumer, w.client, "GWLBMTU done", 5*time.Minute)
	out, err := harness.InstanceConsole(w.consumer, w.client)
	require.NoError(t, err)
	assert.Contains(t, out, "GWLBMTU fit pass", "a packet of the guest MTU minus %d bytes passes", gwlbHeaderBytes)
	assert.Contains(t, out, "GWLBMTU over fail", "one byte more is dropped")
}

// edgeAssociation checks the internet gateway association rules on a table
// that sends inbound traffic for the app subnet to the endpoint.
func (w *world) edgeAssociation(t *testing.T) {
	c := w.consumer
	igw, err := c.EC2.CreateInternetGateway(&ec2.CreateInternetGatewayInput{})
	require.NoError(t, err)
	igwID := aws.StringValue(igw.InternetGateway.InternetGatewayId)
	t.Cleanup(func() {
		_, _ = c.EC2.DetachInternetGateway(&ec2.DetachInternetGatewayInput{InternetGatewayId: aws.String(igwID), VpcId: aws.String(w.consumerVPC)})
		_, _ = c.EC2.DeleteInternetGateway(&ec2.DeleteInternetGatewayInput{InternetGatewayId: aws.String(igwID)})
	})
	_, err = c.EC2.AttachInternetGateway(&ec2.AttachInternetGatewayInput{InternetGatewayId: aws.String(igwID), VpcId: aws.String(w.consumerVPC)})
	require.NoError(t, err)

	rtb, err := c.EC2.CreateRouteTable(&ec2.CreateRouteTableInput{VpcId: aws.String(w.consumerVPC)})
	require.NoError(t, err)
	edgeRTB := aws.StringValue(rtb.RouteTable.RouteTableId)
	t.Cleanup(func() { _, _ = c.EC2.DeleteRouteTable(&ec2.DeleteRouteTableInput{RouteTableId: aws.String(edgeRTB)}) })

	assoc, err := c.EC2.AssociateRouteTable(&ec2.AssociateRouteTableInput{RouteTableId: aws.String(edgeRTB), GatewayId: aws.String(igwID)})
	require.NoError(t, err)
	assocID := aws.StringValue(assoc.AssociationId)
	assert.Equal(t, "associating", aws.StringValue(assoc.AssociationState.State))

	_, err = c.EC2.CreateRoute(&ec2.CreateRouteInput{RouteTableId: aws.String(edgeRTB), DestinationCidrBlock: aws.String(appSubnet), VpcEndpointId: aws.String(w.endpointID)})
	require.NoError(t, err)
	_, err = c.EC2.CreateRoute(&ec2.CreateRouteInput{RouteTableId: aws.String(edgeRTB), DestinationCidrBlock: aws.String("0.0.0.0/0"), VpcEndpointId: aws.String(w.endpointID)})
	assert.True(t, isCode(err, "RouteNotSupported"), "a route less specific than the VPC: %v", err)
	_, err = c.EC2.CreateRoute(&ec2.CreateRouteInput{RouteTableId: aws.String(edgeRTB), DestinationCidrBlock: aws.String("10.231.2.0/25"), VpcEndpointId: aws.String(w.endpointID)})
	assert.True(t, isCode(err, "InvalidParameterValue"), "a route that is not a subnet CIDR: %v", err)

	other, err := c.EC2.CreateRouteTable(&ec2.CreateRouteTableInput{VpcId: aws.String(w.consumerVPC)})
	require.NoError(t, err)
	otherRTB := aws.StringValue(other.RouteTable.RouteTableId)
	t.Cleanup(func() { _, _ = c.EC2.DeleteRouteTable(&ec2.DeleteRouteTableInput{RouteTableId: aws.String(otherRTB)}) })
	_, err = c.EC2.AssociateRouteTable(&ec2.AssociateRouteTableInput{RouteTableId: aws.String(otherRTB), GatewayId: aws.String(igwID)})
	assert.True(t, isCode(err, "Resource.AlreadyAssociated"), "one table per gateway: %v", err)

	desc, err := c.EC2.DescribeRouteTables(&ec2.DescribeRouteTablesInput{Filters: []*ec2.Filter{
		{Name: aws.String("association.gateway-id"), Values: []*string{aws.String(igwID)}},
	}})
	require.NoError(t, err)
	require.Len(t, desc.RouteTables, 1)
	assert.Equal(t, edgeRTB, aws.StringValue(desc.RouteTables[0].RouteTableId))

	_, err = c.EC2.DeleteRouteTable(&ec2.DeleteRouteTableInput{RouteTableId: aws.String(edgeRTB)})
	assert.True(t, isCode(err, "DependencyViolation"), "an associated table is not deleted: %v", err)
	_, err = c.EC2.DisassociateRouteTable(&ec2.DisassociateRouteTableInput{AssociationId: aws.String(assocID)})
	require.NoError(t, err)
}

// failover terminates one appliance; once it is unhealthy, every new flow
// reaches the app through the other.
func (w *world) failover(t *testing.T) {
	gone := w.appliances[0]
	_, err := w.provider.EC2.TerminateInstances(&ec2.TerminateInstancesInput{InstanceIds: []*string{aws.String(gone)}})
	require.NoError(t, err)
	harness.EventuallyErr(t, func() error {
		out, err := w.provider.ELBv2.DescribeTargetHealth(&elbv2.DescribeTargetHealthInput{TargetGroupArn: aws.String(w.tgArn)})
		if err != nil {
			return err
		}
		for _, d := range out.TargetHealthDescriptions {
			if aws.StringValue(d.Target.Id) == gone && aws.StringValue(d.TargetHealth.State) == "healthy" {
				return fmt.Errorf("%s still healthy", gone)
			}
		}
		return nil
	}, 5*time.Minute, 5*time.Second)
	since := time.Now().Add(15 * time.Second).Unix()

	var ok, failed int
	harness.Eventually(t, func() bool {
		out, err := harness.InstanceConsole(w.consumer, w.client)
		if err != nil {
			return false
		}
		ok, failed = loopResults(out, since)
		return ok >= 10
	}, failoverWindow, 10*time.Second, "the client made no new flows after the failover")
	assert.Zero(t, failed, "a new flow after the failover did not reach the app")
}

// deleteOrder checks that an endpoint holds its service and the service holds
// the load balancer, and that each delete then completes in order.
func (w *world) deleteOrder(t *testing.T) {
	p, c := w.provider, w.consumer
	del, err := p.EC2.DeleteVpcEndpointServiceConfigurations(&ec2.DeleteVpcEndpointServiceConfigurationsInput{
		ServiceIds: []*string{aws.String(w.serviceID)},
	})
	require.NoError(t, err)
	assert.Len(t, del.Unsuccessful, 1, "a service with an available endpoint is not deleted")
	_, err = p.ELBv2.DeleteLoadBalancer(&elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(w.lbArn)})
	assert.True(t, isCode(err, "ResourceInUse"), "a load balancer behind a service is not deleted: %v", err)

	for _, rtb := range []struct{ id, dest string }{{w.appRTB, clientSubnet}, {w.clientRTB, appSubnet}} {
		_, err = c.EC2.DeleteRoute(&ec2.DeleteRouteInput{RouteTableId: aws.String(rtb.id), DestinationCidrBlock: aws.String(rtb.dest)})
		require.NoError(t, err)
	}
	require.NoError(t, w.deleteEndpoint(t))

	del, err = p.EC2.DeleteVpcEndpointServiceConfigurations(&ec2.DeleteVpcEndpointServiceConfigurationsInput{
		ServiceIds: []*string{aws.String(w.serviceID)},
	})
	require.NoError(t, err)
	require.Empty(t, del.Unsuccessful)
	_, err = p.ELBv2.DeleteLoadBalancer(&elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(w.lbArn)})
	require.NoError(t, err)
}

// deleteEndpoint deletes the endpoint and waits until the reaper removes it,
// so the service and the load balancer behind it can go.
func (w *world) deleteEndpoint(t *testing.T) error {
	t.Helper()
	c := w.consumer
	ids := []*string{aws.String(w.endpointID)}
	if _, err := c.EC2.DeleteVpcEndpoints(&ec2.DeleteVpcEndpointsInput{VpcEndpointIds: ids}); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		out, err := c.EC2.DescribeVpcEndpoints(&ec2.DescribeVpcEndpointsInput{VpcEndpointIds: ids})
		if isCode(err, "InvalidVpcEndpointId.NotFound") || (err == nil && len(out.VpcEndpoints) == 0) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("endpoint %s not removed: %v", w.endpointID, err)
		}
		<-time.After(10 * time.Second)
	}
}

var optLine = regexp.MustCompile(`GWLBOPT vpce=([0-9a-f]*) attach=([0-9a-f]*) cookie=([0-9a-f]*) proto=\d+ (\S+)>(\S+)`)
var loopLine = regexp.MustCompile(`GWLBLOOP (ok|fail) (\d+)`)

func loopResults(console string, since int64) (ok, failed int) {
	for _, m := range loopLine.FindAllStringSubmatch(console, -1) {
		at, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil || at < since {
			continue
		}
		if m[1] == "ok" {
			ok++
		} else {
			failed++
		}
	}
	return ok, failed
}

// endpointOptionHex is option 1 as the appliance prints it: the endpoint ID's
// 64-bit value, big-endian.
func endpointOptionHex(t *testing.T, id string) string {
	t.Helper()
	v, err := strconv.ParseUint(strings.TrimPrefix(id, "vpce-"), 16, 64)
	require.NoError(t, err, "endpoint ID %s", id)
	return fmt.Sprintf("%016x", v)
}

const appUserData = `#!/bin/bash
mkdir -p /tmp/www && echo app > /tmp/www/index.html
nohup python3 -m http.server 80 --bind 0.0.0.0 --directory /tmp/www > /dev/null 2>&1 &
`

// clientUserData probes the app until it answers, then measures the MTU
// boundary, then makes one new flow every five seconds for the failover phase.
func clientUserData(appIP string) string {
	return fmt.Sprintf(`#!/bin/bash
APP=%[1]s
for try in $(seq 1 60); do
  if curl -sf --max-time 5 http://$APP/index.html | grep -q app; then
    echo "GWLBPROBE ok" > /dev/console; break
  fi
  sleep 5
done
echo "GWLBPROBE done" > /dev/console
DEV=$(ip -o route get $APP | sed -n 's/.* dev \([^ ]*\).*/\1/p')
MTU=$(cat /sys/class/net/$DEV/mtu)
FIT=$((MTU - %[2]d - 28))
if ping -M do -c 3 -W 2 -s $FIT $APP > /dev/null; then echo "GWLBMTU fit pass" > /dev/console; else echo "GWLBMTU fit fail" > /dev/console; fi
if ping -M do -c 3 -W 2 -s $((FIT + 1)) $APP > /dev/null; then echo "GWLBMTU over pass" > /dev/console; else echo "GWLBMTU over fail" > /dev/console; fi
echo "GWLBMTU done mtu=$MTU" > /dev/console
END=$(( $(date +%%s) + %[3]d ))
while [ $(date +%%s) -lt $END ]; do
  if curl -sf --max-time 3 http://$APP/index.html > /dev/null; then R=ok; else R=fail; fi
  echo "GWLBLOOP $R $(date +%%s)" > /dev/console
  sleep 5
done
`, appIP, gwlbHeaderBytes, clientLoopSeconds)
}

func createVPC(t *testing.T, c *harness.AWSClient, cidr string) string {
	t.Helper()
	out, err := c.EC2.CreateVpc(&ec2.CreateVpcInput{CidrBlock: aws.String(cidr)})
	require.NoError(t, err)
	id := aws.StringValue(out.Vpc.VpcId)
	t.Cleanup(func() { _, _ = c.EC2.DeleteVpc(&ec2.DeleteVpcInput{VpcId: aws.String(id)}) })
	return id
}

func createSubnet(t *testing.T, c *harness.AWSClient, vpcID, cidr string) string {
	t.Helper()
	out, err := c.EC2.CreateSubnet(&ec2.CreateSubnetInput{VpcId: aws.String(vpcID), CidrBlock: aws.String(cidr)})
	require.NoError(t, err)
	id := aws.StringValue(out.Subnet.SubnetId)
	t.Cleanup(func() { _, _ = c.EC2.DeleteSubnet(&ec2.DeleteSubnetInput{SubnetId: aws.String(id)}) })
	return id
}

func defaultSG(t *testing.T, c *harness.AWSClient, vpcID string) string {
	t.Helper()
	out, err := c.EC2.DescribeSecurityGroups(&ec2.DescribeSecurityGroupsInput{Filters: []*ec2.Filter{
		{Name: aws.String("vpc-id"), Values: []*string{aws.String(vpcID)}},
		{Name: aws.String("group-name"), Values: []*string{aws.String("default")}},
	}})
	require.NoError(t, err)
	require.NotEmpty(t, out.SecurityGroups)
	return aws.StringValue(out.SecurityGroups[0].GroupId)
}

func runInstance(t *testing.T, c *harness.AWSClient, ami, instType, subnetID, userData string) string {
	t.Helper()
	out, err := c.EC2.RunInstances(&ec2.RunInstancesInput{
		ImageId: aws.String(ami), InstanceType: aws.String(instType), SubnetId: aws.String(subnetID),
		MinCount: aws.Int64(1), MaxCount: aws.Int64(1),
		UserData: aws.String(base64.StdEncoding.EncodeToString([]byte(userData))),
	})
	require.NoError(t, err)
	id := aws.StringValue(out.Instances[0].InstanceId)
	t.Cleanup(func() {
		_, _ = c.EC2.TerminateInstances(&ec2.TerminateInstancesInput{InstanceIds: []*string{aws.String(id)}})
		harness.WaitForInstanceTerminated(t, c, []string{id}, 5*time.Minute)
	})
	harness.WaitForInstanceRunning(t, c, id, 3*time.Minute)
	return id
}

// routeTableVia makes a table for subnetID that sends dest to the endpoint.
func routeTableVia(t *testing.T, c *harness.AWSClient, vpcID, subnetID, dest, endpointID string) string {
	t.Helper()
	rtb, err := c.EC2.CreateRouteTable(&ec2.CreateRouteTableInput{VpcId: aws.String(vpcID)})
	require.NoError(t, err)
	id := aws.StringValue(rtb.RouteTable.RouteTableId)
	_, err = c.EC2.CreateRoute(&ec2.CreateRouteInput{RouteTableId: aws.String(id), DestinationCidrBlock: aws.String(dest), VpcEndpointId: aws.String(endpointID)})
	require.NoError(t, err)
	assoc, err := c.EC2.AssociateRouteTable(&ec2.AssociateRouteTableInput{RouteTableId: aws.String(id), SubnetId: aws.String(subnetID)})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = c.EC2.DisassociateRouteTable(&ec2.DisassociateRouteTableInput{AssociationId: assoc.AssociationId})
		_, _ = c.EC2.DeleteRouteTable(&ec2.DeleteRouteTableInput{RouteTableId: aws.String(id)})
	})
	return id
}

func waitEndpointState(t *testing.T, c *harness.AWSClient, id, want string, timeout time.Duration) {
	t.Helper()
	harness.EventuallyErr(t, func() error {
		out, err := c.EC2.DescribeVpcEndpoints(&ec2.DescribeVpcEndpointsInput{VpcEndpointIds: []*string{aws.String(id)}})
		if err != nil {
			return err
		}
		if len(out.VpcEndpoints) == 1 && aws.StringValue(out.VpcEndpoints[0].State) == want {
			return nil
		}
		return fmt.Errorf("endpoint %s is not %s yet", id, want)
	}, timeout, 5*time.Second)
}

func waitConsole(t *testing.T, c *harness.AWSClient, id, marker string, timeout time.Duration) {
	t.Helper()
	harness.Eventually(t, func() bool {
		out, err := harness.InstanceConsole(c, id)
		return err == nil && strings.Contains(out, marker)
	}, timeout, 10*time.Second, "instance %s never printed %q", id, marker)
}

func isCode(err error, code string) bool {
	ae, ok := err.(awserr.Error)
	return ok && ae.Code() == code
}

// skipIfNotOffered skips when the cluster refuses the gateway type or the
// GENEVE protocol, which it does below the feature level or the underlay size.
func skipIfNotOffered(t *testing.T, err error) {
	t.Helper()
	if isCode(err, "InvalidParameterValue") {
		t.Skip("gateway load balancers are not offered: the underlay is below 1626 bytes (1660 with IPsec) or the feature level is below 5")
	}
}
