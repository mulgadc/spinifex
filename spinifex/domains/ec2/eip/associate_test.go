//test:in-package — these tests drive the package's own setupTestEIP fixture and
//read svc.natsConn to assert the NAT messages AssociateAddress publishes.

package eip

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createAssocENI builds a VPC, a subnet and an ENI in it, returning the ENI as
// the VPC service describes it.
func createAssocENI(t *testing.T, vpcSvc *ec2vpc.VPCServiceImpl) *ec2.NetworkInterface {
	t.Helper()
	vpc, err := vpcSvc.CreateVpc(t.Context(), &ec2.CreateVpcInput{
		CidrBlock: aws.String("10.0.0.0/16"),
	}, testAccountID)
	require.NoError(t, err)

	subnet, err := vpcSvc.CreateSubnet(t.Context(), &ec2.CreateSubnetInput{
		VpcId:     vpc.Vpc.VpcId,
		CidrBlock: aws.String("10.0.1.0/24"),
	}, testAccountID)
	require.NoError(t, err)

	eni, err := vpcSvc.CreateNetworkInterface(t.Context(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: subnet.Subnet.SubnetId,
	}, testAccountID)
	require.NoError(t, err)

	return eni.NetworkInterface
}

func allocateEIP(t *testing.T, svc *EIPServiceImpl) (allocID, publicIP string) {
	t.Helper()
	out, err := svc.AllocateAddress(t.Context(), &ec2.AllocateAddressInput{}, testAccountID)
	require.NoError(t, err)
	return *out.AllocationId, *out.PublicIp
}

func describeEIP(t *testing.T, svc *EIPServiceImpl, allocID string) *ec2.Address {
	t.Helper()
	desc, err := svc.DescribeAddresses(t.Context(), &ec2.DescribeAddressesInput{
		AllocationIds: []*string{aws.String(allocID)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Addresses, 1)
	return desc.Addresses[0]
}

// Associating by ENI id must copy the interface's own addressing onto the EIP
// record. A field lost here leaves the record pointing at the right ENI with
// the wrong private IP, and the NAT rule sends the traffic elsewhere.
func TestEIP_AssociateByNetworkInterfaceID(t *testing.T) {
	t.Parallel()
	svc, _, vpcSvc := setupTestEIP(t)
	eni := createAssocENI(t, vpcSvc)
	allocID, publicIP := allocateEIP(t, svc)

	sub, err := svc.natsConn.SubscribeSync("vpc.add-nat")
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	out, err := svc.AssociateAddress(context.Background(), &ec2.AssociateAddressInput{
		AllocationId:       aws.String(allocID),
		NetworkInterfaceId: eni.NetworkInterfaceId,
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, out.AssociationId)
	assert.Contains(t, *out.AssociationId, "eipassoc-")

	addr := describeEIP(t, svc, allocID)
	assert.Equal(t, *out.AssociationId, *addr.AssociationId)
	assert.Equal(t, *eni.NetworkInterfaceId, *addr.NetworkInterfaceId)
	assert.Equal(t, *eni.PrivateIpAddress, *addr.PrivateIpAddress)

	msg, err := sub.NextMsg(2 * time.Second)
	require.NoError(t, err)
	var got networkv1.NATEvent
	require.NoError(t, json.Unmarshal(msg.Data, &got))
	assert.Equal(t, publicIP, got.ExternalIP)
	assert.Equal(t, *eni.PrivateIpAddress, got.LogicalIP)
	assert.Equal(t, *eni.MacAddress, got.MAC,
		"the MAC must come from the looked-up ENI, or the NAT rule ARPs for the wrong host")
}

// An explicit PrivateIpAddress the ENI holds is accepted; the rest of the
// ENI's identity still has to come from the lookup.
func TestEIP_AssociateByNetworkInterfaceID_PrivateIPOverride(t *testing.T) {
	t.Parallel()
	svc, _, vpcSvc := setupTestEIP(t)
	eni := createAssocENI(t, vpcSvc)
	allocID, _ := allocateEIP(t, svc)

	_, err := svc.AssociateAddress(context.Background(), &ec2.AssociateAddressInput{
		AllocationId:       aws.String(allocID),
		NetworkInterfaceId: eni.NetworkInterfaceId,
		PrivateIpAddress:   eni.PrivateIpAddress,
	}, testAccountID)
	require.NoError(t, err)

	addr := describeEIP(t, svc, allocID)
	assert.Equal(t, *eni.PrivateIpAddress, *addr.PrivateIpAddress)
	assert.Equal(t, *eni.NetworkInterfaceId, *addr.NetworkInterfaceId)
}

// An override the ENI does not hold would publish a NAT rule for an address no
// guest answers on, so it is refused before anything is stored, by either form.
func TestEIP_AssociateRejectsAnOverrideTheENIDoesNotHold(t *testing.T) {
	t.Parallel()
	for _, byInstance := range []bool{false, true} {
		t.Run(fmt.Sprintf("instance=%v", byInstance), func(t *testing.T) {
			t.Parallel()
			svc, _, vpcSvc := setupTestEIP(t)
			eni := createAssocENI(t, vpcSvc)
			_, err := vpcSvc.AttachENI(testAccountID, *eni.NetworkInterfaceId, "i-0123456789abcdef0", 0)
			require.NoError(t, err)
			allocID, _ := allocateEIP(t, svc)
			require.NotEqual(t, "10.0.1.99", *eni.PrivateIpAddress)

			in := &ec2.AssociateAddressInput{AllocationId: aws.String(allocID), PrivateIpAddress: aws.String("10.0.1.99")}
			if byInstance {
				in.InstanceId = aws.String("i-0123456789abcdef0")
			} else {
				in.NetworkInterfaceId = eni.NetworkInterfaceId
			}
			_, err = svc.AssociateAddress(context.Background(), in, testAccountID)
			require.Error(t, err)
			code, _ := awserrors.ResolveErrorCode(err)
			assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)
			assert.Nil(t, describeEIP(t, svc, allocID).AssociationId)
		})
	}
}

// A private address override that does not parse is refused before anything is
// stored; InvalidParameterValue is Spinifex's code, as AWS documents none.
func TestEIP_AssociateRejectsAMalformedPrivateIPOverride(t *testing.T) {
	t.Parallel()
	svc, _, vpcSvc := setupTestEIP(t)
	eni := createAssocENI(t, vpcSvc)
	allocID, _ := allocateEIP(t, svc)

	_, err := svc.AssociateAddress(context.Background(), &ec2.AssociateAddressInput{
		AllocationId:       aws.String(allocID),
		NetworkInterfaceId: eni.NetworkInterfaceId,
		PrivateIpAddress:   aws.String("10.0.1.999"),
	}, testAccountID)
	require.Error(t, err)
	code, _ := awserrors.ResolveErrorCode(err)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)

	addr := describeEIP(t, svc, allocID)
	assert.Nil(t, addr.AssociationId)
}

// countingVPC counts ENI lookups, so a test can show a request made none.
type countingVPC struct {
	ec2vpc.VPCService

	describes atomic.Int32
}

func (c *countingVPC) DescribeNetworkInterfaces(ctx context.Context, in *ec2.DescribeNetworkInterfacesInput, accountID string) (*ec2.DescribeNetworkInterfacesOutput, error) {
	c.describes.Add(1)
	return c.VPCService.DescribeNetworkInterfaces(ctx, in, accountID)
}

// An override that is not an IPv4 address is decided from the request alone, so
// it is refused before the allocation or any ENI is looked up.
func TestEIP_AssociateRejectsAMalformedOverrideBeforeAnyLookup(t *testing.T) {
	t.Parallel()
	for _, override := range []string{"10.0.1.999", "fd00::1", ""} {
		for _, byInstance := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s instance=%v", override, byInstance), func(t *testing.T) {
				t.Parallel()
				svc, _, vpcSvc := setupTestEIP(t)
				eni := createAssocENI(t, vpcSvc)
				_, err := vpcSvc.AttachENI(testAccountID, *eni.NetworkInterfaceId, "i-0123456789abcdef0", 0)
				require.NoError(t, err)
				allocID, _ := allocateEIP(t, svc)
				counter := &countingVPC{VPCService: vpcSvc}
				svc.vpcService = counter

				in := &ec2.AssociateAddressInput{AllocationId: aws.String(allocID), PrivateIpAddress: aws.String(override)}
				if byInstance {
					in.InstanceId = aws.String("i-0123456789abcdef0")
				} else {
					in.NetworkInterfaceId = eni.NetworkInterfaceId
				}
				_, err = svc.AssociateAddress(context.Background(), in, testAccountID)
				require.Error(t, err)
				code, _ := awserrors.ResolveErrorCode(err)
				assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)
				assert.Zero(t, counter.describes.Load(), "an ENI was looked up for a request refused on its own input")
				assert.Nil(t, describeEIP(t, svc, allocID).AssociationId)
			})
		}
	}
}

func TestEIP_AssociateByNetworkInterfaceID_NotFound(t *testing.T) {
	t.Parallel()
	svc, _, _ := setupTestEIP(t)
	allocID, _ := allocateEIP(t, svc)

	_, err := svc.AssociateAddress(context.Background(), &ec2.AssociateAddressInput{
		AllocationId:       aws.String(allocID),
		NetworkInterfaceId: aws.String("eni-0000000000000dead"),
	}, testAccountID)
	require.Error(t, err)
	code, _ := awserrors.ResolveErrorCode(err)
	assert.Equal(t, awserrors.ErrorInvalidNetworkInterfaceIDNotFound, code)

	// The allocation must survive a failed association.
	addr := describeEIP(t, svc, allocID)
	assert.Nil(t, addr.AssociationId)
}

// Associating by instance id resolves the instance's primary ENI, which is the
// path RunInstances-then-AssociateAddress takes.
func TestEIP_AssociateByInstanceID(t *testing.T) {
	t.Parallel()
	svc, _, vpcSvc := setupTestEIP(t)
	eni := createAssocENI(t, vpcSvc)
	const instanceID = "i-0123456789abcdef0"
	_, err := vpcSvc.AttachENI(testAccountID, *eni.NetworkInterfaceId, instanceID, 0)
	require.NoError(t, err)

	allocID, publicIP := allocateEIP(t, svc)

	out, err := svc.AssociateAddress(context.Background(), &ec2.AssociateAddressInput{
		AllocationId: aws.String(allocID),
		InstanceId:   aws.String(instanceID),
	}, testAccountID)
	require.NoError(t, err)

	addr := describeEIP(t, svc, allocID)
	assert.Equal(t, *out.AssociationId, *addr.AssociationId)
	assert.Equal(t, *eni.NetworkInterfaceId, *addr.NetworkInterfaceId,
		"the instance's primary ENI must be resolved from the attachment")
	assert.Equal(t, instanceID, *addr.InstanceId)
	assert.Equal(t, *eni.PrivateIpAddress, *addr.PrivateIpAddress)

	// The daemon re-announces dnat_and_snat off this lookup on relaunch.
	ip, ok := svc.AssociatedPublicIPForInstance(context.Background(), testAccountID, instanceID)
	assert.True(t, ok)
	assert.Equal(t, publicIP, ip)
}

func TestEIP_AssociateByInstanceID_NoENI(t *testing.T) {
	t.Parallel()
	svc, _, _ := setupTestEIP(t)
	allocID, _ := allocateEIP(t, svc)

	_, err := svc.AssociateAddress(context.Background(), &ec2.AssociateAddressInput{
		AllocationId: aws.String(allocID),
		InstanceId:   aws.String("i-nointerface"),
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidInstanceIDNotFound, err.Error())
}

// An allocated-but-unassociated EIP is not a public IP for any instance, and
// the empty instance id never matches a record.
func TestEIP_AssociatedPublicIPForInstance_Misses(t *testing.T) {
	t.Parallel()
	svc, _, _ := setupTestEIP(t)
	allocateEIP(t, svc)

	ip, ok := svc.AssociatedPublicIPForInstance(context.Background(), testAccountID, "i-unknown")
	assert.False(t, ok)
	assert.Empty(t, ip)

	ip, ok = svc.AssociatedPublicIPForInstance(context.Background(), testAccountID, "")
	assert.False(t, ok)
	assert.Empty(t, ip)
}

// Disassociation withdraws the NAT rule with the MAC lookupENI resolves, then
// returns the record to "allocated" without giving the address back.
func TestEIP_DisassociateAfterAssociate(t *testing.T) {
	t.Parallel()
	svc, _, vpcSvc := setupTestEIP(t)
	eni := createAssocENI(t, vpcSvc)
	allocID, publicIP := allocateEIP(t, svc)

	assoc, err := svc.AssociateAddress(context.Background(), &ec2.AssociateAddressInput{
		AllocationId:       aws.String(allocID),
		NetworkInterfaceId: eni.NetworkInterfaceId,
	}, testAccountID)
	require.NoError(t, err)

	sub, err := svc.natsConn.SubscribeSync("vpc.delete-nat")
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	_, err = svc.DisassociateAddress(context.Background(), &ec2.DisassociateAddressInput{
		AssociationId: assoc.AssociationId,
	}, testAccountID)
	require.NoError(t, err)

	msg, err := sub.NextMsg(2 * time.Second)
	require.NoError(t, err)
	var got networkv1.NATEvent
	require.NoError(t, json.Unmarshal(msg.Data, &got))
	assert.Equal(t, publicIP, got.ExternalIP)
	assert.Equal(t, *eni.MacAddress, got.MAC)

	addr := describeEIP(t, svc, allocID)
	assert.Nil(t, addr.AssociationId)
	assert.Equal(t, publicIP, *addr.PublicIp)
}

// autoAssignPublicIP gives eni an auto-assigned address the way launch does:
// allocated from the pool under its ENI, then stamped on the record.
func autoAssignPublicIP(t *testing.T, ipam *ec2vpc.ExternalIPAM, vpcSvc *ec2vpc.VPCServiceImpl, eni *ec2.NetworkInterface) string {
	t.Helper()
	ip, err := ipam.AllocateFromPool(t.Context(), testPool().Name, ec2vpc.PurposeENIPublic, "", *eni.NetworkInterfaceId, "")
	require.NoError(t, err)
	require.NoError(t, vpcSvc.UpdateENIPublicIP(testAccountID, *eni.NetworkInterfaceId, ip, testPool().Name))
	return ip
}

func poolHolds(t *testing.T, ipam *ec2vpc.ExternalIPAM, ip string) bool {
	t.Helper()
	rec, err := ipam.GetPoolRecord(testPool().Name)
	require.NoError(t, err)
	_, ok := rec.Allocated[ip]
	return ok
}

// AWS releases an instance's auto-assigned public IP when an Elastic IP is
// associated with it. Keeping it leaves an address nothing refers to, which a
// cloud-backed pool keeps billing for.
func TestEIP_AssociateReleasesAutoAssignedPublicIP(t *testing.T) {
	t.Parallel()
	svc, ipam, vpcSvc := setupTestEIP(t)
	eni := createAssocENI(t, vpcSvc)
	autoIP := autoAssignPublicIP(t, ipam, vpcSvc, eni)
	allocID, eipIP := allocateEIP(t, svc)

	sub, err := svc.natsConn.SubscribeSync("vpc.delete-nat")
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	_, err = svc.AssociateAddress(context.Background(), &ec2.AssociateAddressInput{
		AllocationId:       aws.String(allocID),
		NetworkInterfaceId: eni.NetworkInterfaceId,
	}, testAccountID)
	require.NoError(t, err)

	assert.False(t, poolHolds(t, ipam, autoIP), "the displaced auto-assigned address must go back to the pool")
	assert.True(t, poolHolds(t, ipam, eipIP))

	msg, err := sub.NextMsg(2 * time.Second)
	require.NoError(t, err)
	var got networkv1.NATEvent
	require.NoError(t, json.Unmarshal(msg.Data, &got))
	assert.Equal(t, autoIP, got.ExternalIP, "the displaced address's NAT rule must be withdrawn")
	assert.Equal(t, *eni.PrivateIpAddress, got.LogicalIP)
}

// Associating a second Elastic IP to an interface that already holds one must
// not free the first: it is the customer's allocation, not an auto address.
func TestEIP_AssociateKeepsAnotherElasticIP(t *testing.T) {
	t.Parallel()
	svc, ipam, vpcSvc := setupTestEIP(t)
	eni := createAssocENI(t, vpcSvc)
	firstID, firstIP := allocateEIP(t, svc)
	secondID, _ := allocateEIP(t, svc)

	for _, id := range []string{firstID, secondID} {
		_, err := svc.AssociateAddress(context.Background(), &ec2.AssociateAddressInput{
			AllocationId:       aws.String(id),
			NetworkInterfaceId: eni.NetworkInterfaceId,
		}, testAccountID)
		require.NoError(t, err)
	}

	assert.True(t, poolHolds(t, ipam, firstIP), "an Elastic IP is freed only by ReleaseAddress")
	assert.Equal(t, firstIP, *describeEIP(t, svc, firstID).PublicIp)
}

// presentMembers names the members a response carries, the way the wire does:
// a nil pointer or slice is omitted from the XML.
func presentMembers(v any) []string {
	rv := reflect.ValueOf(v).Elem()
	var names []string
	for i := range rv.NumField() {
		f := rv.Field(i)
		if (f.Kind() == reflect.Pointer || f.Kind() == reflect.Slice) && !f.IsNil() {
			names = append(names, rv.Type().Field(i).Name)
		}
	}
	slices.Sort(names)
	return names
}

// An address carries its region as NetworkBorderGroup through allocate,
// associate and disassociate, and NetworkInterfaceOwnerId only while it is on
// an interface. The member sets are those real AWS returns at each step.
func TestEIP_AddressMembersMatchAWS(t *testing.T) {
	t.Parallel()
	svc, _, vpcSvc := setupTestEIP(t)
	eni := createAssocENI(t, vpcSvc)
	_, err := vpcSvc.AttachENI(testAccountID, *eni.NetworkInterfaceId, "i-0123456789abcdef0", 0)
	require.NoError(t, err)

	alloc, err := svc.AllocateAddress(t.Context(), &ec2.AllocateAddressInput{
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String("elastic-ip"),
			Tags:         []*ec2.Tag{{Key: aws.String("Name"), Value: aws.String("eip")}},
		}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, []string{"AllocationId", "Domain", "NetworkBorderGroup", "PublicIp", "PublicIpv4Pool"}, presentMembers(alloc))
	assert.Equal(t, testRegion, aws.StringValue(alloc.NetworkBorderGroup))

	unassociated := []string{"AllocationId", "Domain", "NetworkBorderGroup", "PublicIp", "PublicIpv4Pool", "Tags"}
	addr := describeEIP(t, svc, *alloc.AllocationId)
	assert.Equal(t, unassociated, presentMembers(addr))
	assert.Equal(t, testRegion, aws.StringValue(addr.NetworkBorderGroup))

	assoc, err := svc.AssociateAddress(t.Context(), &ec2.AssociateAddressInput{
		AllocationId:       alloc.AllocationId,
		NetworkInterfaceId: eni.NetworkInterfaceId,
	}, testAccountID)
	require.NoError(t, err)
	addr = describeEIP(t, svc, *alloc.AllocationId)
	assert.Equal(t, []string{"AllocationId", "AssociationId", "Domain", "InstanceId", "NetworkBorderGroup", "NetworkInterfaceId",
		"NetworkInterfaceOwnerId", "PrivateIpAddress", "PublicIp", "PublicIpv4Pool", "Tags"}, presentMembers(addr))
	assert.Equal(t, testAccountID, aws.StringValue(addr.NetworkInterfaceOwnerId))
	assert.Equal(t, testRegion, aws.StringValue(addr.NetworkBorderGroup))

	_, err = svc.DisassociateAddress(t.Context(), &ec2.DisassociateAddressInput{AssociationId: assoc.AssociationId}, testAccountID)
	require.NoError(t, err)
	addr = describeEIP(t, svc, *alloc.AllocationId)
	assert.Equal(t, unassociated, presentMembers(addr))
}

// getFailKV fails every Get with err, as a KV read that times out would.
type getFailKV struct {
	jetstream.KeyValue

	err error
}

func (k getFailKV) Get(context.Context, string) (jetstream.KeyValueEntry, error) {
	return nil, k.err
}

// Only an absent record is InvalidAllocationID.NotFound. A failed read of a
// record that may exist is a server fault, so a caller can retry it instead
// of treating its own allocation as gone.
func TestEIP_AssociateReadErrors(t *testing.T) {
	t.Parallel()
	svc, _, vpcSvc := setupTestEIP(t)
	eni := createAssocENI(t, vpcSvc)
	allocID, _ := allocateEIP(t, svc)
	realKV := svc.eipKV

	cases := []struct {
		name     string
		allocID  string
		kvErr    error
		wantCode string
	}{
		{name: "absent", allocID: "eipalloc-0000000000000000a", wantCode: awserrors.ErrorInvalidAllocationIDNotFound},
		{name: "malformed id", allocID: "eipalloc-*", wantCode: awserrors.ErrorInvalidAllocationIDNotFound},
		{name: "read timeout", allocID: allocID, kvErr: context.DeadlineExceeded, wantCode: awserrors.ErrorServerInternal},
	}
	for _, tc := range cases {
		svc.eipKV = realKV
		if tc.kvErr != nil {
			svc.eipKV = getFailKV{KeyValue: realKV, err: tc.kvErr}
		}
		_, err := svc.AssociateAddress(t.Context(), &ec2.AssociateAddressInput{
			AllocationId:       aws.String(tc.allocID),
			NetworkInterfaceId: eni.NetworkInterfaceId,
		}, testAccountID)
		code, ok := awserrors.ResolveErrorCode(err)
		require.True(t, ok, "%s: %v", tc.name, err)
		assert.Equal(t, tc.wantCode, code, tc.name)
	}
}
