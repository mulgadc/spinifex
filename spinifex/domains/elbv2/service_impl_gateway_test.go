package elbv2

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func admitGateway(ok bool, err error) GatewayAdmission {
	return func(context.Context) (func(), bool, error) { return func() {}, ok, err }
}

// setupGatewayService is the subnet test service with the gateway level active
// and two subnets in one zone and one in another.
func setupGatewayService(t *testing.T) (svc *ELBv2ServiceImpl, vpcSvc *ec2vpc.VPCServiceImpl, mock *mockSystemInstanceLauncher, subA1, subA2, subB string) {
	t.Helper()
	svc, vpcSvc, mock = setupSubnetTestService(t)
	svc.SetGatewayActivation(admitGateway(true, nil))
	vid := vpcID(t, vpcSvc)
	subA1 = getTestSubnetID(t, vpcSvc, vid, "10.0.30.0/24", "us-east-1a")
	subA2 = getTestSubnetID(t, vpcSvc, vid, "10.0.31.0/24", "us-east-1a")
	subB = getTestSubnetID(t, vpcSvc, vid, "10.0.32.0/24", "us-east-1b")
	return svc, vpcSvc, mock, subA1, subA2, subB
}

func gatewayInput(name string, subnets ...string) *elbv2.CreateLoadBalancerInput {
	return &elbv2.CreateLoadBalancerInput{Name: aws.String(name), Type: aws.String("gateway"), Subnets: aws.StringSlice(subnets)}
}

func requireAWSError(t *testing.T, err error, code, msg string) {
	t.Helper()
	require.Error(t, err)
	gotCode, gotMsg, _ := awserrors.ResolveErrorDetail(err)
	assert.Equal(t, code, gotCode)
	if msg != "" {
		assert.Equal(t, msg, gotMsg)
	}
}

// Below the feature level a gateway type gets the answer it got before gateway
// load balancers existed, and nothing is created.
func TestCreateLoadBalancer_GatewayBelowLevel(t *testing.T) {
	t.Parallel()
	for name, admit := range map[string]GatewayAdmission{
		"not wired":    nil,
		"level absent": admitGateway(false, nil),
	} {
		svc, vpcSvc, mock, subA1, _, _ := setupGatewayService(t)
		svc.SetGatewayActivation(admit)
		_, err := svc.CreateLoadBalancer(context.Background(), gatewayInput("gw", subA1), testAccountID)
		requireAWSError(t, err, awserrors.ErrorInvalidParameterValue, "")
		assert.Zero(t, countManagedENIs(t, vpcSvc), name)
		assert.Empty(t, mock.launchCalls, name)
	}

	svc, _, _, subA1, _, _ := setupGatewayService(t)
	svc.SetGatewayActivation(admitGateway(false, errors.New("kv down")))
	_, err := svc.CreateLoadBalancer(context.Background(), gatewayInput("gw", subA1), testAccountID)
	requireAWSError(t, err, awserrors.ErrorServerInternal, "")
}

// The refusals AWS gave in the capture, each before any resource is made.
func TestCreateLoadBalancer_GatewayRefusals(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, _, subA1, subA2, subB := setupGatewayService(t)
	sg := createTestSG(t, vpcSvc, vpcID(t, vpcSvc))

	withScheme := gatewayInput("gw", subA1)
	withScheme.Scheme = aws.String("internal")
	withGroups := gatewayInput("gw", subA1)
	withGroups.SecurityGroups = aws.StringSlice([]string{sg})
	withAddress := &elbv2.CreateLoadBalancerInput{Name: aws.String("gw"), Type: aws.String("gateway"),
		SubnetMappings: []*elbv2.SubnetMapping{{SubnetId: aws.String(subA1), PrivateIPv4Address: aws.String("10.0.30.9")}}}

	for _, tc := range []struct {
		name      string
		in        *elbv2.CreateLoadBalancerInput
		code, msg string
	}{
		{"scheme", withScheme, awserrors.ErrorValidationError, "Scheme is not supported for Gateway Load Balancers."},
		{"security groups", withGroups, awserrors.ErrorValidationError, "Security Groups are not supported for Gateway Load Balancers."},
		{"private address", withAddress, awserrors.ErrorValidationError, "Private IPv4 specification is not supported on load balancers with type 'gateway'."},
		{"two subnets in one zone", gatewayInput("gw", subA1, subA2), awserrors.ErrorELBv2InvalidConfigurationRequest,
			"A load balancer cannot be attached to multiple subnets in the same Availability Zone"},
		{"second zone", gatewayInput("gw", subA1, subB), awserrors.ErrorELBv2AvailabilityZoneNotSupported, ""},
	} {
		_, err := svc.CreateLoadBalancer(context.Background(), tc.in, testAccountID)
		requireAWSError(t, err, tc.code, tc.msg)
	}
	assert.Zero(t, countManagedENIs(t, vpcSvc))
}

// The projection AWS returns: a gwy ARN, no scheme, DNS name or groups, and one
// gateway_load_balancer interface with the check off. The node is launched as
// an internal one, so it gets no public address.
func TestCreateLoadBalancer_GatewayProjection(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock, subA1, _, _ := setupGatewayService(t)
	out, err := svc.CreateLoadBalancer(context.Background(), gatewayInput("gw", subA1), testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()

	arn := aws.StringValue(out.LoadBalancers[0].LoadBalancerArn)
	lbID := arn[strings.LastIndex(arn, "/")+1:]
	assert.Contains(t, arn, ":loadbalancer/gwy/gw/")
	for name, lb := range map[string]*elbv2.LoadBalancer{"create": out.LoadBalancers[0], "describe": describeLB(t, svc, arn)} {
		assert.Equal(t, "gateway", aws.StringValue(lb.Type), name)
		assert.Nil(t, lb.Scheme, name)
		assert.Nil(t, lb.DNSName, name)
		assert.Empty(t, lb.SecurityGroups, name)
		assert.Equal(t, "ipv4", aws.StringValue(lb.IpAddressType), name)
	}

	enis, err := vpcSvc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{{Name: aws.String("subnet-id"), Values: []*string{aws.String(subA1)}}},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, enis.NetworkInterfaces, 1)
	eni := enis.NetworkInterfaces[0]
	assert.Equal(t, "gateway_load_balancer", aws.StringValue(eni.InterfaceType))
	assert.Equal(t, "ELB gwy/gw/"+lbID, aws.StringValue(eni.Description))
	assert.False(t, aws.BoolValue(eni.SourceDestCheck))
	assert.True(t, aws.BoolValue(eni.RequesterManaged))
	assert.Empty(t, eni.Groups)

	require.Len(t, mock.launchCalls, 1)
	assert.Equal(t, SchemeInternal, mock.launchCalls[0].Scheme)
}

// AWS refuses group changes and subnet removal on a gateway; the same set is
// accepted unchanged.
func TestGatewayLoadBalancer_SetSecurityGroupsAndSubnets(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, mock, subA1, subA2, _ := setupGatewayService(t)
	out, err := svc.CreateLoadBalancer(context.Background(), gatewayInput("gw", subA1), testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	arn := out.LoadBalancers[0].LoadBalancerArn
	sg := createTestSG(t, vpcSvc, vpcID(t, vpcSvc))

	_, err = svc.SetSecurityGroups(context.Background(), &elbv2.SetSecurityGroupsInput{
		LoadBalancerArn: arn, SecurityGroups: aws.StringSlice([]string{sg}),
	}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorELBv2InvalidConfigurationRequest, "SetSecurityGroups is not supported for load balancers of type 'gateway'")

	_, err = svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{LoadBalancerArn: arn, Subnets: aws.StringSlice([]string{subA2})}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorValidationError,
		"Subnet removal is not supported for Gateway Load Balancers. You must specify all existing subnets along with any new ones")

	_, err = svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{LoadBalancerArn: arn, Subnets: aws.StringSlice([]string{subA1, subA2})}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorELBv2InvalidConfigurationRequest, "")

	_, err = svc.SetSubnets(context.Background(), &elbv2.SetSubnetsInput{LoadBalancerArn: arn, Subnets: aws.StringSlice([]string{subA1})}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, mock.launchCalls, 1, "no change relaunches nothing")
}

// Deleting a gateway removes its interface and its managed group.
func TestDeleteLoadBalancer_GatewayRemovesInterfaceAndGroup(t *testing.T) {
	t.Parallel()
	svc, vpcSvc, _, subA1, _, _ := setupGatewayService(t)
	out, err := svc.CreateLoadBalancer(context.Background(), gatewayInput("gw", subA1), testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	arn := aws.StringValue(out.LoadBalancers[0].LoadBalancerArn)
	lbID := arn[strings.LastIndex(arn, "/")+1:]

	_, err = svc.DeleteLoadBalancer(context.Background(), &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: aws.String(arn)}, testAccountID)
	require.NoError(t, err)
	assert.Zero(t, countManagedENIs(t, vpcSvc))
	groups, err := vpcSvc.DescribeSecurityGroups(context.Background(), &ec2.DescribeSecurityGroupsInput{
		Filters: []*ec2.Filter{{Name: aws.String("group-name"), Values: []*string{aws.String(gatewayManagedSGName(lbID))}}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, groups.SecurityGroups)
}

func createTestSG(t *testing.T, vpcSvc *ec2vpc.VPCServiceImpl, vpcID string) string {
	t.Helper()
	out, err := vpcSvc.CreateSecurityGroup(t.Context(), &ec2.CreateSecurityGroupInput{
		GroupName: aws.String("customer"), Description: aws.String("customer"), VpcId: aws.String(vpcID),
	}, testAccountID)
	require.NoError(t, err)
	return aws.StringValue(out.GroupId)
}

// A recovered gateway node keeps its trunk, so its endpoints keep their VLANs;
// a network load balancer node gets no trunk.
func TestRebuildSystemInstanceInput_GatewayKeepsTheTrunk(t *testing.T) {
	t.Parallel()
	svc, _, mock, subA1, _, _ := setupGatewayService(t)
	mock.launchResult = &SystemInstanceOutput{InstanceID: "i-gw", PrivateIP: "10.0.30.5"}
	out, err := svc.CreateLoadBalancer(context.Background(), gatewayInput("gw", subA1), testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	lb, err := svc.store.GetLoadBalancerByArn(t.Context(), aws.StringValue(out.LoadBalancers[0].LoadBalancerArn))
	require.NoError(t, err)

	rebuilt, err := svc.RebuildSystemInstanceInput(RecoveryContext{InstanceID: "i-gw", InstanceType: "sys.micro"})
	require.NoError(t, err)
	require.NotNil(t, rebuilt.Trunk)
	assert.Equal(t, topology.TrunkPort(lb.LoadBalancerID), rebuilt.Trunk.Port)
	assert.Equal(t, topology.TrunkMAC(lb.LoadBalancerID), rebuilt.NICs[len(rebuilt.NICs)-1].MAC)

	mock.launchResult = &SystemInstanceOutput{InstanceID: "i-nlb", PrivateIP: "10.0.30.6"}
	_, err = svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{Name: aws.String("nlb"), Type: aws.String("network"),
		Subnets: aws.StringSlice([]string{subA1})}, testAccountID)
	require.NoError(t, err)
	svc.WaitLaunches()
	plain, err := svc.RebuildSystemInstanceInput(RecoveryContext{InstanceID: "i-nlb", InstanceType: "sys.micro"})
	require.NoError(t, err)
	assert.Nil(t, plain.Trunk)
}
