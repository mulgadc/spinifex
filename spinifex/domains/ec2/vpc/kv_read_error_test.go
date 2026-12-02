package vpc

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/require"
)

// A NotFound code tells the caller the resource is gone, so only an absent
// key may produce one. Any other read failure answers ServerInternal.

func TestVPCRead_AbsentIsNotFoundAndFailureIsServerInternal(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcID := createTestVPC(t, svc, "10.71.0.0/16")
	subnet := func(id string) error {
		_, err := svc.CreateSubnet(t.Context(), &ec2.CreateSubnetInput{VpcId: aws.String(id), CidrBlock: aws.String("10.71.1.0/24")}, testAccountID)
		return err
	}

	require.ErrorContains(t, subnet("vpc-00000000000000000"), awserrors.ErrorInvalidVpcIDNotFound)

	svc.vpcKV = failGetKV{KeyValue: svc.vpcKV}
	require.EqualError(t, subnet(vpcID), awserrors.ErrorServerInternal)
	_, err := svc.DescribeVpcs(t.Context(), &ec2.DescribeVpcsInput{VpcIds: []*string{aws.String(vpcID)}}, testAccountID)
	require.EqualError(t, err, awserrors.ErrorServerInternal)
}

func TestSubnetRead_AbsentIsNotFoundAndFailureIsServerInternal(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcID := createTestVPC(t, svc, "10.72.0.0/16")
	subnetID := createTestSubnet(t, svc, vpcID, "10.72.1.0/24")
	modify := func(id string) error {
		_, err := svc.ModifySubnetAttribute(t.Context(), &ec2.ModifySubnetAttributeInput{
			SubnetId: aws.String(id), MapPublicIpOnLaunch: &ec2.AttributeBooleanValue{Value: aws.Bool(true)},
		}, testAccountID)
		return err
	}

	require.ErrorContains(t, modify("subnet-00000000000000000"), awserrors.ErrorInvalidSubnetIDNotFound)

	svc.subnetKV = failGetKV{KeyValue: svc.subnetKV}
	require.EqualError(t, modify(subnetID), awserrors.ErrorServerInternal)
	_, err := svc.DescribeSubnets(t.Context(), &ec2.DescribeSubnetsInput{SubnetIds: []*string{aws.String(subnetID)}}, testAccountID)
	require.EqualError(t, err, awserrors.ErrorServerInternal)
}

func TestENIRead_AbsentIsNotFoundAndFailureIsServerInternal(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcID := createTestVPC(t, svc, "10.73.0.0/16")
	subnetID := createTestSubnet(t, svc, vpcID, "10.73.1.0/24")
	eniID := createTestENI(t, svc, subnetID)
	attachmentID, err := svc.AttachENI(testAccountID, eniID, "i-0123456789abcdef0", 1)
	require.NoError(t, err)

	require.ErrorContains(t, svc.DetachENI(t.Context(), testAccountID, "eni-00000000000000000"), awserrors.ErrorInvalidNetworkInterfaceIDNotFound)

	svc.eniKV = failGetKV{KeyValue: svc.eniKV}
	require.EqualError(t, svc.DetachENI(t.Context(), testAccountID, eniID), awserrors.ErrorServerInternal,
		"a failed read must not tell the caller the interface is already gone")
	_, err = svc.FindENIByAttachment(testAccountID, attachmentID)
	require.EqualError(t, err, awserrors.ErrorServerInternal)
	_, err = svc.DescribeNetworkInterfaces(t.Context(), &ec2.DescribeNetworkInterfacesInput{}, testAccountID)
	require.EqualError(t, err, awserrors.ErrorServerInternal, "an unfiltered scan must not hide the interface")
}

func TestSecurityGroupRead_AbsentIsNotFoundAndFailureIsServerInternal(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcID := createTestVPC(t, svc, "10.74.0.0/16")
	sgOut, err := svc.CreateSecurityGroup(t.Context(), &ec2.CreateSecurityGroupInput{
		GroupName: aws.String("kvread"), Description: aws.String("kvread"), VpcId: aws.String(vpcID),
	}, testAccountID)
	require.NoError(t, err)
	groupID := aws.StringValue(sgOut.GroupId)
	authorize := func(id string) error {
		_, err := svc.AuthorizeSecurityGroupIngress(t.Context(), &ec2.AuthorizeSecurityGroupIngressInput{
			GroupId: aws.String(id),
			IpPermissions: []*ec2.IpPermission{{
				IpProtocol: aws.String("tcp"), FromPort: aws.Int64(22), ToPort: aws.Int64(22),
				IpRanges: []*ec2.IpRange{{CidrIp: aws.String("10.0.0.0/8")}},
			}},
		}, testAccountID)
		return err
	}

	require.ErrorContains(t, authorize("sg-00000000000000000"), awserrors.ErrorInvalidGroupNotFound)

	svc.sgKV = failGetKV{KeyValue: svc.sgKV}
	require.EqualError(t, authorize(groupID), awserrors.ErrorServerInternal)
	_, err = svc.DescribeSecurityGroups(t.Context(), &ec2.DescribeSecurityGroupsInput{GroupIds: []*string{aws.String(groupID)}}, testAccountID)
	require.EqualError(t, err, awserrors.ErrorServerInternal)
}
