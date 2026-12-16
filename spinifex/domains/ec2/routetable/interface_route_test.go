package routetable

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testENI    = "eni-0123456789abcdef0"
	otherENI   = "eni-0fedcba9876543210"
	foreignENI = "eni-0aaaaaaaaaaaaaaa1"
	testInst   = "i-0123456789abcdef0"
)

// countingENIs reads through the real interface store and counts each read.
type countingENIs struct {
	inner InterfaceLookup
	mu    sync.Mutex
	reads map[string]int
}

var _ InterfaceLookup = (*countingENIs)(nil)

func (c *countingENIs) Interface(ctx context.Context, accountID, id string) (*ec2vpc.ENIRecord, error) {
	c.mu.Lock()
	c.reads[id]++
	c.mu.Unlock()
	return c.inner.Interface(ctx, accountID, id)
}

func (c *countingENIs) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads = map[string]int{}
}

func (c *countingENIs) count(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads[id]
}

// fakeInstances answers from a fixed set of stopped instances and counts reads.
type fakeInstances struct {
	mu      sync.Mutex
	stopped map[string]bool
	reads   map[string]int
}

var _ InstanceStateLookup = (*fakeInstances)(nil)

func (f *fakeInstances) InstanceStopped(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads[id]++
	return f.stopped[id], nil
}

type eniFixture struct {
	svc   *RouteTableServiceImpl
	enis  *countingENIs
	insts *fakeInstances
	admit *fakeAdmission
	rtbID string
}

func eniService(t *testing.T) *eniFixture {
	t.Helper()
	svc := setupTestService(t)
	f := &eniFixture{
		svc:   svc,
		enis:  &countingENIs{inner: svc.enis, reads: map[string]int{}},
		insts: &fakeInstances{stopped: map[string]bool{}, reads: map[string]int{}},
		admit: &fakeAdmission{ok: true},
	}
	svc.enis = f.enis
	svc.SetInterfaceRoutes(f.insts, f.admit.admit)
	f.putENI(t, ec2vpc.ENIRecord{NetworkInterfaceId: testENI, VpcId: "vpc-test1", SubnetId: "subnet-test1"})
	f.putENI(t, ec2vpc.ENIRecord{NetworkInterfaceId: otherENI, VpcId: "vpc-test1", SubnetId: "subnet-test1"})
	f.putENI(t, ec2vpc.ENIRecord{NetworkInterfaceId: foreignENI, VpcId: "vpc-other", SubnetId: "subnet-other"})
	f.rtbID = createTestRtb(t, svc)
	return f
}

func (f *eniFixture) putENI(t *testing.T, rec ec2vpc.ENIRecord) {
	t.Helper()
	js := testutil.NewJetStream(t, f.svc.natsConn)
	kv, err := js.KeyValue(t.Context(), ec2vpc.KVBucketENIs)
	require.NoError(t, err)
	data, err := json.Marshal(rec)
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), kvstore.AccountKey(testAccountID, rec.NetworkInterfaceId), data)
	require.NoError(t, err)
}

func (f *eniFixture) deleteENI(t *testing.T, id string) {
	t.Helper()
	js := testutil.NewJetStream(t, f.svc.natsConn)
	kv, err := js.KeyValue(t.Context(), ec2vpc.KVBucketENIs)
	require.NoError(t, err)
	require.NoError(t, kv.Delete(t.Context(), kvstore.AccountKey(testAccountID, id)))
}

func createENIRoute(svc *RouteTableServiceImpl, rtbID, dest, eniID string) error {
	_, err := svc.CreateRoute(context.Background(), &ec2.CreateRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String(dest), NetworkInterfaceId: aws.String(eniID),
	}, testAccountID)
	return err
}

func TestCreateRoute_InterfaceRefusedBelowLevel(t *testing.T) {
	t.Parallel()
	plain := setupTestService(t)
	rtbID := createTestRtb(t, plain)
	testutil.RequireAWSCode(t, createENIRoute(plain, rtbID, "0.0.0.0/0", testENI), awserrors.ErrorInvalidParameterValue)
	assert.Len(t, storedRoutes(t, plain, rtbID), 1, "only the local route")

	f := eniService(t)
	f.admit.ok = false
	testutil.RequireAWSCode(t, createENIRoute(f.svc, f.rtbID, "0.0.0.0/0", testENI), awserrors.ErrorInvalidParameterValue)
	assert.Len(t, storedRoutes(t, f.svc, f.rtbID), 1)
	assert.Equal(t, int32(1), f.admit.dones.Load())
	assert.Zero(t, f.enis.count(testENI), "below the level the interface is not read")

	f.admit.err = errors.New("level store unavailable")
	testutil.RequireAWSCode(t, createENIRoute(f.svc, f.rtbID, "0.0.0.0/0", testENI), awserrors.ErrorServerInternal)
	assert.Len(t, storedRoutes(t, f.svc, f.rtbID), 1)

	f.admit.ok, f.admit.err = false, nil
	require.NoError(t, createIGWRoute(f.svc, f.rtbID, "0.0.0.0/0"))
	_, err := f.svc.ReplaceRoute(t.Context(), &ec2.ReplaceRouteInput{
		RouteTableId: aws.String(f.rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"), NetworkInterfaceId: aws.String(testENI),
	}, testAccountID)
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValue)
	assert.Equal(t, "igw-test1", storedRoute(t, f.svc, f.rtbID, "0.0.0.0/0").GatewayId)
	assert.Equal(t, f.admit.calls.Load(), f.admit.dones.Load(), "every admission is released once")
}

func TestCreateRoute_InterfaceTarget(t *testing.T) {
	t.Parallel()
	f := eniService(t)
	svc, rtbID := f.svc, f.rtbID

	const unknown = "eni-0bbbbbbbbbbbbbbbb"
	testutil.RequireAWSError(t, createENIRoute(svc, rtbID, "0.0.0.0/0", unknown),
		awserrors.ErrorInvalidNetworkInterfaceIDNotFound, "The networkInterface ID '"+unknown+"' does not exist")
	testutil.RequireAWSError(t, createENIRoute(svc, rtbID, "0.0.0.0/0", "eni-zzz"),
		awserrors.ErrorInvalidNetworkInterfaceIDNotFound, "The networkInterface ID 'eni-zzz' does not exist")
	testutil.RequireAWSError(t, createENIRoute(svc, rtbID, "0.0.0.0/0", foreignENI), awserrors.ErrorInvalidParameterValue,
		"route table "+rtbID+" and interface interface-0aaaaaaaaaaaaaaa1 belong to different networks")
	assert.Len(t, storedRoutes(t, svc, rtbID), 1)

	require.NoError(t, createENIRoute(svc, rtbID, "0.0.0.0/0", testENI))
	r := storedRoute(t, svc, rtbID, "0.0.0.0/0")
	assert.Equal(t, testENI, r.NetworkInterfaceId)
	assert.Equal(t, ec2.RouteOriginCreateRoute, r.Origin)
	assert.Empty(t, r.GatewayId)
	assert.Empty(t, r.State, "the state is derived when described")

	require.NoError(t, createENIRoute(svc, rtbID, "0.0.0.0/0", testENI), "a repeated route to the same interface succeeds")
	testutil.RequireAWSError(t, createENIRoute(svc, rtbID, "0.0.0.0/0", otherENI),
		awserrors.ErrorRouteAlreadyExists, "The route identified by 0.0.0.0/0 already exists.")
	assert.Len(t, storedRoutes(t, svc, rtbID), 2)
	assert.Equal(t, f.admit.calls.Load(), f.admit.dones.Load(), "every admission is released once")
}

// Inside the VPC an interface route must equal a subnet's CIDR; the VPC CIDR
// is the local route. A gateway route keeps its own refusal.
func TestCreateRoute_InterfaceDestinationInsideTheVPC(t *testing.T) {
	t.Parallel()
	f := eniService(t)
	svc, rtbID := f.svc, f.rtbID

	// A corrupt subnet record is no subnet, and another account's subnet with
	// this VPC's ID and CIDR does not count.
	_, err := svc.subnetKV.Put(t.Context(), testAccountID+".subnet-corrupt", []byte("{"))
	require.NoError(t, err)
	foreign, err := json.Marshal(ec2vpc.SubnetRecord{SubnetId: "subnet-foreign", VpcId: "vpc-test1", CidrBlock: "10.0.200.0/24"})
	require.NoError(t, err)
	_, err = svc.subnetKV.Put(t.Context(), "000000000099.subnet-foreign", foreign)
	require.NoError(t, err)

	require.NoError(t, createENIRoute(svc, rtbID, "10.0.11.0/24", testENI))
	assert.Equal(t, testENI, storedRoute(t, svc, rtbID, "10.0.11.0/24").NetworkInterfaceId)

	const noSubnet = "Route destination doesn't match any subnet CIDR blocks."
	testutil.RequireAWSError(t, createENIRoute(svc, rtbID, "10.0.1.0/25", testENI), awserrors.ErrorInvalidParameterValue, noSubnet)
	testutil.RequireAWSError(t, createENIRoute(svc, rtbID, "10.0.200.0/24", testENI), awserrors.ErrorInvalidParameterValue, noSubnet)
	testutil.RequireAWSError(t, createENIRoute(svc, rtbID, "10.0.0.0/16", testENI),
		awserrors.ErrorRouteAlreadyExists, "The route identified by 10.0.0.0/16 already exists.")
	testutil.RequireAWSError(t, createIGWRoute(svc, rtbID, "10.0.1.0/24"), awserrors.ErrorInvalidParameterValue,
		"The destination CIDR block 10.0.1.0/24 is equal to or more specific than one of this VPC's CIDR blocks. This route can target only an interface or an instance.")
	assert.Len(t, storedRoutes(t, svc, rtbID), 2)

	_, err = svc.CreateRoute(t.Context(), &ec2.CreateRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"), InstanceId: aws.String(testInst),
	}, testAccountID)
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValue)
}

func TestReplaceRoute_ToAndFromInterface(t *testing.T) {
	t.Parallel()
	f := eniService(t)
	svc, rtbID := f.svc, f.rtbID
	require.NoError(t, createIGWRoute(svc, rtbID, "0.0.0.0/0"))

	replace := func(in *ec2.ReplaceRouteInput) error {
		in.RouteTableId, in.DestinationCidrBlock = aws.String(rtbID), aws.String("0.0.0.0/0")
		_, err := svc.ReplaceRoute(t.Context(), in, testAccountID)
		return err
	}
	testutil.RequireAWSCode(t, replace(&ec2.ReplaceRouteInput{NetworkInterfaceId: aws.String(foreignENI)}), awserrors.ErrorInvalidParameterValue)
	require.NoError(t, replace(&ec2.ReplaceRouteInput{NetworkInterfaceId: aws.String(testENI)}))
	r := storedRoute(t, svc, rtbID, "0.0.0.0/0")
	assert.Equal(t, testENI, r.NetworkInterfaceId)
	assert.Empty(t, r.GatewayId)
	assert.Empty(t, r.State)

	require.NoError(t, replace(&ec2.ReplaceRouteInput{GatewayId: aws.String("igw-test1")}))
	r = storedRoute(t, svc, rtbID, "0.0.0.0/0")
	assert.Empty(t, r.NetworkInterfaceId)
	assert.Equal(t, "igw-test1", r.GatewayId)
}

// An interface route at a subnet CIDR keeps its target: a gateway or Transit
// Gateway target there is refused as CreateRoute refuses it.
func TestReplaceRoute_SubnetCIDRInterfaceRouteKeepsItsTarget(t *testing.T) {
	t.Parallel()
	f := eniService(t)
	svc, rtbID := f.svc, f.rtbID
	svc.SetTransitGatewayLookup(&fakeTGWs{routable: map[string]bool{testTGW + "/vpc-test1": true}}, (&fakeAdmission{ok: true}).admit)
	require.NoError(t, createENIRoute(svc, rtbID, "10.0.11.0/24", testENI))

	const inside = "The destination CIDR block 10.0.11.0/24 is equal to or more specific than one of this VPC's CIDR blocks. This route can target only an interface or an instance."
	for _, in := range []*ec2.ReplaceRouteInput{{GatewayId: aws.String("igw-test1")}, {TransitGatewayId: aws.String(testTGW)}} {
		in.RouteTableId, in.DestinationCidrBlock = aws.String(rtbID), aws.String("10.0.11.0/24")
		_, err := svc.ReplaceRoute(t.Context(), in, testAccountID)
		testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterValue, inside)
	}
	r := storedRoute(t, svc, rtbID, "10.0.11.0/24")
	assert.Equal(t, testENI, r.NetworkInterfaceId)
	assert.Empty(t, r.GatewayId)
	assert.Empty(t, r.TransitGatewayId)

	_, err := svc.ReplaceRoute(t.Context(), &ec2.ReplaceRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("10.0.11.0/24"), NetworkInterfaceId: aws.String(otherENI),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, otherENI, storedRoute(t, svc, rtbID, "10.0.11.0/24").NetworkInterfaceId)
}

// The state follows the appliance: blackhole while the interface is detached,
// active while its instance runs, blackhole while it is stopped or once the
// interface is gone. The instance shows while attached, also when stopped.
func TestDescribeRouteTables_InterfaceRouteState(t *testing.T) {
	t.Parallel()
	f := eniService(t)
	svc, rtbID := f.svc, f.rtbID
	require.NoError(t, createENIRoute(svc, rtbID, "0.0.0.0/0", testENI))

	r := describedRoute(t, svc, rtbID, "0.0.0.0/0")
	assert.Equal(t, testENI, aws.StringValue(r.NetworkInterfaceId))
	assert.Equal(t, ec2.RouteOriginCreateRoute, aws.StringValue(r.Origin))
	assert.Equal(t, ec2.RouteStateBlackhole, aws.StringValue(r.State), "detached")
	assert.Nil(t, r.InstanceId)

	f.putENI(t, ec2vpc.ENIRecord{NetworkInterfaceId: testENI, VpcId: "vpc-test1", SubnetId: "subnet-test1", InstanceId: testInst, Status: "in-use"})
	r = describedRoute(t, svc, rtbID, "0.0.0.0/0")
	assert.Equal(t, ec2.RouteStateActive, aws.StringValue(r.State), "running")
	assert.Equal(t, testInst, aws.StringValue(r.InstanceId))
	assert.Equal(t, testAccountID, aws.StringValue(r.InstanceOwnerId))

	f.insts.stopped[testInst] = true
	r = describedRoute(t, svc, rtbID, "0.0.0.0/0")
	assert.Equal(t, ec2.RouteStateBlackhole, aws.StringValue(r.State), "stopped")
	assert.Equal(t, testInst, aws.StringValue(r.InstanceId))

	f.insts.stopped[testInst] = false
	f.putENI(t, ec2vpc.ENIRecord{NetworkInterfaceId: testENI, VpcId: "vpc-test1", SubnetId: "subnet-test1", InstanceId: testInst, InstanceOwnerId: "210987654321"})
	assert.Equal(t, "210987654321", aws.StringValue(describedRoute(t, svc, rtbID, "0.0.0.0/0").InstanceOwnerId))

	f.deleteENI(t, testENI)
	r = describedRoute(t, svc, rtbID, "0.0.0.0/0")
	assert.Equal(t, ec2.RouteStateBlackhole, aws.StringValue(r.State), "deleted")
	assert.Nil(t, r.InstanceId)
}

// Routes in many tables to one appliance read its interface and instance once.
func TestDescribeRouteTables_InterfaceLookupsAreCoalesced(t *testing.T) {
	t.Parallel()
	f := eniService(t)
	f.putENI(t, ec2vpc.ENIRecord{NetworkInterfaceId: testENI, VpcId: "vpc-test1", InstanceId: testInst})
	require.NoError(t, createENIRoute(f.svc, f.rtbID, "0.0.0.0/0", testENI))
	require.NoError(t, createENIRoute(f.svc, f.rtbID, "10.0.11.0/24", testENI))
	second := createTestRtb(t, f.svc)
	require.NoError(t, createENIRoute(f.svc, second, "0.0.0.0/0", testENI))

	f.enis.reset()
	_, err := f.svc.DescribeRouteTables(t.Context(), &ec2.DescribeRouteTablesInput{}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, 1, f.enis.count(testENI))
	assert.Equal(t, 1, f.insts.reads[testInst])
}

// A page reads the appliances of its own tables only.
func TestDescribeRouteTables_PageReadsOnlyItsAppliances(t *testing.T) {
	t.Parallel()
	f := eniService(t)
	byTable := map[string]string{}
	for i := range 6 {
		rtbID := f.rtbID
		if i > 0 {
			rtbID = createTestRtb(t, f.svc)
		}
		eni := "eni-0000000000000000" + string(rune('a'+i))
		f.putENI(t, ec2vpc.ENIRecord{NetworkInterfaceId: eni, VpcId: "vpc-test1"})
		require.NoError(t, createENIRoute(f.svc, rtbID, "0.0.0.0/0", eni))
		byTable[rtbID] = eni
	}

	f.enis.reset()
	out, err := f.svc.DescribeRouteTables(t.Context(), &ec2.DescribeRouteTablesInput{MaxResults: aws.Int64(5)}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.RouteTables, 5)
	require.NotNil(t, out.NextToken)
	onPage := map[string]bool{}
	for _, rt := range out.RouteTables {
		onPage[aws.StringValue(rt.RouteTableId)] = true
	}
	for rtbID, eni := range byTable {
		want := 0
		if onPage[rtbID] {
			want = 1
		}
		assert.Equal(t, want, f.enis.count(eni), rtbID)
	}
}

// With route.state, the other filters run first: a table in another VPC is
// never asked for its appliance's state.
func TestDescribeRouteTables_StateFilterReadsOnlyMatchingTables(t *testing.T) {
	t.Parallel()
	f := eniService(t)
	_, err := f.svc.vpcKV.Put(t.Context(), kvstore.AccountKey(testAccountID, "vpc-other"),
		[]byte(`{"vpc_id":"vpc-other","cidr_block":"10.9.0.0/16","state":"available"}`))
	require.NoError(t, err)
	out, err := f.svc.CreateRouteTable(t.Context(), &ec2.CreateRouteTableInput{VpcId: aws.String("vpc-other")}, testAccountID)
	require.NoError(t, err)
	foreignRtb := aws.StringValue(out.RouteTable.RouteTableId)
	require.NoError(t, createENIRoute(f.svc, foreignRtb, "0.0.0.0/0", foreignENI))

	f.putENI(t, ec2vpc.ENIRecord{NetworkInterfaceId: otherENI, VpcId: "vpc-test1", InstanceId: testInst})
	require.NoError(t, createENIRoute(f.svc, f.rtbID, "0.0.0.0/0", testENI))
	active := createTestRtb(t, f.svc)
	require.NoError(t, createENIRoute(f.svc, active, "0.0.0.0/0", otherENI))

	f.enis.reset()
	got, err := f.svc.DescribeRouteTables(t.Context(), &ec2.DescribeRouteTablesInput{Filters: []*ec2.Filter{
		{Name: aws.String("vpc-id"), Values: aws.StringSlice([]string{"vpc-test1"})},
		{Name: aws.String("route.state"), Values: aws.StringSlice([]string{"blackhole"})},
	}}, testAccountID)
	require.NoError(t, err)
	require.Len(t, got.RouteTables, 1)
	assert.Equal(t, f.rtbID, aws.StringValue(got.RouteTables[0].RouteTableId))
	assert.Zero(t, f.enis.count(foreignENI), "another VPC's appliance is not read")
	assert.Equal(t, 1, f.enis.count(testENI))
}

// An interface route never moves a subnet's drop gate, so creating and
// deleting one publishes no gate event.
func TestCreateRoute_InterfaceRoutePublishesNoGate(t *testing.T) {
	t.Parallel()
	f := eniService(t)
	_, err := f.svc.AssociateRouteTable(t.Context(), &ec2.AssociateRouteTableInput{
		RouteTableId: aws.String(f.rtbID), SubnetId: aws.String("subnet-priv1"),
	}, testAccountID)
	require.NoError(t, err)
	sub, err := f.svc.natsConn.SubscribeSync("vpc.>")
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	require.NoError(t, createENIRoute(f.svc, f.rtbID, "0.0.0.0/0", testENI))
	_, err = f.svc.DeleteRoute(t.Context(), &ec2.DeleteRouteInput{
		RouteTableId: aws.String(f.rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"),
	}, testAccountID)
	require.NoError(t, err)
	assertNoEvents(t, f.svc, sub, "an interface route must not publish gate events")
}

func TestCountInterfaceRoutes_AndAnOlderWriterDropsThem(t *testing.T) {
	t.Parallel()
	f := eniService(t)
	js := testutil.NewJetStream(t, f.svc.natsConn)
	require.NoError(t, createENIRoute(f.svc, f.rtbID, "0.0.0.0/0", testENI))
	require.NoError(t, createENIRoute(f.svc, f.rtbID, "10.0.11.0/24", otherENI))
	require.NoError(t, createIGWRoute(f.svc, f.rtbID, "192.0.2.0/24"))
	n, err := CountInterfaceRoutes(t.Context(), js)
	require.NoError(t, err)
	require.Equal(t, 2, n)

	key := kvstore.AccountKey(testAccountID, f.rtbID)
	entry, err := f.svc.rtbKV.Get(t.Context(), key)
	require.NoError(t, err)
	var older olderRouteTable
	require.NoError(t, json.Unmarshal(entry.Value(), &older))
	data, err := json.Marshal(older)
	require.NoError(t, err)
	_, err = f.svc.rtbKV.Update(t.Context(), key, data, entry.Revision())
	require.NoError(t, err)

	assert.Empty(t, storedRoute(t, f.svc, f.rtbID, "0.0.0.0/0").NetworkInterfaceId)
	n, err = CountInterfaceRoutes(t.Context(), js)
	require.NoError(t, err)
	assert.Zero(t, n)
}
