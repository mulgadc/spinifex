package elbv2

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	ec2eip "github.com/mulgadc/spinifex/spinifex/domains/ec2/eip"
	ec2igw "github.com/mulgadc/spinifex/spinifex/domains/ec2/igw"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/natgw"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const publicTestPool = "nlb-public-pool"

// publicEnv adds the services an internet-facing OVN load balancer uses: a
// static external pool, the EIP service, the internet gateway and NAT gateways.
type publicEnv struct {
	*deleteEnv

	ipam *ec2vpc.ExternalIPAM
	eips *ec2eip.EIPServiceImpl
	igws *ec2igw.IGWServiceImpl
	nats *natgw.NatGatewayServiceImpl
}

func newPublicEnv(t *testing.T) *publicEnv {
	t.Helper()
	e := &publicEnv{deleteEnv: newDeleteEnv(t)}
	ctx := t.Context()
	js, err := jetstream.New(e.svc.nc)
	require.NoError(t, err)
	e.ipam, err = ec2vpc.NewExternalIPAM(ctx, js, []external.ExternalPoolConfig{{
		Name: publicTestPool, RangeStart: "198.51.100.10", RangeEnd: "198.51.100.20", Gateway: "198.51.100.1", PrefixLen: 24,
	}})
	require.NoError(t, err)
	e.eips, err = ec2eip.NewEIPServiceImpl(ctx, e.svc.nc, e.ipam, e.vpcSvc, "us-east-1")
	require.NoError(t, err)
	e.igws, err = ec2igw.NewIGWServiceImplWithNATS(ctx, nil, e.svc.nc)
	require.NoError(t, err)
	e.nats, err = natgw.NewNatGatewayServiceImplWithNATS(ctx, e.svc.nc)
	require.NoError(t, err)
	e.svc.SetPublicAddressSources(e.igws, e.eips, e.ipam)
	return e
}

func (e *publicEnv) attachIGW(t *testing.T) {
	t.Helper()
	gw, err := e.igws.CreateInternetGateway(t.Context(), &ec2.CreateInternetGatewayInput{}, testAccountID)
	require.NoError(t, err)
	_, err = e.igws.AttachInternetGateway(t.Context(), &ec2.AttachInternetGatewayInput{
		InternetGatewayId: gw.InternetGateway.InternetGatewayId, VpcId: aws.String(e.vpcID),
	}, testAccountID)
	require.NoError(t, err)
}

func (e *publicEnv) allocate(t *testing.T) (allocID, ip string) {
	t.Helper()
	out, err := e.eips.AllocateAddress(t.Context(), &ec2.AllocateAddressInput{}, testAccountID)
	require.NoError(t, err)
	return aws.StringValue(out.AllocationId), aws.StringValue(out.PublicIp)
}

func (e *publicEnv) address(t *testing.T, allocID string) *ec2.Address {
	t.Helper()
	out, err := e.eips.DescribeAddresses(t.Context(), &ec2.DescribeAddressesInput{AllocationIds: aws.StringSlice([]string{allocID})}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Addresses, 1)
	return out.Addresses[0]
}

func (e *publicEnv) poolAddress(t *testing.T, lbID, subnetID string) string {
	t.Helper()
	ip, _, err := e.ipam.LookupOwnedIP(t.Context(), publicTestPool, ec2vpc.PurposeNLBPublic, nlbPublicToken(lbID, subnetID))
	require.NoError(t, err)
	return ip
}

func publicInput(name string, mappings ...*elbv2.SubnetMapping) *elbv2.CreateLoadBalancerInput {
	in := ovnMappingInput(name, mappings...)
	in.Scheme = aws.String(SchemeInternetFacing)
	return in
}

func (e *publicEnv) createNLB(name, allocID string) (*elbv2.CreateLoadBalancerOutput, error) {
	m := &elbv2.SubnetMapping{SubnetId: aws.String(e.subnetA)}
	if allocID != "" {
		m.AllocationId = aws.String(allocID)
	}
	return e.svc.CreateLoadBalancer(context.Background(), publicInput(name, m), testAccountID)
}

func (e *publicEnv) createNAT(allocID string) (*ec2.CreateNatGatewayOutput, error) {
	return e.nats.CreateNatGateway(context.Background(), &ec2.CreateNatGatewayInput{
		SubnetId: aws.String(e.subnetA), AllocationId: aws.String(allocID),
	}, testAccountID)
}

func (e *publicEnv) natCount(t *testing.T) int {
	t.Helper()
	out, err := e.nats.DescribeNatGateways(t.Context(), &ec2.DescribeNatGatewaysInput{}, testAccountID)
	require.NoError(t, err)
	return len(out.NatGateways)
}

func (e *publicEnv) lbCount(t *testing.T) int {
	t.Helper()
	out, err := e.svc.DescribeLoadBalancers(t.Context(), &elbv2.DescribeLoadBalancersInput{}, testAccountID)
	require.NoError(t, err)
	return len(out.LoadBalancers)
}

func requireAuthFailure(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorAuthFailure, awserrors.ValidErrorCodeFromError(err))
}

// Verifies: ADR-0020:S8
// An address a load balancer holds cannot be associated elsewhere, disassociated or released until the load balancer gives it back.
func TestADR0020S8_HeldEIPRefusesAssociateAndRelease(t *testing.T) {
	t.Parallel()
	e := newPublicEnv(t)
	ctx := t.Context()
	e.attachIGW(t)
	allocID, ip := e.allocate(t)

	out, err := e.createNLB("held-eip", allocID)
	require.NoError(t, err)
	lbArn := aws.StringValue(out.LoadBalancers[0].LoadBalancerArn)
	held := e.address(t, allocID)
	require.NotEmpty(t, aws.StringValue(held.AssociationId))

	_, err = e.eips.AssociateAddress(ctx, &ec2.AssociateAddressInput{
		AllocationId: aws.String(allocID), NetworkInterfaceId: aws.String("eni-elsewhere"), AllowReassociation: aws.Bool(true),
	}, testAccountID)
	requireAuthFailure(t, err)
	_, err = e.eips.DisassociateAddress(ctx, &ec2.DisassociateAddressInput{AssociationId: held.AssociationId}, testAccountID)
	requireAuthFailure(t, err)
	_, err = e.eips.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: aws.String(allocID)}, testAccountID)
	requireAuthFailure(t, err)
	after := e.address(t, allocID)
	assert.Equal(t, aws.StringValue(held.AssociationId), aws.StringValue(after.AssociationId), "a refusal changes nothing")
	assert.Equal(t, ip, aws.StringValue(after.PublicIp))

	require.NoError(t, e.eips.ReleaseLoadBalancerHold(ctx, testAccountID, allocID, lbArn))
	assert.Empty(t, aws.StringValue(e.address(t, allocID).AssociationId))
	_, err = e.eips.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: aws.String(allocID)}, testAccountID)
	require.NoError(t, err, "an address the load balancer gave back is the customer's to release")
}

// Verifies: ADR-0020:S8
// One allocation is never both a load balancer's public address and a NAT gateway's external address, whichever create comes first.
func TestADR0020S8_PublicVIPIsNeverANATExternalIP(t *testing.T) {
	t.Parallel()
	t.Run("load balancer first", func(t *testing.T) {
		t.Parallel()
		e := newPublicEnv(t)
		e.attachIGW(t)
		allocID, _ := e.allocate(t)
		_, err := e.createNLB("lb-first", allocID)
		require.NoError(t, err)
		held := aws.StringValue(e.address(t, allocID).AssociationId)

		_, err = e.createNAT(allocID)
		require.Error(t, err)
		assert.Equal(t, awserrors.ErrorResourceAlreadyAssociated, awserrors.ValidErrorCodeFromError(err))
		assert.Equal(t, 0, e.natCount(t), "the refused gateway stores nothing")
		assert.Equal(t, held, aws.StringValue(e.address(t, allocID).AssociationId), "the load balancer keeps the address")
	})
	t.Run("NAT gateway first", func(t *testing.T) {
		t.Parallel()
		e := newPublicEnv(t)
		e.attachIGW(t)
		allocID, _ := e.allocate(t)
		_, err := e.createNAT(allocID)
		require.NoError(t, err)

		_, err = e.createNLB("nat-first", allocID)
		code, status := awsErrCode(t, err)
		assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
		assert.Equal(t, 400, status)
		assert.Equal(t, 0, e.lbCount(t), "the refused load balancer stores nothing")
		rec, err := e.svc.store.GetLoadBalancerByName(t.Context(), "nat-first", testAccountID)
		require.NoError(t, err)
		assert.Nil(t, rec)
		_, err = e.createNLB("nat-first", "")
		require.NoError(t, err, "the refused create gave its name back")
	})
}

// With no internet gateway attached, AWS refuses an internet-facing load
// balancer with InvalidSubnet and the create stores and holds nothing.
func TestCreateLoadBalancer_InternetFacingNeedsAnInternetGateway(t *testing.T) {
	t.Parallel()
	e := newPublicEnv(t)
	allocID, _ := e.allocate(t)

	for _, alloc := range []string{"", allocID} {
		_, err := e.createNLB("no-igw", alloc)
		code, status := awsErrCode(t, err)
		assert.Equal(t, awserrors.ErrorInvalidSubnet, code)
		assert.Equal(t, 400, status)
		assert.Contains(t, err.Error(), "has no internet gateway")
	}
	assert.Equal(t, 0, e.lbCount(t))
	assert.Empty(t, aws.StringValue(e.address(t, allocID).AssociationId))
	assert.Empty(t, e.launcher.launchCalls, "the refusal does not fall back to a VM")
}

func TestCreateLoadBalancer_InternalRefusesAnElasticIP(t *testing.T) {
	t.Parallel()
	e := newPublicEnv(t)
	allocID, _ := e.allocate(t)
	in := ovnMappingInput("internal-eip", &elbv2.SubnetMapping{SubnetId: aws.String(e.subnetA), AllocationId: aws.String(allocID)})

	_, err := e.svc.CreateLoadBalancer(t.Context(), in, testAccountID)
	code, _ := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	assert.Empty(t, aws.StringValue(e.address(t, allocID).AssociationId))
}

func TestCreateLoadBalancer_UnknownAllocationIsNotFound(t *testing.T) {
	t.Parallel()
	e := newPublicEnv(t)
	e.attachIGW(t)

	_, err := e.createNLB("no-alloc", "eipalloc-0123456789abcdef0")
	code, status := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2AllocationIdNotFound, code)
	assert.Equal(t, 400, status)
	assert.Equal(t, 0, e.lbCount(t))
}

// Verifies: ADR-0020:S8
// Each mapping takes its own Elastic IP: one allocation named on two mappings
// is refused before any hold, and nothing is stored.
func TestCreateLoadBalancer_RepeatedAllocationIsRefusedBeforeAnyHold(t *testing.T) {
	t.Parallel()
	e := newPublicEnv(t)
	e.attachIGW(t)
	allocID, _ := e.allocate(t)
	subnetB := e.subnet(t, "10.0.9.0/24", "us-east-1b")

	_, err := e.svc.CreateLoadBalancer(t.Context(), publicInput("repeat-eip",
		&elbv2.SubnetMapping{SubnetId: aws.String(e.subnetA), AllocationId: aws.String(allocID)},
		&elbv2.SubnetMapping{SubnetId: aws.String(subnetB), AllocationId: aws.String(allocID)},
	), testAccountID)
	code, status := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorELBv2InvalidConfigurationRequest, code)
	assert.Equal(t, 400, status)
	assert.Equal(t, 0, e.lbCount(t))
	assert.Empty(t, aws.StringValue(e.address(t, allocID).AssociationId), "no hold is taken")
}

// An internet-facing mapping with no Elastic IP owns a pool address by token.
// The create and every later pass take the same one, and the pass puts it in
// the intent and in the described address.
func TestCreateLoadBalancer_InternetFacingOwnsOnePoolAddress(t *testing.T) {
	t.Parallel()
	e := newPublicEnv(t)
	e.attachIGW(t)

	out, err := e.createNLB("pool-public", "")
	require.NoError(t, err)
	rec := e.record(t, out.LoadBalancers[0])
	assert.Equal(t, RealizationOVN, rec.Realization)
	assert.Equal(t, PublicAddress{Pool: publicTestPool}, rec.PublicAddresses[e.subnetA])
	assert.Empty(t, e.launcher.launchCalls)
	ip := e.poolAddress(t, rec.LoadBalancerID, e.subnetA)
	require.NotEmpty(t, ip)

	e.pass(t)
	e.pass(t)
	assert.Equal(t, ip, e.poolAddress(t, rec.LoadBalancerID, e.subnetA), "a pass takes no second address")
	in, ok := e.intent(t, rec.LoadBalancerID)
	require.True(t, ok)
	require.Len(t, in.Mappings, 1)
	assert.Equal(t, ip, in.Mappings[0].PublicVIP)
	assert.Equal(t, nlbPublicToken(rec.LoadBalancerID, e.subnetA), in.Mappings[0].PublicOwner, "the pool token owns the address")
	assert.NotEmpty(t, in.Mappings[0].PrivateVIP)

	desc, err := e.svc.DescribeLoadBalancers(t.Context(), &elbv2.DescribeLoadBalancersInput{
		LoadBalancerArns: aws.StringSlice([]string{rec.LoadBalancerArn}),
	}, testAccountID)
	require.NoError(t, err)
	addrs := desc.LoadBalancers[0].AvailabilityZones[0].LoadBalancerAddresses
	require.Len(t, addrs, 1)
	assert.Equal(t, ip, aws.StringValue(addrs[0].IpAddress))
	assert.Equal(t, in.Mappings[0].PrivateVIP, aws.StringValue(addrs[0].PrivateIPv4Address))
	assert.Nil(t, addrs[0].AllocationId)

	pool, err := e.ipam.GetPoolRecord(publicTestPool)
	require.NoError(t, err)
	owned := 0
	for _, alloc := range pool.Allocated {
		if alloc.Purpose == ec2vpc.PurposeNLBPublic {
			owned++
		}
	}
	assert.Equal(t, 1, owned, "one address for one mapping")
}

func TestCreateLoadBalancer_ElasticIPIsDescribedWithItsAllocation(t *testing.T) {
	t.Parallel()
	e := newPublicEnv(t)
	e.attachIGW(t)
	allocID, ip := e.allocate(t)

	out, err := e.createNLB("eip-public", allocID)
	require.NoError(t, err)
	addrs := out.LoadBalancers[0].AvailabilityZones[0].LoadBalancerAddresses
	require.Len(t, addrs, 1)
	assert.Equal(t, ip, aws.StringValue(addrs[0].IpAddress))
	assert.Equal(t, allocID, aws.StringValue(addrs[0].AllocationId))

	rec := e.record(t, out.LoadBalancers[0])
	e.pass(t)
	in, ok := e.intent(t, rec.LoadBalancerID)
	require.True(t, ok)
	assert.Equal(t, ip, in.Mappings[0].PublicVIP)
	assert.Equal(t, allocID, in.Mappings[0].PublicOwner, "the allocation owns the address")
	assert.Empty(t, e.poolAddress(t, rec.LoadBalancerID, e.subnetA), "an Elastic IP mapping takes no pool address")

	again, err := e.createNLB("eip-public", allocID)
	require.NoError(t, err, "a repeated create returns the same load balancer")
	assert.Equal(t, rec.LoadBalancerArn, aws.StringValue(again.LoadBalancers[0].LoadBalancerArn))
}

// The public addresses go back only after vpcd records absence: the pool
// address returns to the pool and the Elastic IP returns to allocated.
func TestNLBDelete_PublicAddressesAreReleasedAfterAbsence(t *testing.T) {
	t.Parallel()
	e := newPublicEnv(t)
	ctx := t.Context()
	e.attachIGW(t)
	subnetB := e.subnet(t, "10.0.9.0/24", "us-east-1b")
	allocID, eipIP := e.allocate(t)

	out, err := e.svc.CreateLoadBalancer(ctx, publicInput("public-del",
		&elbv2.SubnetMapping{SubnetId: aws.String(e.subnetA)},
		&elbv2.SubnetMapping{SubnetId: aws.String(subnetB), AllocationId: aws.String(allocID)},
	), testAccountID)
	require.NoError(t, err)
	rec := e.record(t, out.LoadBalancers[0])
	e.pass(t)
	poolIP := e.poolAddress(t, rec.LoadBalancerID, e.subnetA)
	require.NotEmpty(t, poolIP)

	e.remove(t, out.LoadBalancers[0])
	e.pass(t)
	del, ok := e.intent(t, rec.LoadBalancerID)
	require.True(t, ok)
	require.True(t, del.Deleting)
	public := map[string]string{}
	for _, m := range del.Mappings {
		public[m.SubnetID] = m.PublicVIP
	}
	assert.Equal(t, map[string]string{e.subnetA: poolIP, subnetB: eipIP}, public, "the deleting intent names the public addresses vpcd must check")
	assert.Equal(t, poolIP, e.poolAddress(t, rec.LoadBalancerID, e.subnetA), "nothing is released before absence")
	assert.NotEmpty(t, aws.StringValue(e.address(t, allocID).AssociationId))

	e.putApplied(t, rec.LoadBalancerID, del.Generation, true)
	e.pass(t)
	assert.Empty(t, e.poolAddress(t, rec.LoadBalancerID, e.subnetA))
	pool, err := e.ipam.GetPoolRecord(publicTestPool)
	require.NoError(t, err)
	assert.NotContains(t, pool.Allocated, poolIP)
	addr := e.address(t, allocID)
	assert.Empty(t, aws.StringValue(addr.AssociationId), "the Elastic IP is allocated again")
	assert.Equal(t, eipIP, aws.StringValue(addr.PublicIp), "the Elastic IP stays with the customer")
	assert.True(t, e.recordGone(t, rec.LoadBalancerID))
}

// A pool that cannot own addresses by token keeps internet-facing load
// balancers on the VM realization.
func TestCreateLoadBalancer_InternetFacingWithoutAnOwnedPoolStaysOnTheVMPath(t *testing.T) {
	t.Parallel()
	e := newPublicEnv(t)
	e.attachIGW(t)
	e.svc.SetPublicAddressSources(e.igws, e.eips, noOwnedPool{e.ipam})

	out, err := e.createNLB("vm-public", "")
	require.NoError(t, err)
	e.svc.WaitLaunches()
	rec := e.record(t, out.LoadBalancers[0])
	assert.Empty(t, rec.Realization)
	assert.Len(t, e.launcher.launchCalls, 1)
}

type noOwnedPool struct{ *ec2vpc.ExternalIPAM }

type indexNotReadyIGWs struct{}

func (indexNotReadyIGWs) AttachedToVPC(context.Context, string, string) (bool, error) {
	return false, fmt.Errorf("wrapped: %w", ec2igw.ErrIndexNotReady)
}

// While the gateway index cannot answer, an internet-facing create is refused
// as retryable before it takes an Elastic IP, a pool address or a record.
func TestCreateLoadBalancer_GatewayIndexNotReadyIsRetryableAndHoldsNothing(t *testing.T) {
	t.Parallel()
	e := newPublicEnv(t)
	e.attachIGW(t)
	allocID, _ := e.allocate(t)
	e.svc.SetPublicAddressSources(indexNotReadyIGWs{}, e.eips, e.ipam)

	_, err := e.createNLB("eip-not-ready", allocID)
	code, status := awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorServiceUnavailable, code)
	assert.Equal(t, 503, status)
	assert.Empty(t, aws.StringValue(e.address(t, allocID).AssociationId), "no hold is taken")

	_, err = e.createNLB("pool-not-ready", "")
	code, _ = awsErrCode(t, err)
	assert.Equal(t, awserrors.ErrorServiceUnavailable, code)
	assert.Equal(t, 0, e.lbCount(t))
	assert.Empty(t, e.launcher.launchCalls, "the create does not fall back to the VM path")
}

func (noOwnedPool) OwnedPool(string, string) (string, bool) { return "", false }
