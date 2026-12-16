package vpc

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A create-port failure returns an error and no interface, but the ENI record
// and its primary IP allocation written before the request both remain.
func TestCreateNetworkInterface_CreatePortFailureLeavesRecordAndIP(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	vpcID := createTestVPC(t, svc, "10.0.0.0/16")
	subnetID := createTestSubnet(t, svc, vpcID, "10.0.1.0/24")
	before, err := svc.ipam.AllocatedIPs(context.Background(), subnetID)
	require.NoError(t, err)

	testutil.OverrideVpcdStubResponse(nc, "vpc.create-port", []byte(`{"success":false,"error":"forced-create-port-error"}`))
	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId:    aws.String(subnetID),
		Description: aws.String("Bedrock serving NIC for baseline"),
	}, testAccountID)
	require.ErrorContains(t, err, "forced-create-port-error")
	assert.Nil(t, out, "the caller gets no interface ID")

	desc, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{{Name: aws.String("subnet-id"), Values: []*string{aws.String(subnetID)}}},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.NetworkInterfaces, 1, "the ENI record persists")
	eniID := aws.StringValue(desc.NetworkInterfaces[0].NetworkInterfaceId)
	ip := aws.StringValue(desc.NetworkInterfaces[0].PrivateIpAddress)

	after, err := svc.ipam.AllocatedIPs(context.Background(), subnetID)
	require.NoError(t, err)
	require.Len(t, after, len(before)+1, "one primary IP allocation persists")
	var owned bool
	for _, e := range after {
		if e.IP == ip && e.OwnerID == eniID && e.Purpose == PurposeENIPrimary {
			owned = true
		}
	}
	assert.True(t, owned, "the persisted allocation is the record's address %s for %s", ip, eniID)
}
