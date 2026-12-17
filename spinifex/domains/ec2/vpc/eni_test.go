package vpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createTestENI(t *testing.T, svc *VPCServiceImpl, subnetId string) string {
	t.Helper()
	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	require.NoError(t, err)
	return *out.NetworkInterface.NetworkInterfaceId
}

func TestCreateNetworkInterface(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, out.NetworkInterface)

	eni := out.NetworkInterface
	assert.Equal(t, "eni-", (*eni.NetworkInterfaceId)[:4])
	assert.Equal(t, subnetId, *eni.SubnetId)
	assert.Equal(t, vpcId, *eni.VpcId)
	assert.Equal(t, "available", *eni.Status)
	assert.Equal(t, "10.0.1.4", *eni.PrivateIpAddress)
	assert.NotEmpty(t, *eni.MacAddress)
}

func TestNetworkInterface_NamesGroupsAndPrivateAddress(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	sgId := createTestSG(t, svc, vpcId, "web")
	setHostnames(t, svc, vpcId, true)

	// Without a namer an interface carries no private name.
	unnamed := createTestENI(t, svc, subnetId)
	assert.Nil(t, describeTestENI(t, svc, unnamed).PrivateDnsName)

	svc.SetPrivateDNSNamer(func(ip string) string { return "name-of-" + ip })
	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
		Groups:   []*string{aws.String(sgId)},
	}, testAccountID)
	require.NoError(t, err)

	desc := describeTestENI(t, svc, *out.NetworkInterface.NetworkInterfaceId)
	for name, eni := range map[string]*ec2.NetworkInterface{"create": out.NetworkInterface, "describe": desc} {
		want := "name-of-" + aws.StringValue(eni.PrivateIpAddress)
		assert.Equal(t, want, aws.StringValue(eni.PrivateDnsName), name)
		require.Len(t, eni.PrivateIpAddresses, 1, name)
		assert.Equal(t, want, aws.StringValue(eni.PrivateIpAddresses[0].PrivateDnsName), name)
		require.Len(t, eni.Groups, 1, name)
		assert.Equal(t, sgId, aws.StringValue(eni.Groups[0].GroupId), name)
		assert.Equal(t, "web", aws.StringValue(eni.Groups[0].GroupName), name)
	}
}

func TestNetworkInterface_PrivateDnsNameFollowsVpcDnsHostnames(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	svc.SetPrivateDNSNamer(func(ip string) string { return "name-of-" + ip })
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	// A new VPC has enableDnsHostnames off, so its interfaces go unnamed.
	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	require.NoError(t, err)
	eniId := *out.NetworkInterface.NetworkInterfaceId
	for name, eni := range map[string]*ec2.NetworkInterface{"create": out.NetworkInterface, "describe": describeTestENI(t, svc, eniId)} {
		assert.Nil(t, eni.PrivateDnsName, name)
		require.Len(t, eni.PrivateIpAddresses, 1, name)
		assert.Nil(t, eni.PrivateIpAddresses[0].PrivateDnsName, name)
	}

	// Turning the flag on names the existing interface.
	setHostnames(t, svc, vpcId, true)
	eni := describeTestENI(t, svc, eniId)
	want := "name-of-" + aws.StringValue(eni.PrivateIpAddress)
	assert.Equal(t, want, aws.StringValue(eni.PrivateDnsName))
	assert.Equal(t, want, aws.StringValue(eni.PrivateIpAddresses[0].PrivateDnsName))

	// And turning it off again drops the name.
	setHostnames(t, svc, vpcId, false)
	eni = describeTestENI(t, svc, eniId)
	assert.Nil(t, eni.PrivateDnsName)
	assert.Nil(t, eni.PrivateIpAddresses[0].PrivateDnsName)
}

func setHostnames(t *testing.T, svc *VPCServiceImpl, vpcId string, on bool) {
	t.Helper()
	_, err := svc.ModifyVpcAttribute(context.Background(), &ec2.ModifyVpcAttributeInput{
		VpcId:              aws.String(vpcId),
		EnableDnsHostnames: &ec2.AttributeBooleanValue{Value: aws.Bool(on)},
	}, testAccountID)
	require.NoError(t, err)
}

func describeTestENI(t *testing.T, svc *VPCServiceImpl, eniId string) *ec2.NetworkInterface {
	t.Helper()
	desc, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.NetworkInterfaces, 1)
	return desc.NetworkInterfaces[0]
}

func TestCreateNetworkInterface_SequentialIPs(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	out1, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "10.0.1.4", *out1.NetworkInterface.PrivateIpAddress)

	out2, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "10.0.1.5", *out2.NetworkInterface.PrivateIpAddress)
}

func TestCreateNetworkInterface_MissingSubnet(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	_, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{}, testAccountID)
	assert.ErrorContains(t, err, "MissingParameter")
}

func TestCreateNetworkInterface_InvalidSubnet(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	_, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String("subnet-nonexistent"),
	}, testAccountID)
	assert.ErrorContains(t, err, "InvalidSubnetID.NotFound")
}

func TestCreateNetworkInterface_HonoursRequestedPrivateIP(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId:         aws.String(subnetId),
		PrivateIpAddress: aws.String("10.0.1.50"),
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, out.NetworkInterface)
	assert.Equal(t, "10.0.1.50", *out.NetworkInterface.PrivateIpAddress)
}

func TestCreateNetworkInterface_RequestedPrivateIPOutOfRange(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	_, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId:         aws.String(subnetId),
		PrivateIpAddress: aws.String("172.31.0.50"),
	}, testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)
	assert.Equal(t, "Address does not fall within the subnet's address range", msg)
}

func TestCreateNetworkInterface_RequestedPrivateIPReserved(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	_, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId:         aws.String(subnetId),
		PrivateIpAddress: aws.String("10.0.1.1"),
	}, testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)
	assert.Equal(t, "10.0.1.1 is not a usable address in subnet 10.0.1.0/24", msg)
}

func TestCreateNetworkInterface_RequestedPrivateIPAlreadyInUse(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	_, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId:         aws.String(subnetId),
		PrivateIpAddress: aws.String("10.0.1.50"),
	}, testAccountID)
	require.NoError(t, err)

	_, err = svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId:         aws.String(subnetId),
		PrivateIpAddress: aws.String("10.0.1.50"),
	}, testAccountID)
	assert.ErrorContains(t, err, awserrors.ErrorInvalidIPAddressInUse)
}

func TestCreateNetworkInterface_RequestedPrivateIPRaceHasOneWinner(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	const contenders = 8
	var wg sync.WaitGroup
	errs := make([]error, contenders)
	for i := range contenders {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
				SubnetId:         aws.String(subnetId),
				PrivateIpAddress: aws.String("10.0.1.60"),
			}, testAccountID)
			errs[i] = err
		}(i)
	}
	wg.Wait()

	successes, conflicts := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			successes++
		case awserrors.IsErrorCode(err, awserrors.ErrorInvalidIPAddressInUse):
			conflicts++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	assert.Equal(t, 1, successes)
	assert.Equal(t, contenders-1, conflicts)
}

func TestCreateNetworkInterface_WithTags(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId:    aws.String(subnetId),
		Description: aws.String("test eni"),
		TagSpecifications: []*ec2.TagSpecification{
			{
				ResourceType: aws.String("network-interface"),
				Tags: []*ec2.Tag{
					{Key: aws.String("Name"), Value: aws.String("my-eni")},
				},
			},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "test eni", *out.NetworkInterface.Description)
	require.Len(t, out.NetworkInterface.TagSet, 1)
	assert.Equal(t, "Name", *out.NetworkInterface.TagSet[0].Key)
	assert.Equal(t, "my-eni", *out.NetworkInterface.TagSet[0].Value)
}

// TestCreateNetworkInterface_DHCPDisabledTag_SuppressesDHCP proves the internal
// dhcp-disabled tag (set by the RDS launch path on the customer endpoint ENI)
// marks the ENIRecord SuppressDHCP, threads it into the vpc.create-port event
// for vpcd, and never persists as a customer-visible tag.
func TestCreateNetworkInterface_DHCPDisabledTag_SuppressesDHCP(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	eventCh := make(chan *nats.Msg, 1)
	sub, err := nc.Subscribe("vpc.create-port", func(msg *nats.Msg) {
		eventCh <- msg
	})
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String("network-interface"),
			Tags: []*ec2.Tag{
				{Key: aws.String("Name"), Value: aws.String("rds-endpoint")},
				{Key: aws.String(tags.DHCPDisabledKey), Value: aws.String(tags.DHCPDisabledValue)},
			},
		}},
	}, testAccountID)
	require.NoError(t, err)
	eniId := *out.NetworkInterface.NetworkInterfaceId

	// The internal tag never reaches the customer-visible tag set.
	require.Len(t, out.NetworkInterface.TagSet, 1)
	assert.Equal(t, "Name", *out.NetworkInterface.TagSet[0].Key)

	rec, err := svc.GetENIRecord(testAccountID, eniId)
	require.NoError(t, err)
	assert.True(t, rec.SuppressDHCP, "ENIRecord.SuppressDHCP must be set from the internal tag")
	_, hasInternalTag := rec.Tags[tags.DHCPDisabledKey]
	assert.False(t, hasInternalTag, "internal dhcp-disabled tag must not be persisted")

	select {
	case msg := <-eventCh:
		assert.Contains(t, string(msg.Data), `"suppress_dhcp":true`)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for vpc.create-port event")
	}
}

// TestCreateNetworkInterface_NoDHCPDisabledTag_LeavesDHCPEnabled proves an
// ordinary ENI (no internal tag) is unaffected: SuppressDHCP stays false and
// the wire event carries no suppress_dhcp marker.
func TestCreateNetworkInterface_NoDHCPDisabledTag_LeavesDHCPEnabled(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	eventCh := make(chan *nats.Msg, 1)
	sub, err := nc.Subscribe("vpc.create-port", func(msg *nats.Msg) {
		eventCh <- msg
	})
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	require.NoError(t, err)
	eniId := *out.NetworkInterface.NetworkInterfaceId

	rec, err := svc.GetENIRecord(testAccountID, eniId)
	require.NoError(t, err)
	assert.False(t, rec.SuppressDHCP)

	select {
	case msg := <-eventCh:
		assert.NotContains(t, string(msg.Data), `"suppress_dhcp":true`)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for vpc.create-port event")
	}
}

func TestDeleteNetworkInterface(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	_, err := svc.DeleteNetworkInterface(context.Background(), &ec2.DeleteNetworkInterfaceInput{
		NetworkInterfaceId: aws.String(eniId),
	}, testAccountID)
	require.NoError(t, err)

	// Verify deleted
	_, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	assert.ErrorContains(t, err, "InvalidNetworkInterfaceID.NotFound")
}

func TestDeleteNetworkInterface_InUse(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	// Attach the ENI
	_, err := svc.AttachENI(testAccountID, eniId, "i-test123", 0)
	require.NoError(t, err)

	// Try to delete — should fail
	_, err = svc.DeleteNetworkInterface(context.Background(), &ec2.DeleteNetworkInterfaceInput{
		NetworkInterfaceId: aws.String(eniId),
	}, testAccountID)
	code, msg, _ := awserrors.ResolveErrorDetail(err)
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)
	assert.Equal(t, "Network interface '"+eniId+"' is currently in use.", msg)
}

func TestAttachENI_RecordsAttachTimeAndNetworkCardIndex(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	before := time.Now().UTC().Truncate(time.Second)
	_, err := svc.AttachENI(testAccountID, eniId, "i-test123", 1)
	require.NoError(t, err)

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterfaces, 1)
	att := out.NetworkInterfaces[0].Attachment
	require.NotNil(t, att)
	require.NotNil(t, att.AttachTime)
	assert.False(t, att.AttachTime.Before(before))
	require.NotNil(t, att.NetworkCardIndex)
	assert.Equal(t, int64(0), *att.NetworkCardIndex)

	require.NoError(t, svc.DetachENI(context.Background(), testAccountID, eniId))
	rec, err := svc.GetENIRecord(testAccountID, eniId)
	require.NoError(t, err)
	assert.True(t, rec.AttachTime.IsZero())
}

func TestDeleteNetworkInterface_ReleasesIP(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	// Create and delete an ENI
	out1, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	require.NoError(t, err)
	ip1 := *out1.NetworkInterface.PrivateIpAddress

	_, err = svc.DeleteNetworkInterface(context.Background(), &ec2.DeleteNetworkInterfaceInput{
		NetworkInterfaceId: out1.NetworkInterface.NetworkInterfaceId,
	}, testAccountID)
	require.NoError(t, err)

	// Create another ENI — should reuse the released IP
	out2, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, ip1, *out2.NetworkInterface.PrivateIpAddress)
}

func TestDescribeNetworkInterfaces_All(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	createTestENI(t, svc, subnetId)
	createTestENI(t, svc, subnetId)

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NetworkInterfaces, 2)
}

func TestDescribeNetworkInterfaces_ByID(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	eniId := createTestENI(t, svc, subnetId)
	createTestENI(t, svc, subnetId) // second ENI

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NetworkInterfaces, 1)
	assert.Equal(t, eniId, *out.NetworkInterfaces[0].NetworkInterfaceId)
}

func TestDescribeNetworkInterfaces_FilterBySubnet(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetA := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	subnetB := createTestSubnet(t, svc, vpcId, "10.0.2.0/24")

	createTestENI(t, svc, subnetA)
	createTestENI(t, svc, subnetB)

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("subnet-id"), Values: []*string{aws.String(subnetA)}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NetworkInterfaces, 1)
	assert.Equal(t, subnetA, *out.NetworkInterfaces[0].SubnetId)
}

func TestDescribeNetworkInterfaces_NotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	_, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String("eni-0000000000000dead")},
	}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidNetworkInterfaceIDNotFound, "The networkInterface ID 'eni-0000000000000dead' does not exist")
}

func TestDescribeNetworkInterfaces_MalformedID(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	describe := func(ids ...string) error {
		_, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
			NetworkInterfaceIds: aws.StringSlice(ids),
		}, testAccountID)
		return err
	}

	for _, id := range []string{"eni-xyz", "eni-", "eni-ABC"} {
		testutil.RequireAWSError(t, describe(id), awserrors.ErrorInvalidNetworkInterfaceIdMalformed, fmt.Sprintf("Invalid id: %q", id))
	}
	testutil.RequireAWSError(t, describe("foo"), awserrors.ErrorInvalidNetworkInterfaceIdMalformed, `Invalid id: "foo" (expecting "eni-...")`)
	// Unlike a group ID, any length of lowercase hex is merely unknown.
	for _, id := range []string{"eni-12345", "eni-000000000000000000001"} {
		requireAWSCode(t, describe(id), awserrors.ErrorInvalidNetworkInterfaceIDNotFound)
	}
	requireAWSCode(t, describe("eni-0aaaaaaa", "eni-xyz"), awserrors.ErrorInvalidNetworkInterfaceIdMalformed)
}

func TestAttachENI(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	attachId, err := svc.AttachENI(testAccountID, eniId, "i-test123", 0)
	require.NoError(t, err)
	assert.Contains(t, attachId, "eni-attach-")

	// Verify status changed
	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	require.NoError(t, err)
	eni := out.NetworkInterfaces[0]
	assert.Equal(t, "in-use", *eni.Status)
	assert.NotNil(t, eni.Attachment)
	assert.Equal(t, "i-test123", *eni.Attachment.InstanceId)
	assert.Equal(t, int64(0), *eni.Attachment.DeviceIndex)
}

func TestAttachENI_AlreadyAttached(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	_, err := svc.AttachENI(testAccountID, eniId, "i-test123", 0)
	require.NoError(t, err)

	// Second attach should fail
	_, err = svc.AttachENI(testAccountID, eniId, "i-test456", 1)
	assert.ErrorContains(t, err, "InvalidNetworkInterface.InUse")
}

func TestDetachENI(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	_, err := svc.AttachENI(testAccountID, eniId, "i-test123", 0)
	require.NoError(t, err)

	err = svc.DetachENI(context.Background(), testAccountID, eniId)
	require.NoError(t, err)

	// Verify status changed back
	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "available", *out.NetworkInterfaces[0].Status)
	assert.Nil(t, out.NetworkInterfaces[0].Attachment)
}

// failNTimesDeleteKV wraps a real KeyValue and fails the first n Delete calls
// with a simulated CAS conflict, so DetachAndDeleteENI's bounded retry can be
// exercised deterministically instead of racing a live writer.
type failNTimesDeleteKV struct {
	jetstream.KeyValue

	failsLeft int
}

func (k *failNTimesDeleteKV) Delete(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	if k.failsLeft > 0 {
		k.failsLeft--
		return fmt.Errorf("simulated CAS conflict on delete")
	}
	return k.KeyValue.Delete(ctx, key, opts...)
}

// TestDetachAndDeleteENI_RetriesOnDeleteCASConflict proves the bounded retry
// path: a Delete rejected once by a stale revision must retry the whole flow
// from a fresh read rather than giving up, so a lagging replica never causes
// a leaked ENI.
func TestDetachAndDeleteENI_RetriesOnDeleteCASConflict(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	_, err := svc.AttachENI(testAccountID, eniId, "i-test123", 0)
	require.NoError(t, err)

	svc.eniKV = &failNTimesDeleteKV{KeyValue: svc.eniKV, failsLeft: 1}

	deleted, err := svc.DetachAndDeleteENI(context.Background(), testAccountID, eniId, true)
	require.NoError(t, err)
	assert.True(t, deleted)

	_, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	assert.ErrorContains(t, err, "InvalidNetworkInterfaceID.NotFound")
}

// TestDetachAndDeleteENI_ExhaustsRetriesReturnsError proves the retry is
// bounded: a Delete that never stops conflicting must surface an error
// rather than retry forever or silently drop the ENI.
func TestDetachAndDeleteENI_ExhaustsRetriesReturnsError(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	svc.eniKV = &failNTimesDeleteKV{KeyValue: svc.eniKV, failsLeft: 100}

	_, err := svc.DetachAndDeleteENI(context.Background(), testAccountID, eniId, true)
	require.Error(t, err)
}

// TestDetachAndDeleteENI_HoldsIPUntilDeleteSucceeds pins the ordering of the
// IPAM release against the KV delete. Releasing before the delete means every
// CAS retry releases again, and an IP handed back twice can be reallocated to
// another ENI in between — so a delete that never succeeds must leave the
// allocation exactly as it found it.
func TestDetachAndDeleteENI_HoldsIPUntilDeleteSucceeds(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	before, err := svc.ipam.AllocatedIPs(t.Context(), subnetId)
	require.NoError(t, err)

	svc.eniKV = &failNTimesDeleteKV{KeyValue: svc.eniKV, failsLeft: 100}
	_, err = svc.DetachAndDeleteENI(context.Background(), testAccountID, eniId, true)
	require.Error(t, err)

	after, err := svc.ipam.AllocatedIPs(t.Context(), subnetId)
	require.NoError(t, err)
	assert.Equal(t, before, after, "a failed delete must not hand the ENI's IP back to the pool")
}

// TestDetachAndDeleteENI_ForceFalseOnLiveAttachment_StaysAWSFaithful asserts
// the public-facing guard is unchanged by the new atomic path: a genuinely
// attached ENI without force must still return InvalidNetworkInterface.InUse.
func TestDetachAndDeleteENI_ForceFalseOnLiveAttachment_StaysAWSFaithful(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	_, err := svc.AttachENI(testAccountID, eniId, "i-test123", 0)
	require.NoError(t, err)

	_, err = svc.DetachAndDeleteENI(context.Background(), testAccountID, eniId, false)
	assert.ErrorContains(t, err, "InvalidNetworkInterface.InUse")

	// Rejected call must not have mutated the record.
	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "in-use", *out.NetworkInterfaces[0].Status)
}

// TestDetachAndDeleteENI_ForceTrueDeletesLiveAttachment asserts the owner
// teardown path (force=true) detaches and deletes an in-use ENI in one call,
// with no separate re-read between the two — the mechanism that closes the
// stale-replica window DetachENI+DeleteNetworkInterface used to open.
func TestDetachAndDeleteENI_ForceTrueDeletesLiveAttachment(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	_, err := svc.AttachENI(testAccountID, eniId, "i-test123", 0)
	require.NoError(t, err)

	deleted, err := svc.DetachAndDeleteENI(context.Background(), testAccountID, eniId, true)
	require.NoError(t, err)
	assert.True(t, deleted)

	_, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	assert.ErrorContains(t, err, "InvalidNetworkInterfaceID.NotFound")
}

// TestDetachAndDeleteENI_AbsentForceTrue_ReturnsNotDeletedNoError proves the
// force path distinguishes "already absent" from "deleted" — this is what
// stops the caller logging a false "Deleted ENI on termination" for an ENI
// it never touched.
func TestDetachAndDeleteENI_AbsentForceTrue_ReturnsNotDeletedNoError(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)

	deleted, err := svc.DetachAndDeleteENI(context.Background(), testAccountID, "eni-never-existed", true)
	require.NoError(t, err)
	assert.False(t, deleted, "an already-absent ENI must report deleted=false so callers don't log a false success")
}

// TestDetachAndDeleteENI_AbsentForceFalse_ReturnsNotFound asserts the public
// (non-force) path stays AWS-faithful on an absent ENI.
func TestDetachAndDeleteENI_AbsentForceFalse_ReturnsNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)

	_, err := svc.DetachAndDeleteENI(context.Background(), testAccountID, "eni-never-existed", false)
	assert.ErrorContains(t, err, "InvalidNetworkInterfaceID.NotFound")
}

// --- Filter tests ---

func TestDescribeNetworkInterfaces_FilterByVpcId(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpc1 := createTestVPC(t, svc, "10.0.0.0/16")
	vpc2 := createTestVPC(t, svc, "10.1.0.0/16")
	subnet1 := createTestSubnet(t, svc, vpc1, "10.0.1.0/24")
	subnet2 := createTestSubnet(t, svc, vpc2, "10.1.1.0/24")

	createTestENI(t, svc, subnet1)
	createTestENI(t, svc, subnet2)

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("vpc-id"), Values: []*string{aws.String(vpc1)}},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterfaces, 1)
	assert.Equal(t, vpc1, *out.NetworkInterfaces[0].VpcId)
}

func TestDescribeNetworkInterfaces_FilterByAttachmentInstanceId(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	eni1 := createTestENI(t, svc, subnetId)
	createTestENI(t, svc, subnetId) // second ENI, not attached

	// Attach first ENI to an instance
	_, err := svc.AttachENI(testAccountID, eni1, "i-attached", 0)
	require.NoError(t, err)

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("attachment.instance-id"), Values: []*string{aws.String("i-attached")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterfaces, 1)
	assert.Equal(t, eni1, *out.NetworkInterfaces[0].NetworkInterfaceId)
}

func TestDescribeNetworkInterfaces_FilterByDescription(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	// Create two ENIs with different descriptions
	out1, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId:    aws.String(subnetId),
		Description: aws.String("ELB app/my-alb/lb-123"),
	}, testAccountID)
	require.NoError(t, err)

	_, err = svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId:    aws.String(subnetId),
		Description: aws.String("regular ENI"),
	}, testAccountID)
	require.NoError(t, err)

	// Filter by description should return only the ALB ENI
	desc, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("description"), Values: []*string{aws.String("ELB app/my-alb/lb-123")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.NetworkInterfaces, 1)
	assert.Equal(t, *out1.NetworkInterface.NetworkInterfaceId, *desc.NetworkInterfaces[0].NetworkInterfaceId)
}

func TestCreateNetworkInterface_IPExhaustion(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	// /28 subnet: 16 IPs total, 4 reserved at start + 1 broadcast = 11 usable
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.0.0/28")

	// Allocate all 11 available IPs
	for i := range 11 {
		_, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
			SubnetId: aws.String(subnetId),
		}, testAccountID)
		require.NoError(t, err, "ENI %d should succeed", i)
	}

	// 12th allocation should fail — subnet exhausted
	_, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	assert.Error(t, err)
}

// --- NATS event tests ---

func TestCreateNetworkInterface_PublishesEvent(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	eventCh := make(chan *nats.Msg, 1)
	sub, err := nc.Subscribe("vpc.create-port", func(msg *nats.Msg) {
		eventCh <- msg
	})
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	require.NoError(t, err)
	eniId := *out.NetworkInterface.NetworkInterfaceId

	select {
	case msg := <-eventCh:
		assert.Contains(t, string(msg.Data), eniId)
		assert.Contains(t, string(msg.Data), subnetId)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for vpc.create-port event")
	}
}

func TestDeleteNetworkInterface_PublishesEvent(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	eventCh := make(chan *nats.Msg, 1)
	sub, err := nc.Subscribe("vpc.delete-port", func(msg *nats.Msg) {
		eventCh <- msg
	})
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	_, err = svc.DeleteNetworkInterface(context.Background(), &ec2.DeleteNetworkInterfaceInput{
		NetworkInterfaceId: aws.String(eniId),
	}, testAccountID)
	require.NoError(t, err)

	select {
	case msg := <-eventCh:
		assert.Contains(t, string(msg.Data), eniId)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for vpc.delete-port event")
	}
}

// TestDeleteNetworkInterface_VpcdDeletePortError_NonFatal proves a vpcd-side
// OVN LSP delete failure surfaces as a log, not an API error: the ENI KV row
// is already gone by the time this runs, so a failed teardown must still let
// the caller (instance terminate, appliance teardown) converge.
func TestDeleteNetworkInterface_VpcdDeletePortError_NonFatal(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	testutil.OverrideVpcdStubResponse(nc, "vpc.delete-port",
		[]byte(`{"success":false,"error":"forced-delete-port-error"}`))

	_, err := svc.DeleteNetworkInterface(context.Background(), &ec2.DeleteNetworkInterfaceInput{
		NetworkInterfaceId: aws.String(eniId),
	}, testAccountID)
	require.NoError(t, err, "a vpcd delete-port failure must not fail DeleteNetworkInterface")

	// The ENI record itself is gone regardless of the OVN-side failure.
	_, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	assert.Error(t, err)
}

func TestModifyNetworkInterfaceAttribute_SecurityGroups(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	sg1 := createTestSG(t, svc, vpcId, "grp-one")
	sg2 := createTestSG(t, svc, vpcId, "grp-two")

	_, err := svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniId),
		Groups:             []*string{aws.String(sg1), aws.String(sg2)},
	}, testAccountID)
	require.NoError(t, err)

	desc, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.NetworkInterfaces, 1)
	require.Len(t, desc.NetworkInterfaces[0].Groups, 2)
	assert.Equal(t, sg1, *desc.NetworkInterfaces[0].Groups[0].GroupId)
	assert.Equal(t, sg2, *desc.NetworkInterfaces[0].Groups[1].GroupId)
}

func TestModifyNetworkInterfaceAttribute_PublishesUpdatePortSGs(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	sg1 := createTestSG(t, svc, vpcId, "grp-mod-1")
	sg2 := createTestSG(t, svc, vpcId, "grp-mod-2")

	eventCh := make(chan *nats.Msg, 1)
	sub, err := nc.Subscribe("vpc.update-port-sgs", func(msg *nats.Msg) {
		eventCh <- msg
	})
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	_, err = svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniId),
		Groups:             []*string{aws.String(sg1), aws.String(sg2)},
	}, testAccountID)
	require.NoError(t, err)

	select {
	case msg := <-eventCh:
		assert.Contains(t, string(msg.Data), eniId)
		assert.Contains(t, string(msg.Data), sg1)
		assert.Contains(t, string(msg.Data), sg2)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for vpc.update-port-sgs event")
	}
}

func TestModifyNetworkInterfaceAttribute_DescriptionOnly_NoSGEvent(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	sub, err := nc.SubscribeSync("vpc.update-port-sgs")
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	_, err = svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniId),
		Description:        &ec2.AttributeValue{Value: aws.String("only desc")},
	}, testAccountID)
	require.NoError(t, err)

	// The service publishes on nc, so one flush delivers any event it sent.
	require.NoError(t, nc.Flush())
	events, _, err := sub.Pending()
	require.NoError(t, err)
	assert.Zero(t, events, "unexpected vpc.update-port-sgs event for description-only modify")
}

func TestCreateNetworkInterface_PublishesEventCarriesSGs(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	sgA := createTestSG(t, svc, vpcId, "grp-evt-A")

	eventCh := make(chan *nats.Msg, 1)
	sub, err := nc.Subscribe("vpc.create-port", func(msg *nats.Msg) {
		eventCh <- msg
	})
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	_, err = svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
		Groups:   []*string{aws.String(sgA)},
	}, testAccountID)
	require.NoError(t, err)

	select {
	case msg := <-eventCh:
		assert.Contains(t, string(msg.Data), sgA)
		assert.Contains(t, string(msg.Data), `"security_group_ids"`)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for vpc.create-port event")
	}
}

func TestModifyNetworkInterfaceAttribute_Description(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	_, err := svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniId),
		Description:        &ec2.AttributeValue{Value: aws.String("updated description")},
	}, testAccountID)
	require.NoError(t, err)

	desc, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.NetworkInterfaces, 1)
	assert.Equal(t, "updated description", *desc.NetworkInterfaces[0].Description)
}

func TestModifyNetworkInterfaceAttribute_SourceDestCheckOnly(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	// New ENIs default to SourceDestCheck=true
	assert.True(t, describedSourceDestCheck(t, svc, eniId))

	// SourceDestCheck=true as the sole attribute is accepted
	_, err := svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniId),
		SourceDestCheck:    &ec2.AttributeBooleanValue{Value: aws.Bool(true)},
	}, testAccountID)
	require.NoError(t, err)
	assert.True(t, describedSourceDestCheck(t, svc, eniId))
}

func TestModifyNetworkInterfaceAttribute_SourceDestCheckOnly_NoSGEvent(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	sub, err := nc.SubscribeSync("vpc.update-port-sgs")
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	_, err = svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniId),
		SourceDestCheck:    &ec2.AttributeBooleanValue{Value: aws.Bool(true)},
	}, testAccountID)
	require.NoError(t, err)

	// The service publishes on nc, so one flush delivers any event it sent.
	require.NoError(t, nc.Flush())
	events, _, err := sub.Pending()
	require.NoError(t, err)
	assert.Zero(t, events, "unexpected vpc.update-port-sgs event for source-dest-check-only modify")
}

func TestModifyNetworkInterfaceAttribute_NoAttributes(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	_, err := svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniId),
	}, testAccountID)
	assert.ErrorContains(t, err, "InvalidParameterValue")
}

func TestModifyNetworkInterfaceAttribute_NotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)

	_, err := svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String("eni-nonexistent"),
		Groups:             []*string{aws.String("sg-111")},
	}, testAccountID)
	assert.ErrorContains(t, err, "InvalidNetworkInterfaceID.NotFound")
}

func TestModifyNetworkInterfaceAttribute_MissingID(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)

	_, err := svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		Groups: []*string{aws.String("sg-111")},
	}, testAccountID)
	assert.ErrorContains(t, err, "MissingParameter")
}

func TestCreateNetworkInterface_WithSecurityGroups(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	sgA := createTestSG(t, svc, vpcId, "grp-aaa")
	sgB := createTestSG(t, svc, vpcId, "grp-bbb")

	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
		Groups:   []*string{aws.String(sgA), aws.String(sgB)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterface.Groups, 2)
	assert.Equal(t, sgA, *out.NetworkInterface.Groups[0].GroupId)
	assert.Equal(t, sgB, *out.NetworkInterface.Groups[1].GroupId)
}

func TestCreateNetworkInterface_FallsBackToDefaultSG(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	defaultSG := findDefaultSGInVPC(t, svc, vpcId)

	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterface.Groups, 1)
	assert.Equal(t, defaultSG, *out.NetworkInterface.Groups[0].GroupId)
}

func TestDescribeNetworkInterfaces_FilterByNetworkInterfaceId(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	eniId := createTestENI(t, svc, subnetId)
	createTestENI(t, svc, subnetId)

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("network-interface-id"), Values: []*string{aws.String(eniId)}},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterfaces, 1)
	assert.Equal(t, eniId, *out.NetworkInterfaces[0].NetworkInterfaceId)

	// Wildcard
	out, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("network-interface-id"), Values: []*string{aws.String("eni-*")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NetworkInterfaces, 2)
}

func TestDescribeNetworkInterfaces_FilterByStatus(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	eni1 := createTestENI(t, svc, subnetId)
	createTestENI(t, svc, subnetId) // stays available

	_, err := svc.AttachENI(testAccountID, eni1, "i-test", 0)
	require.NoError(t, err)

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("status"), Values: []*string{aws.String("in-use")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterfaces, 1)
	assert.Equal(t, eni1, *out.NetworkInterfaces[0].NetworkInterfaceId)

	out, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("status"), Values: []*string{aws.String("available")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NetworkInterfaces, 1)
}

func TestDescribeNetworkInterfaces_FilterByPrivateIpAddress(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	createTestENI(t, svc, subnetId) // 10.0.1.4
	createTestENI(t, svc, subnetId) // 10.0.1.5

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("private-ip-address"), Values: []*string{aws.String("10.0.1.4")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterfaces, 1)
	assert.Equal(t, "10.0.1.4", *out.NetworkInterfaces[0].PrivateIpAddress)

	// Wildcard
	out, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("private-ip-address"), Values: []*string{aws.String("10.0.1.*")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NetworkInterfaces, 2)

	// Non-match
	out, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("private-ip-address"), Values: []*string{aws.String("192.168.0.1")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.NetworkInterfaces)
}

func TestDescribeNetworkInterfaces_FilterByAvailabilityZone(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	// Create subnet with explicit AZ
	subnetOut, err := svc.CreateSubnet(context.Background(), &ec2.CreateSubnetInput{
		VpcId:            aws.String(vpcId),
		CidrBlock:        aws.String("10.0.1.0/24"),
		AvailabilityZone: aws.String("ap-southeast-2a"),
	}, testAccountID)
	require.NoError(t, err)
	subnetId := *subnetOut.Subnet.SubnetId

	createTestENI(t, svc, subnetId)

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("availability-zone"), Values: []*string{aws.String("ap-southeast-2a")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NetworkInterfaces, 1)

	out, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("availability-zone"), Values: []*string{aws.String("us-east-1a")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.NetworkInterfaces)
}

func TestDescribeNetworkInterfaces_FilterByGroupId(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	sgA := createTestSG(t, svc, vpcId, "grp-aaa")
	sgB := createTestSG(t, svc, vpcId, "grp-bbb")

	// Create ENI with security groups
	out, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
		Groups:   []*string{aws.String(sgA), aws.String(sgB)},
	}, testAccountID)
	require.NoError(t, err)
	eniId := *out.NetworkInterface.NetworkInterfaceId

	createTestENI(t, svc, subnetId) // no SGs

	// Match one of the SGs
	desc, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("group-id"), Values: []*string{aws.String(sgB)}},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.NetworkInterfaces, 1)
	assert.Equal(t, eniId, *desc.NetworkInterfaces[0].NetworkInterfaceId)

	// Non-match
	desc, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("group-id"), Values: []*string{aws.String("sg-zzz")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, desc.NetworkInterfaces)
}

func TestDescribeNetworkInterfaces_FilterByMacAddress(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	outCreate, err := svc.CreateNetworkInterface(context.Background(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(subnetId),
	}, testAccountID)
	require.NoError(t, err)
	mac := *outCreate.NetworkInterface.MacAddress

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("mac-address"), Values: []*string{aws.String(mac)}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NetworkInterfaces, 1)

	out, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("mac-address"), Values: []*string{aws.String("ff:ff:ff:ff:ff:ff")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.NetworkInterfaces)
}

func TestDescribeNetworkInterfaces_FilterByAttachmentId(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	eniId := createTestENI(t, svc, subnetId)
	attachId, err := svc.AttachENI(testAccountID, eniId, "i-test", 0)
	require.NoError(t, err)

	createTestENI(t, svc, subnetId) // not attached

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("attachment.attachment-id"), Values: []*string{aws.String(attachId)}},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterfaces, 1)
	assert.Equal(t, eniId, *out.NetworkInterfaces[0].NetworkInterfaceId)
}

func TestDescribeNetworkInterfaces_FilterByAttachmentStatus(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")

	eni1 := createTestENI(t, svc, subnetId)
	createTestENI(t, svc, subnetId) // stays detached

	_, err := svc.AttachENI(testAccountID, eni1, "i-test", 0)
	require.NoError(t, err)

	// Filter attached
	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("attachment.status"), Values: []*string{aws.String("attached")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterfaces, 1)
	assert.Equal(t, eni1, *out.NetworkInterfaces[0].NetworkInterfaceId)

	// Filter detached
	out, err = svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("attachment.status"), Values: []*string{aws.String("detached")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.NetworkInterfaces, 1)
	assert.NotEqual(t, eni1, *out.NetworkInterfaces[0].NetworkInterfaceId)
}

// --- isEIPOwned tests ---

// setupEIPTestService creates a VPC service with an EIP KV bucket wired in.
func setupEIPTestService(t *testing.T) (*VPCServiceImpl, jetstream.KeyValue) {
	t.Helper()
	svc, nc := newPooledTestVPCService(t, nil)
	js := testutil.NewJetStream(t, nc)

	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "eip-test"})
	require.NoError(t, err)
	svc.eipKV = kv

	return svc, kv
}

func putEIPRecord(t *testing.T, kv jetstream.KeyValue, key, eniID string) {
	t.Helper()
	data, err := json.Marshal(struct {
		ENIId string `json:"eni_id"`
	}{ENIId: eniID})
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), key, data)
	require.NoError(t, err)
}

func TestIsEIPOwned_NilKV(t *testing.T) {
	t.Parallel()
	svc := &VPCServiceImpl{eipKV: nil}

	owned, err := svc.isEIPOwned(context.Background(), "eni-111", testAccountID)
	assert.NoError(t, err)
	assert.False(t, owned)
}

func TestIsEIPOwned_NoKeys(t *testing.T) {
	t.Parallel()
	svc, _ := setupEIPTestService(t)

	owned, err := svc.isEIPOwned(context.Background(), "eni-111", testAccountID)
	assert.NoError(t, err)
	assert.False(t, owned)
}

func TestIsEIPOwned_MatchingENI(t *testing.T) {
	t.Parallel()
	svc, kv := setupEIPTestService(t)
	putEIPRecord(t, kv, testAccountID+".eipalloc-001", "eni-111")

	owned, err := svc.isEIPOwned(context.Background(), "eni-111", testAccountID)
	assert.NoError(t, err)
	assert.True(t, owned)
}

func TestIsEIPOwned_NonMatchingENI(t *testing.T) {
	t.Parallel()
	svc, kv := setupEIPTestService(t)
	putEIPRecord(t, kv, testAccountID+".eipalloc-001", "eni-222")

	owned, err := svc.isEIPOwned(context.Background(), "eni-111", testAccountID)
	assert.NoError(t, err)
	assert.False(t, owned)
}

func TestIsEIPOwned_WrongAccountPrefix(t *testing.T) {
	t.Parallel()
	svc, kv := setupEIPTestService(t)
	putEIPRecord(t, kv, "999999999999.eipalloc-001", "eni-111")

	owned, err := svc.isEIPOwned(context.Background(), "eni-111", testAccountID)
	assert.NoError(t, err)
	assert.False(t, owned)
}

func TestIsEIPOwned_MalformedJSON(t *testing.T) {
	t.Parallel()
	svc, kv := setupEIPTestService(t)
	_, err := kv.Put(t.Context(), testAccountID+".eipalloc-001", []byte("not json"))
	require.NoError(t, err)

	owned, err := svc.isEIPOwned(context.Background(), "eni-111", testAccountID)
	assert.NoError(t, err)
	assert.False(t, owned)
}

func TestIsEIPOwned_MultipleRecords_OneMatches(t *testing.T) {
	t.Parallel()
	svc, kv := setupEIPTestService(t)
	putEIPRecord(t, kv, testAccountID+".eipalloc-001", "eni-aaa")
	putEIPRecord(t, kv, testAccountID+".eipalloc-002", "eni-target")
	putEIPRecord(t, kv, testAccountID+".eipalloc-003", "eni-bbb")

	owned, err := svc.isEIPOwned(context.Background(), "eni-target", testAccountID)
	assert.NoError(t, err)
	assert.True(t, owned)
}

// --- validateSGAttachment ---

func TestValidateSGAttachment_OK(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcID := createTestVPC(t, svc, "10.0.0.0/16")
	sg := createTestSG(t, svc, vpcID, "ok")

	err := svc.validateSGAttachment(t.Context(), testAccountID, []string{sg}, vpcID)
	assert.NoError(t, err)
}

func TestValidateSGAttachment_EmptyList(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcID := createTestVPC(t, svc, "10.0.0.0/16")

	err := svc.validateSGAttachment(t.Context(), testAccountID, nil, vpcID)
	assert.ErrorContains(t, err, "MissingParameter")
}

func TestValidateSGAttachment_TooMany(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcID := createTestVPC(t, svc, "10.0.0.0/16")
	sgs := make([]string, 6)
	for i := range sgs {
		sgs[i] = createTestSG(t, svc, vpcID, fmt.Sprintf("grp-%d", i))
	}

	err := svc.validateSGAttachment(t.Context(), testAccountID, sgs, vpcID)
	assert.ErrorContains(t, err, "SecurityGroupsPerInterfaceLimitExceeded")
}

func TestValidateSGAttachment_UnknownVPC(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	err := svc.validateSGAttachment(t.Context(), testAccountID, []string{"sg-aaa"}, "vpc-missing")
	assert.ErrorContains(t, err, "InvalidVpcID.NotFound")
}

func TestValidateSGAttachment_SGNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcID := createTestVPC(t, svc, "10.0.0.0/16")

	err := svc.validateSGAttachment(t.Context(), testAccountID, []string{"sg-doesntexist"}, vpcID)
	assert.ErrorContains(t, err, "InvalidGroup.NotFound")
}

func TestValidateSGAttachment_CrossVPC(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcA := createTestVPC(t, svc, "10.0.0.0/16")
	vpcB := createTestVPC(t, svc, "10.1.0.0/16")
	sgInA := createTestSG(t, svc, vpcA, "in-a")

	err := svc.validateSGAttachment(t.Context(), testAccountID, []string{sgInA}, vpcB)
	assert.ErrorContains(t, err, "InvalidParameterValue")
}

// ModifyNetworkInterfaceAttribute must propagate vpcd errors so the
// caller knows OVN port-group reconciliation didn't happen. The KV record
// already changed by this point — that's intentional (reconciler converges).
func TestModifyNetworkInterfaceAttribute_VpcdError_Propagated(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	sg1 := createTestSG(t, svc, vpcId, "grp-mod-fail-1")

	// Swap the stub's vpc.update-port-sgs reply to an error in-place so
	// there's exactly one responder (no race with a layered subscriber).
	testutil.OverrideVpcdStubResponse(nc, "vpc.update-port-sgs",
		[]byte(`{"success":false,"error":"forced-update-port-sgs-error"}`))

	_, err := svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniId),
		Groups:             []*string{aws.String(sg1)},
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "forced-update-port-sgs-error")
}

// TestUpdateENIPublicIP_Success: persists PublicIpAddress + PublicIpPool on
// the ENI record so DescribeNetworkInterfaces shows the auto-assigned public
// IP after RunInstances and EIP associate-address.
func TestUpdateENIPublicIP_Success(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	require.NoError(t, svc.UpdateENIPublicIP(testAccountID, eniId, "203.0.113.7", "amazon"))

	out, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.NetworkInterfaces, 1)
	require.NotNil(t, out.NetworkInterfaces[0].Association)
	assert.Equal(t, "203.0.113.7", *out.NetworkInterfaces[0].Association.PublicIp)
}

func TestUpdateENIPublicIP_NotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)

	err := svc.UpdateENIPublicIP(testAccountID, "eni-missing", "203.0.113.8", "amazon")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "eni-missing")
}

// A start writes and clears the ENI's address only over the address it
// expects, so an Elastic IP another request stamped is kept.
func TestSwapENIPublicIP_WritesOnlyOverTheExpectedAddress(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	ctx := context.Background()
	publicIP := func() string {
		rec, err := svc.GetENIRecord(testAccountID, eniId)
		require.NoError(t, err)
		return rec.PublicIpAddress
	}

	swapped, err := svc.SwapENIPublicIP(ctx, testAccountID, eniId, "", "203.0.113.20", "wan")
	require.NoError(t, err)
	assert.True(t, swapped)
	assert.Equal(t, "203.0.113.20", publicIP())

	require.NoError(t, svc.UpdateENIPublicIP(testAccountID, eniId, "198.51.100.9", "wan"))
	swapped, err = svc.SwapENIPublicIP(ctx, testAccountID, eniId, "203.0.113.20", "", "")
	require.NoError(t, err)
	assert.False(t, swapped)
	assert.Equal(t, "198.51.100.9", publicIP(), "a clear for another address removed the Elastic IP")

	swapped, err = svc.SwapENIPublicIP(ctx, testAccountID, eniId, "", "203.0.113.21", "wan")
	require.NoError(t, err)
	assert.False(t, swapped)
	assert.Equal(t, "198.51.100.9", publicIP(), "a start wrote over the Elastic IP")

	swapped, err = svc.SwapENIPublicIP(ctx, testAccountID, eniId, "198.51.100.9", "", "")
	require.NoError(t, err)
	assert.True(t, swapped)
	assert.Empty(t, publicIP())
}

// AWS checks the attribute combination before it looks the interface up, and
// its order of names is unstable, so only the names are asserted.
func TestModifyNetworkInterfaceAttribute_MultipleAttributes(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)

	_, err := svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String("eni-nonexistent"),
		Groups:             []*string{aws.String("sg-111")},
		Description:        &ec2.AttributeValue{Value: aws.String("desc")},
	}, testAccountID)
	code, msg, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok, "error %v carries no AWS code", err)
	assert.Equal(t, awserrors.ErrorInvalidParameterCombination, code)
	assert.Contains(t, msg, "Fields for multiple attribute types specified: ")
	assert.Contains(t, msg, "description")
	assert.Contains(t, msg, "securityGroups")
}

// RunInstances' interface goes with the instance; one the customer attaches
// stays, even when an earlier attachment had marked it delete-on-termination.
func TestAttachENI_DeleteOnTerminationDefaults(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	launchENI := createTestENI(t, svc, subnetId)
	customerENI := createTestENI(t, svc, subnetId)

	_, err := svc.AttachENI(testAccountID, launchENI, "i-launch", 0)
	require.NoError(t, err)
	_, err = svc.AttachENI(testAccountID, customerENI, "i-launch", 1)
	require.NoError(t, err)
	require.NoError(t, svc.DetachENI(context.Background(), testAccountID, customerENI))
	_, err = svc.AttachNetworkInterface(testAccountID, customerENI, "i-other", 1)
	require.NoError(t, err)

	desc, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(launchENI), aws.String(customerENI)},
	}, testAccountID)
	require.NoError(t, err)
	got := map[string]bool{}
	for _, ni := range desc.NetworkInterfaces {
		require.NotNil(t, ni.Attachment)
		got[*ni.NetworkInterfaceId] = aws.BoolValue(ni.Attachment.DeleteOnTermination)
	}
	assert.Equal(t, map[string]bool{launchENI: true, customerENI: false}, got)
}

func TestModifyNetworkInterfaceAttribute_AttachmentDeleteOnTermination(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcId := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcId, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	attachId, err := svc.AttachNetworkInterface(testAccountID, eniId, "i-test123", 1)
	require.NoError(t, err)

	modify := func(attachmentID *string, dot bool) error {
		_, err := svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
			NetworkInterfaceId: aws.String(eniId),
			Attachment: &ec2.NetworkInterfaceAttachmentChanges{
				AttachmentId:        attachmentID,
				DeleteOnTermination: aws.Bool(dot),
			},
		}, testAccountID)
		return err
	}

	assert.True(t, awserrors.IsErrorCode(modify(nil, true), awserrors.ErrorMissingParameter))
	assert.True(t, awserrors.IsErrorCode(modify(aws.String("eni-attach-0000000000000000"), true), awserrors.ErrorInvalidAttachmentIDNotFound))

	require.NoError(t, modify(aws.String(attachId), true))
	rec, err := svc.GetENIRecord(testAccountID, eniId)
	require.NoError(t, err)
	require.NotNil(t, rec.DeleteOnTermination)
	assert.True(t, *rec.DeleteOnTermination)

	require.NoError(t, modify(aws.String(attachId), false))
	rec, err = svc.GetENIRecord(testAccountID, eniId)
	require.NoError(t, err)
	require.NotNil(t, rec.DeleteOnTermination)
	assert.False(t, *rec.DeleteOnTermination)
}

// sdcAdmission answers with ok and err, and counts calls to done.
type sdcAdmission struct {
	ok    bool
	err   error
	calls int
	dones int
}

func (a *sdcAdmission) admit(context.Context) (func(), bool, error) {
	a.calls++
	return func() { a.dones++ }, a.ok, a.err
}

func setSourceDestCheck(svc *VPCServiceImpl, eniId string, v bool) error {
	_, err := svc.ModifyNetworkInterfaceAttribute(context.Background(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniId),
		SourceDestCheck:    &ec2.AttributeBooleanValue{Value: aws.Bool(v)},
	}, testAccountID)
	return err
}

func describedSourceDestCheck(t *testing.T, svc *VPCServiceImpl, eniId string) bool {
	t.Helper()
	desc, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniId)},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.NetworkInterfaces, 1)
	return aws.BoolValue(desc.NetworkInterfaces[0].SourceDestCheck)
}

func storedENIRevision(t *testing.T, svc *VPCServiceImpl, eniId string) uint64 {
	t.Helper()
	entry, err := svc.eniKV.Get(t.Context(), kvstore.AccountKey(testAccountID, eniId))
	require.NoError(t, err)
	return entry.Revision()
}

func TestModifyNetworkInterfaceAttribute_SourceDestCheckFalsePersists(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	a := &sdcAdmission{ok: true}
	svc.SetInterfaceRouteAdmission(a.admit)
	subnetId := createTestSubnet(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)

	require.NoError(t, setSourceDestCheck(svc, eniId, false))
	assert.False(t, describedSourceDestCheck(t, svc, eniId))
	rec, err := svc.GetENIRecord(testAccountID, eniId)
	require.NoError(t, err)
	require.NotNil(t, rec.SourceDestCheck)
	assert.False(t, *rec.SourceDestCheck)
	assert.Equal(t, 1, a.calls)
	assert.Equal(t, 1, a.dones, "the admission is released once")

	require.NoError(t, setSourceDestCheck(svc, eniId, true))
	assert.True(t, describedSourceDestCheck(t, svc, eniId))
	rec, err = svc.GetENIRecord(testAccountID, eniId)
	require.NoError(t, err)
	assert.Nil(t, rec.SourceDestCheck, "true is stored as the absent default")
	assert.Equal(t, 1, a.calls, "true is never gated")
}

func TestModifyNetworkInterfaceAttribute_SourceDestCheckFalseBelowLevel(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	subnetId := createTestSubnet(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	rev := storedENIRevision(t, svc, eniId)

	testutil.RequireAWSCode(t, setSourceDestCheck(svc, eniId, false), awserrors.ErrorUnsupported)

	a := &sdcAdmission{ok: false}
	svc.SetInterfaceRouteAdmission(a.admit)
	testutil.RequireAWSCode(t, setSourceDestCheck(svc, eniId, false), awserrors.ErrorUnsupported)
	assert.Equal(t, 1, a.dones)

	a.err = errors.New("level store unavailable")
	testutil.RequireAWSCode(t, setSourceDestCheck(svc, eniId, false), awserrors.ErrorServerInternal)
	assert.Equal(t, 2, a.dones)

	assert.Equal(t, rev, storedENIRevision(t, svc, eniId), "nothing is written")
	assert.True(t, describedSourceDestCheck(t, svc, eniId))
}

// A customer may not change the check of an interface a service manages.
func TestModifyNetworkInterfaceAttribute_SourceDestCheckRequesterManaged(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	svc.SetInterfaceRouteAdmission((&sdcAdmission{ok: true}).admit)
	subnetId := createTestSubnet(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	require.NoError(t, svc.UpdateENI(testAccountID, eniId, func(r *ENIRecord) {
		r.Tags = map[string]string{"spinifex:managed-by": "elbv2"}
	}))
	rev := storedENIRevision(t, svc, eniId)

	for _, v := range []bool{false, true} {
		testutil.RequireAWSError(t, setSourceDestCheck(svc, eniId, v),
			awserrors.ErrorAuthFailure, "You do not have permission to access the specified resource.")
	}
	assert.Equal(t, rev, storedENIRevision(t, svc, eniId), "nothing is written")
}

// A gateway load balancer interface carries no security group, so a customer
// cannot set one on it.
func TestModifyNetworkInterfaceAttribute_GroupsOnAGatewayInterface(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	vpcID := createTestVPC(t, svc, "10.0.0.0/16")
	subnetId := createTestSubnet(t, svc, vpcID, "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	require.NoError(t, svc.UpdateENI(testAccountID, eniId, func(r *ENIRecord) {
		r.InterfaceType = InterfaceTypeGatewayLoadBalancerEndpoint
	}))
	rev := storedENIRevision(t, svc, eniId)

	_, err := svc.ModifyNetworkInterfaceAttribute(t.Context(), &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniId), Groups: aws.StringSlice([]string{"sg-00000000000000001"})}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorAuthFailure, "You do not have permission to access the specified resource.")
	assert.Equal(t, rev, storedENIRevision(t, svc, eniId), "nothing is written")
}

// olderENIRecord is the record as a daemon before the check field encodes it.
type olderENIRecord struct {
	NetworkInterfaceId string            `json:"network_interface_id"`
	SubnetId           string            `json:"subnet_id"`
	VpcId              string            `json:"vpc_id"`
	PrivateIpAddress   string            `json:"private_ip_address"`
	MacAddress         string            `json:"mac_address"`
	Description        string            `json:"description"`
	Status             string            `json:"status"`
	SecurityGroupIds   []string          `json:"security_group_ids,omitempty"`
	Tags               map[string]string `json:"tags"`
}

// An older writer's rewrite drops the disabled check, so the drain must count
// such interfaces before any older daemon returns.
func TestSourceDestCheck_OlderWriterDropsIt(t *testing.T) {
	t.Parallel()
	svc := setupTestVPCService(t)
	svc.SetInterfaceRouteAdmission((&sdcAdmission{ok: true}).admit)
	js := testutil.NewJetStream(t, svc.natsConn)
	subnetId := createTestSubnet(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "10.0.1.0/24")
	eniId := createTestENI(t, svc, subnetId)
	require.NoError(t, setSourceDestCheck(svc, eniId, false))
	n, err := CountSourceDestCheckDisabled(t.Context(), js)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	key := kvstore.AccountKey(testAccountID, eniId)
	entry, err := svc.eniKV.Get(t.Context(), key)
	require.NoError(t, err)
	var older olderENIRecord
	require.NoError(t, json.Unmarshal(entry.Value(), &older))
	older.Description = "changed by an older daemon"
	data, err := json.Marshal(older)
	require.NoError(t, err)
	_, err = svc.eniKV.Update(t.Context(), key, data, entry.Revision())
	require.NoError(t, err)

	assert.True(t, describedSourceDestCheck(t, svc, eniId))
	n, err = CountSourceDestCheckDisabled(t.Context(), js)
	require.NoError(t, err)
	assert.Zero(t, n)
}
