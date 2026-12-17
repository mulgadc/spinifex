package vpc

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// AWS shows a gateway load balancer's interface with its own type, the check
// off and no security groups. The port keeps its group, so it is never
// unrestricted, but neither the projection nor the group-id filter shows it.
func TestCreateManagedNetworkInterface_GatewayLoadBalancer(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	sgId := createTestSG(t, svc, vpcId, "managed")

	out, err := svc.CreateManagedNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
		Groups:   []*string{aws.String(sgId)},
	}, testAccountID, ManagedInterface{InterfaceType: InterfaceTypeGatewayLoadBalancer, SourceDestCheckDisabled: true})
	require.NoError(t, err)
	id := aws.StringValue(out.NetworkInterface.NetworkInterfaceId)

	desc := describeTestENI(t, svc, id)
	for name, eni := range map[string]*ec2.NetworkInterface{"create": out.NetworkInterface, "describe": desc} {
		assert.Equal(t, "gateway_load_balancer", aws.StringValue(eni.InterfaceType), name)
		assert.False(t, aws.BoolValue(eni.SourceDestCheck), name)
		assert.Empty(t, eni.Groups, name)
	}

	rec, err := svc.GetENIRecord(testAccountID, id)
	require.NoError(t, err)
	assert.Equal(t, []string{sgId}, rec.SecurityGroupIds, "the port keeps its group")

	filtered, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{{Name: aws.String("group-id"), Values: []*string{aws.String(sgId)}}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, filtered.NetworkInterfaces)
}

// A plain create keeps the AWS defaults.
func TestCreateNetworkInterface_DefaultTypeAndCheck(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eni := describeTestENI(t, svc, createTestENI(t, svc, subnetId))
	assert.Equal(t, "interface", aws.StringValue(eni.InterfaceType))
	assert.True(t, aws.BoolValue(eni.SourceDestCheck))
	assert.Len(t, eni.Groups, 1)
}

// An endpoint interface shows the endpoint's attachment with no instance and no
// group, and a second create with the same ID returns the same interface.
func TestCreateEndpointInterface_PinnedAndAttached(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	const eniID, attachID = "eni-0e0000000000000a1", "ela-attach-0123456789abcdef0"

	gotVPC, _, err := svc.SubnetPlacement(context.Background(), testAccountID, subnetId)
	require.NoError(t, err)
	assert.Equal(t, vpcId, gotVPC)
	gotVPC, _, err = svc.SubnetPlacement(context.Background(), testAccountID, "subnet-0000000000000dead")
	require.NoError(t, err)
	assert.Empty(t, gotVPC)

	for range 2 {
		require.NoError(t, svc.CreateEndpointInterface(context.Background(), testAccountID, subnetId, eniID, "vpce-01", attachID))
	}
	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{{Name: aws.String("subnet-id"), Values: []*string{aws.String(subnetId)}}},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterfaces, 1, "the pinned ID creates one interface")

	eni := out.NetworkInterfaces[0]
	assert.Equal(t, eniID, aws.StringValue(eni.NetworkInterfaceId))
	assert.Equal(t, "gateway_load_balancer_endpoint", aws.StringValue(eni.InterfaceType))
	assert.Equal(t, "VPC Endpoint Interface vpce-01", aws.StringValue(eni.Description))
	assert.False(t, aws.BoolValue(eni.SourceDestCheck))
	assert.Empty(t, eni.Groups)
	require.NotNil(t, eni.Attachment)
	assert.Equal(t, attachID, aws.StringValue(eni.Attachment.AttachmentId))
	assert.Nil(t, eni.Attachment.InstanceId)
	assert.Equal(t, "amazon-aws", aws.StringValue(eni.Attachment.InstanceOwnerId))
	assert.Equal(t, int64(1), aws.Int64Value(eni.Attachment.DeviceIndex))
	assert.False(t, aws.BoolValue(eni.Attachment.DeleteOnTermination))

	info, err := svc.EndpointInterface(context.Background(), testAccountID, eniID)
	require.NoError(t, err)
	assert.Equal(t, &EndpointInterfaceInfo{MAC: aws.StringValue(eni.MacAddress), IP: aws.StringValue(eni.PrivateIpAddress),
		AttachmentID: attachID, SubnetID: subnetId, SubnetCIDR: "10.0.1.0/24", RouterMAC: networkids.HashMAC(subnetId), RouterIP: "10.0.1.1"}, info)
	info, err = svc.EndpointInterface(context.Background(), testAccountID, "eni-0e0000000000000a2")
	require.NoError(t, err)
	assert.Nil(t, info)

	// The delete holds only while the interface carries the attachment.
	require.NoError(t, svc.DeleteEndpointInterface(context.Background(), testAccountID, eniID, "ela-attach-0000000000000000f"))
	info, err = svc.EndpointInterface(context.Background(), testAccountID, eniID)
	require.NoError(t, err)
	require.NotNil(t, info)
	for range 2 {
		require.NoError(t, svc.DeleteEndpointInterface(context.Background(), testAccountID, eniID, attachID))
	}
	info, err = svc.EndpointInterface(context.Background(), testAccountID, eniID)
	require.NoError(t, err)
	assert.Nil(t, info)
}
