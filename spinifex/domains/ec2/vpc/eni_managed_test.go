package vpc

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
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
