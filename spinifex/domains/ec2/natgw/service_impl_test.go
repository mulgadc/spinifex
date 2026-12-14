package natgw

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/internal/testkit"
	ec2eip "github.com/mulgadc/spinifex/spinifex/domains/ec2/eip"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsfilters "github.com/mulgadc/spinifex/spinifex/foundation/aws/filters"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAccountID = "123456789012"

func setupTestService(t *testing.T) *NatGatewayServiceImpl {
	svc, _ := setupTestServiceJS(t)
	return svc
}

func setupTestServiceJS(t *testing.T) (*NatGatewayServiceImpl, jetstream.JetStream) {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	js := testutil.NewJetStream(t, nc)

	// Seed VPC KV
	testutil.SeedKV(t, js, ec2vpc.KVBucketVPCs, map[string][]byte{
		kvstore.AccountKey(testAccountID, "vpc-test1"): []byte(`{"vpc_id":"vpc-test1","cidr_block":"10.0.0.0/16","state":"available"}`),
	})

	// Seed subnet KV (public subnet)
	testutil.SeedKV(t, js, ec2vpc.KVBucketSubnets, map[string][]byte{
		kvstore.AccountKey(testAccountID, "subnet-pub1"): []byte(`{"subnet_id":"subnet-pub1","vpc_id":"vpc-test1","cidr_block":"10.0.1.0/24","state":"available","map_public_ip_on_launch":true}`),
	})

	// Seed EIP KV
	testutil.SeedKV(t, js, ec2eip.KVBucketEIPs, map[string][]byte{
		kvstore.AccountKey(testAccountID, "eipalloc-test1"): []byte(`{"allocation_id":"eipalloc-test1","public_ip":"203.0.113.50","state":"allocated"}`),
		kvstore.AccountKey(testAccountID, "eipalloc-used"):  []byte(`{"allocation_id":"eipalloc-used","public_ip":"203.0.113.51","state":"associated","association_id":"eipassoc-xxx"}`),
	})

	svc, err := NewNatGatewayServiceImplWithNATS(t.Context(), nc)
	require.NoError(t, err)
	return svc, js
}

func TestDeletedBucketTTL(t *testing.T) {
	_, js := setupTestServiceJS(t)
	kv, err := js.KeyValue(t.Context(), KVBucketDeletedNatGateways)
	require.NoError(t, err)
	status, err := kv.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, time.Hour, status.TTL())
}

func TestGetOrCreateDeletedBucketPreservesExistingConfiguration(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	js := testutil.NewJetStream(t, nc)
	const existingTTL = 2 * time.Hour

	_, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{
		Bucket:  KVBucketDeletedNatGateways,
		History: 1,
		TTL:     existingTTL,
	})
	require.NoError(t, err)

	kv, err := getOrCreateDeletedBucket(t.Context(), js)
	require.NoError(t, err)
	status, err := kv.Status(t.Context())
	require.NoError(t, err)
	require.Equal(t, existingTTL, status.TTL())
}

func TestCreateNatGateway(t *testing.T) {
	svc := setupTestService(t)
	out, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)

	ngw := out.NatGateway
	assert.NotEmpty(t, *ngw.NatGatewayId)
	assert.Equal(t, "vpc-test1", *ngw.VpcId)
	assert.Equal(t, "subnet-pub1", *ngw.SubnetId)
	assert.Equal(t, "available", *ngw.State)
	require.Len(t, ngw.NatGatewayAddresses, 1)
	assert.Equal(t, "203.0.113.50", *ngw.NatGatewayAddresses[0].PublicIp)
}

// AWS reports the gateway's address as primary and succeeded, under the
// association ID that DescribeAddresses shows for the same EIP.
func TestDescribeNatGateways_AddressCarriesAssociation(t *testing.T) {
	svc, js := setupTestServiceJS(t)
	createOut, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)

	eipKV, err := js.KeyValue(t.Context(), ec2eip.KVBucketEIPs)
	require.NoError(t, err)
	entry, err := eipKV.Get(t.Context(), kvstore.AccountKey(testAccountID, "eipalloc-test1"))
	require.NoError(t, err)
	var eip ec2eip.EIPRecord
	require.NoError(t, json.Unmarshal(entry.Value(), &eip))
	require.NotEmpty(t, eip.AssociationId)

	out, err := svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		NatGatewayIds: []*string{createOut.NatGateway.NatGatewayId},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NatGateways, 1)
	require.Len(t, out.NatGateways[0].NatGatewayAddresses, 1)
	addr := out.NatGateways[0].NatGatewayAddresses[0]
	assert.Equal(t, eip.AssociationId, aws.StringValue(addr.AssociationId))
	assert.True(t, aws.BoolValue(addr.IsPrimary))
	assert.Equal(t, ec2.NatGatewayAddressStatusSucceeded, aws.StringValue(addr.Status))
}

// TestCreateNatGateway_PersistsTagsForTagFilterDiscovery locks the
// contract: CreateNatGateway must persist TagSpecifications so DeleteClusterCPVPC can
// find the cluster NAT gateway by tag filter and release its EIP. A dropped tag
// makes the tag-filtered describe return empty, leaking the NAT-GW EIP.
func TestCreateNatGateway_PersistsTagsForTagFilterDiscovery(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String(ec2.ResourceTypeNatgateway),
			Tags: []*ec2.Tag{
				{Key: aws.String("spinifex:eks-cluster"), Value: aws.String("alpha")},
				{Key: aws.String("spinifex:eks-role"), Value: aws.String("cp-natgw")},
			},
		}},
	}, testAccountID)
	require.NoError(t, err)

	out, err := svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{
			{Name: aws.String("tag:spinifex:eks-cluster"), Values: aws.StringSlice([]string{"alpha"})},
			{Name: aws.String("tag:spinifex:eks-role"), Values: aws.StringSlice([]string{"cp-natgw"})},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NatGateways, 1, "tagged NAT GW must be discoverable by tag filter")
	tags := awsfilters.EC2TagsToMap(out.NatGateways[0].Tags)
	assert.Equal(t, "alpha", tags["spinifex:eks-cluster"])
	assert.Equal(t, "cp-natgw", tags["spinifex:eks-role"])
}

func TestCreateNatGateway_SubnetNotFound(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-nope"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorInvalidSubnetIDNotFound)
}

func TestCreateNatGateway_EIPNotFound(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-00000000000000000"),
	}, testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok, "unresolvable error: %v", err)
	assert.Equal(t, "InvalidElasticIpID.NotFound", code)
	assert.Equal(t, "The elasticIp ID 'eipalloc-00000000000000000' does not exist", msg)
}

func TestDescribeNatGateways_UnknownFilter(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{{Name: aws.String("no-such-filter"), Values: []*string{aws.String("x")}}},
	}, testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok, "unresolvable error: %v", err)
	assert.Equal(t, "InvalidParameter", code)
	assert.Equal(t, "The filter 'no-such-filter' is invalid", msg)
}

func TestCreateNatGateway_EIPAlreadyAssociated(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-used"),
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorResourceAlreadyAssociated)
}

func TestDeleteNatGateway(t *testing.T) {
	svc := setupTestService(t)
	createOut, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)
	natgwID := *createOut.NatGateway.NatGatewayId

	deleteOut, err := svc.DeleteNatGateway(t.Context(), &ec2.DeleteNatGatewayInput{
		NatGatewayId: aws.String(natgwID),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, natgwID, *deleteOut.NatGatewayId)

	// Should be gone
	_, err = svc.natgwKV.Get(t.Context(), kvstore.AccountKey(testAccountID, natgwID))
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound)

	// The freed address keeps its border group and drops every association member.
	eipSvc, err := ec2eip.NewEIPServiceImpl(t.Context(), svc.natsConn, nil, nil, "ap-southeast-2")
	require.NoError(t, err)
	desc, err := eipSvc.DescribeAddresses(t.Context(), &ec2.DescribeAddressesInput{AllocationIds: []*string{aws.String("eipalloc-test1")}}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Addresses, 1)
	assert.Equal(t, "ap-southeast-2", aws.StringValue(desc.Addresses[0].NetworkBorderGroup))
	assert.Nil(t, desc.Addresses[0].AssociationId)
	assert.Nil(t, desc.Addresses[0].NetworkInterfaceOwnerId)
}

// A repeat delete of a deleted gateway succeeds with its ID, as AWS answers,
// and leaves the deleted record and the released EIP untouched.
func TestDeleteNatGateway_AlreadyDeleted(t *testing.T) {
	svc := setupTestService(t)
	createOut, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)
	natgwID := *createOut.NatGateway.NatGatewayId

	_, err = svc.DeleteNatGateway(t.Context(), &ec2.DeleteNatGatewayInput{NatGatewayId: aws.String(natgwID)}, testAccountID)
	require.NoError(t, err)
	key := kvstore.AccountKey(testAccountID, natgwID)
	before, err := svc.deletedNatgwKV.Get(t.Context(), key)
	require.NoError(t, err)

	again, err := svc.DeleteNatGateway(t.Context(), &ec2.DeleteNatGatewayInput{NatGatewayId: aws.String(natgwID)}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, &ec2.DeleteNatGatewayOutput{NatGatewayId: aws.String(natgwID)}, again)

	after, err := svc.deletedNatgwKV.Get(t.Context(), key)
	require.NoError(t, err)
	assert.Equal(t, before.Revision(), after.Revision(), "a repeat delete must not rewrite the deleted record")
	_, err = svc.natgwKV.Get(t.Context(), key)
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound)
}

func TestDescribeNatGateways(t *testing.T) {
	svc := setupTestService(t)
	createOut, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)

	out, err := svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NatGateways, 1)
	assert.Equal(t, *createOut.NatGateway.NatGatewayId, *out.NatGateways[0].NatGatewayId)
}

func TestDescribeNatGateways_ByID(t *testing.T) {
	svc := setupTestService(t)
	createOut, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)
	natgwID := *createOut.NatGateway.NatGatewayId

	out, err := svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		NatGatewayIds: []*string{aws.String(natgwID)},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NatGateways, 1)

	// Non-existent ID
	_, err = svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		NatGatewayIds: []*string{aws.String("nat-0a1b2c3d4e5f60718")},
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorNatGatewayNotFound)
}

// AWS fails the whole call when any named ID is absent, rather than returning
// the IDs it does hold.
func TestDescribeNatGateways_UnknownIDAmongKnownFailsWholeCall(t *testing.T) {
	svc := setupTestService(t)
	createOut, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)

	out, err := svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		NatGatewayIds: []*string{createOut.NatGateway.NatGatewayId, aws.String("nat-0a1b2c3d4e5f60718")},
	}, testAccountID)

	assert.EqualError(t, err, awserrors.ErrorNatGatewayNotFound)
	assert.Nil(t, out, "no partial list when one ID is absent")
}

func TestDescribeNatGateways_FilterByState(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)

	name := "state"
	val := "available"
	out, err := svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{{Name: &name, Values: []*string{&val}}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NatGateways, 1)

	val2 := "deleted"
	out, err = svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{{Name: &name, Values: []*string{&val2}}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.NatGateways)
}

func TestCreateNatGateway_MissingParams(t *testing.T) {
	svc := setupTestService(t)

	_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)

	_, err = svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId: aws.String("subnet-pub1"),
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorMissingParameter)
}

func TestDescribeNatGateways_DeletedGatewayVisible(t *testing.T) {
	svc := setupTestService(t)
	createOut, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)
	natgwID := *createOut.NatGateway.NatGatewayId

	_, err = svc.DeleteNatGateway(t.Context(), &ec2.DeleteNatGatewayInput{
		NatGatewayId: aws.String(natgwID),
	}, testAccountID)
	require.NoError(t, err)

	// Describe by ID should return the deleted gateway with state=deleted
	out, err := svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		NatGatewayIds: []*string{aws.String(natgwID)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NatGateways, 1)
	assert.Equal(t, "deleted", *out.NatGateways[0].State)

	// Describe without filter should NOT include deleted gateways
	out, err = svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.NatGateways)

	// Non-existent ID should still error
	_, err = svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		NatGatewayIds: []*string{aws.String("nat-0a1b2c3d4e5f60718")},
	}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorNatGatewayNotFound)
}

func TestDescribeNatGateways_FilterByNatGatewayId(t *testing.T) {
	svc := setupTestService(t)
	createOut, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)
	natgwID := *createOut.NatGateway.NatGatewayId

	// Exact match
	out, err := svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{{Name: aws.String("nat-gateway-id"), Values: []*string{aws.String(natgwID)}}},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NatGateways, 1)
	assert.Equal(t, natgwID, *out.NatGateways[0].NatGatewayId)

	// Non-match
	out, err = svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{{Name: aws.String("nat-gateway-id"), Values: []*string{aws.String("nat-000000")}}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.NatGateways)

	// Wildcard
	out, err = svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{{Name: aws.String("nat-gateway-id"), Values: []*string{aws.String("nat-*")}}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NatGateways, 1)
}

func TestDescribeNatGateways_FilterBySubnetId(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)

	// Exact match
	out, err := svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{{Name: aws.String("subnet-id"), Values: []*string{aws.String("subnet-pub1")}}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NatGateways, 1)

	// Non-match
	out, err = svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{{Name: aws.String("subnet-id"), Values: []*string{aws.String("subnet-000000")}}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.NatGateways)
}

func TestDescribeNatGateways_FilterByVpcId(t *testing.T) {
	svc := setupTestService(t)
	_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-pub1"),
		AllocationId: aws.String("eipalloc-test1"),
	}, testAccountID)
	require.NoError(t, err)

	name := "vpc-id"
	val := "vpc-test1"
	out, err := svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{{Name: &name, Values: []*string{&val}}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NatGateways, 1)

	val2 := "vpc-nope"
	out, err = svc.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{
		Filter: []*ec2.Filter{{Name: &name, Values: []*string{&val2}}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.NatGateways)
}

func TestCreateNatGateway_PublicRefusedWithoutPublicPool(t *testing.T) {
	svc := setupTestService(t)
	svc.RefusePublic(ec2eip.NoPublicIPError(""))
	// Unknown subnet and allocation: the refusal must come before any lookup.
	_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String("subnet-nope"),
		AllocationId: aws.String("eipalloc-anything"),
	}, testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok, "unresolvable error: %v", err)
	assert.Equal(t, awserrors.ErrorUnsupportedOperation, code)
	assert.Contains(t, msg, `external mode "disabled"`)
}
