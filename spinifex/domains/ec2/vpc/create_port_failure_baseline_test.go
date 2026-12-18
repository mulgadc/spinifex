//test:in-package — the cases read the unexported svc.ipam allocations and the in-package
//VPC and NATS fixtures beside the create-port path they exercise.

package vpc

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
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

func servingENIInput(subnetID string) *ec2.CreateNetworkInterfaceInput {
	return &ec2.CreateNetworkInterfaceInput{SubnetId: aws.String(subnetID), Description: aws.String("Bedrock serving NIC")}
}

func subnetENIs(t *testing.T, svc *VPCServiceImpl, subnetID string) []*ec2.NetworkInterface {
	t.Helper()
	desc, err := svc.DescribeNetworkInterfaces(context.Background(), &ec2.DescribeNetworkInterfacesInput{
		Filters: []*ec2.Filter{{Name: aws.String("subnet-id"), Values: []*string{aws.String(subnetID)}}},
	}, testAccountID)
	require.NoError(t, err)
	return desc.NetworkInterfaces
}

func allocatedCount(t *testing.T, svc *VPCServiceImpl, subnetID string) int {
	t.Helper()
	ips, err := svc.ipam.AllocatedIPs(context.Background(), subnetID)
	require.NoError(t, err)
	return len(ips)
}

// assertConsumerMark checks the mark a consumer reads without importing vpc.
func assertConsumerMark(t *testing.T, err error) {
	t.Helper()
	var marked interface{ ENINotAllocated() bool }
	if assert.ErrorAs(t, err, &marked) {
		assert.True(t, marked.ENINotAllocated())
	}
}

// The acknowledgment arrives before any VPC effect and names the returned ENI.
func TestCreateNetworkInterfaceAcknowledged_AcksBeforeEffects(t *testing.T) {
	t.Parallel()
	svc, _ := setupTestVPCServiceWithNC(t)
	subnetID := createTestSubnet(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "10.0.1.0/24")
	before := allocatedCount(t, svc, subnetID)

	var ackedID, ackedSubnet string
	out, err := svc.CreateNetworkInterfaceAcknowledged(context.Background(), servingENIInput(subnetID), testAccountID,
		func(_ context.Context, eniID, subnetID string) error {
			assert.Equal(t, before, allocatedCount(t, svc, subnetID), "no address before the acknowledgment")
			assert.Empty(t, subnetENIs(t, svc, subnetID), "no record before the acknowledgment")
			ackedID, ackedSubnet = eniID, subnetID
			return nil
		})
	require.NoError(t, err)
	assert.Equal(t, ackedID, aws.StringValue(out.NetworkInterface.NetworkInterfaceId))
	assert.Equal(t, subnetID, ackedSubnet)
}

// A failed acknowledgment is marked and leaves no record, address or port.
func TestCreateNetworkInterfaceAcknowledged_FailedAckMakesNoEffects(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	subnetID := createTestSubnet(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "10.0.1.0/24")
	before := allocatedCount(t, svc, subnetID)
	testutil.OverrideVpcdStubResponse(nc, "vpc.create-port", []byte(`{"success":false,"error":"create-port-must-not-run"}`))

	out, err := svc.CreateNetworkInterfaceAcknowledged(context.Background(), servingENIInput(subnetID), testAccountID,
		func(context.Context, string, string) error { return errors.New("claim superseded") })
	require.ErrorIs(t, err, ErrENINotAllocated)
	assertConsumerMark(t, err)
	assert.ErrorContains(t, err, "claim superseded")
	assert.NotContains(t, err.Error(), "create-port-must-not-run")
	assert.Nil(t, out)
	assert.Empty(t, subnetENIs(t, svc, subnetID))
	assert.Equal(t, before, allocatedCount(t, svc, subnetID))
}

// An acknowledged create with managed attributes is refused before the
// acknowledgment and before any record, address or port.
func TestCreateNetworkInterfaceAcknowledged_ManagedAttributesRefused(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	subnetID := createTestSubnet(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "10.0.1.0/24")
	before := allocatedCount(t, svc, subnetID)
	testutil.OverrideVpcdStubResponse(nc, "vpc.create-port", []byte(`{"success":false,"error":"create-port-must-not-run"}`))

	var acked atomic.Bool
	out, err := svc.createNetworkInterface(context.Background(), servingENIInput(subnetID), testAccountID,
		ManagedInterface{InterfaceType: InterfaceTypeGatewayLoadBalancer},
		func(context.Context, string, string) error { acked.Store(true); return nil })
	require.EqualError(t, err, awserrors.ErrorServerInternal)
	assert.Nil(t, out)
	assert.False(t, acked.Load(), "the acknowledgment is not called")
	assert.Empty(t, subnetENIs(t, svc, subnetID))
	assert.Equal(t, before, allocatedCount(t, svc, subnetID))
}

// An exhausted subnet is a proven refusal for the acknowledged call only; the
// public call keeps its unmarked InternalError.
func TestCreateNetworkInterfaceAcknowledged_FullSubnetRefusal(t *testing.T) {
	t.Parallel()
	svc, _ := setupTestVPCServiceWithNC(t)
	subnetID := createTestSubnet(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "10.0.1.0/28")
	for range 11 {
		_, err := svc.CreateNetworkInterface(context.Background(), servingENIInput(subnetID), testAccountID)
		require.NoError(t, err)
	}
	full := len(subnetENIs(t, svc, subnetID))

	_, pubErr := svc.CreateNetworkInterface(context.Background(), servingENIInput(subnetID), testAccountID)
	require.EqualError(t, pubErr, awserrors.ErrorServerInternal)
	assert.NotErrorIs(t, pubErr, ErrENINotAllocated)

	acks := 0
	_, err := svc.CreateNetworkInterfaceAcknowledged(context.Background(), servingENIInput(subnetID), testAccountID,
		func(context.Context, string, string) error { acks++; return nil })
	require.ErrorIs(t, err, ErrENINotAllocated)
	assertConsumerMark(t, err)
	assert.EqualError(t, err, awserrors.ErrorServerInternal)
	assert.Equal(t, 1, acks)
	assert.Len(t, subnetENIs(t, svc, subnetID), full)
	assert.Equal(t, full, allocatedCount(t, svc, subnetID))
}

// A create-port failure after acknowledgment is not a proven refusal.
func TestCreateNetworkInterfaceAcknowledged_CreatePortFailureIsUnmarked(t *testing.T) {
	t.Parallel()
	svc, nc := setupTestVPCServiceWithNC(t)
	subnetID := createTestSubnet(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "10.0.1.0/24")
	testutil.OverrideVpcdStubResponse(nc, "vpc.create-port", []byte(`{"success":false,"error":"forced-create-port-error"}`))

	var ackedID string
	_, err := svc.CreateNetworkInterfaceAcknowledged(context.Background(), servingENIInput(subnetID), testAccountID,
		func(_ context.Context, eniID, _ string) error { ackedID = eniID; return nil })
	require.ErrorContains(t, err, "forced-create-port-error")
	assert.NotErrorIs(t, err, ErrENINotAllocated)
	enis := subnetENIs(t, svc, subnetID)
	require.Len(t, enis, 1)
	assert.Equal(t, ackedID, aws.StringValue(enis[0].NetworkInterfaceId))
}

// committedLostReplyKV commits each write and then reports its reply lost.
type committedLostReplyKV struct {
	jetstream.KeyValue

	writes atomic.Int32
}

func (k *committedLostReplyKV) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	if _, err := k.KeyValue.Create(ctx, key, value, opts...); err != nil {
		return 0, err
	}
	k.writes.Add(1)
	return 0, jetstream.ErrNoStreamResponse
}

func (k *committedLostReplyKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	if _, err := k.KeyValue.Update(ctx, key, value, last); err != nil {
		return 0, err
	}
	k.writes.Add(1)
	return 0, jetstream.ErrNoStreamResponse
}

// A committed IPAM write whose reply is lost is unmarked and is not replayed.
func TestCreateNetworkInterfaceAcknowledged_LostIPAMReplyIsUnmarked(t *testing.T) {
	t.Parallel()
	svc, _ := setupTestVPCServiceWithNC(t)
	subnetID := createTestSubnet(t, svc, createTestVPC(t, svc, "10.0.0.0/16"), "10.0.1.0/24")
	realKV, err := svc.ipam.store.KV(context.Background())
	require.NoError(t, err)
	lossy := &committedLostReplyKV{KeyValue: realKV}
	svc.ipam = NewIPAMWithKV(lossy)

	var ackedID string
	_, err = svc.CreateNetworkInterfaceAcknowledged(context.Background(), servingENIInput(subnetID), testAccountID,
		func(_ context.Context, eniID, _ string) error { ackedID = eniID; return nil })
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrENINotAllocated)
	assert.EqualValues(t, 1, lossy.writes.Load(), "the write is not replayed")
	assert.Empty(t, subnetENIs(t, svc, subnetID), "the create stops at the IPAM write")

	ips, err := NewIPAMWithKV(realKV).AllocatedIPs(context.Background(), subnetID)
	require.NoError(t, err)
	var owned int
	for _, e := range ips {
		if e.OwnerID == ackedID {
			owned++
		}
	}
	assert.Equal(t, 1, owned, "one committed allocation for the acknowledged ID")
}

// Legacy AllocateIP reopens and reruns after a lost write reply; the
// acknowledged path's allocateIPOnce returns the uncertain write instead.
func TestIPAM_AllocateIPOnceDoesNotReplayLostWrite(t *testing.T) {
	t.Parallel()
	js := ipamTestJS(t)
	direct, err := NewIPAM(t.Context(), js)
	require.NoError(t, err)
	realKV, err := direct.store.KV(t.Context())
	require.NoError(t, err)

	run := func(subnetID string, alloc func(*IPAM) (string, error)) (int32, int, error) {
		lossy := &committedLostReplyKV{KeyValue: realKV}
		ipam, err := NewIPAM(t.Context(), ipamLeaderJS{JetStream: js, kv: lossy})
		require.NoError(t, err)
		_, allocErr := alloc(ipam)
		ips, err := direct.AllocatedIPs(t.Context(), subnetID)
		require.NoError(t, err)
		return lossy.writes.Load(), len(ips), allocErr
	}

	legacySubnet, onceSubnet := "subnet-"+t.Name()+"-legacy", "subnet-"+t.Name()+"-once"
	writes, entries, _ := run(legacySubnet, func(m *IPAM) (string, error) {
		return m.AllocateIP(t.Context(), legacySubnet, "10.9.0.0/24", PurposeENIPrimary, "eni-legacy")
	})
	assert.EqualValues(t, 2, writes, "legacy reopens and reruns the committed write")
	assert.Equal(t, 2, entries)

	writes, entries, err = run(onceSubnet, func(m *IPAM) (string, error) {
		return m.allocateIPOnce(t.Context(), onceSubnet, "10.9.1.0/24", PurposeENIPrimary, "eni-once")
	})
	require.ErrorIs(t, err, jetstream.ErrNoStreamResponse)
	assert.NotErrorIs(t, err, ErrSubnetExhausted)
	assert.EqualValues(t, 1, writes, "no reopen or replay after the write")
	assert.Equal(t, 1, entries)
}
