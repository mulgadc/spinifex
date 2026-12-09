package instance

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"unsafe"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	ec2eip "github.com/mulgadc/spinifex/spinifex/domains/ec2/eip"
	ec2natgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/natgw"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// laggingKV answers the first Get of each key as a replica that has not yet
// applied the write that created the key. Later Gets pass through.
type laggingKV struct {
	jetstream.KeyValue

	mu   sync.Mutex
	seen map[string]bool
}

func (k *laggingKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.mu.Lock()
	first := !k.seen[key]
	k.seen[key] = true
	k.mu.Unlock()
	if first {
		return nil, jetstream.ErrKeyNotFound
	}
	return k.KeyValue.Get(ctx, key)
}

// storedSubnets is the fake VPC family with each created subnet also written to
// the subnet bucket, where the real NAT gateway service reads it.
type storedSubnets struct {
	*fakeSystemVPC

	t  *testing.T
	kv jetstream.KeyValue
}

func (s storedSubnets) CreateSubnet(ctx context.Context, in *ec2.CreateSubnetInput, accountID string) (*ec2.CreateSubnetOutput, error) {
	out, err := s.fakeSystemVPC.CreateSubnet(ctx, in, accountID)
	if err != nil {
		return nil, err
	}
	id := aws.StringValue(out.Subnet.SubnetId)
	_, err = s.kv.Put(ctx, kvstore.AccountKey(accountID, id),
		[]byte(`{"subnet_id":"`+id+`","vpc_id":"`+aws.StringValue(in.VpcId)+`","cidr_block":"`+aws.StringValue(in.CidrBlock)+`","state":"available"}`))
	require.NoError(s.t, err)
	return out, nil
}

// The first CreateDBInstance on a cluster builds the system VPC. It succeeds also
// when the replica that answers the NAT gateway's address read has not yet
// applied the allocation that the same request made.
func TestCreateDBInstance_FirstCreateSucceedsBehindLaggingAddressRead(t *testing.T) {
	h := newCreateHarness(t, testBaseDomain)
	ctx := t.Context()
	js := testutil.NewJetStream(t, h.nc)

	subnetKV := testutil.SeedKV(t, js, ec2vpc.KVBucketSubnets, nil)
	ipam, err := ec2vpc.NewExternalIPAM(ctx, js, []external.ExternalPoolConfig{{
		Name: "wan", RangeStart: "198.51.100.10", RangeEnd: "198.51.100.20", Gateway: "198.51.100.1", PrefixLen: 24,
	}})
	require.NoError(t, err)
	eipSvc, err := ec2eip.NewEIPServiceImpl(ctx, h.nc, ipam, nil, testRegion)
	require.NoError(t, err)
	natSvc, err := ec2natgw.NewNatGatewayServiceImplWithNATS(ctx, h.nc)
	require.NoError(t, err)

	// The address read of the NAT gateway service is not reachable from this
	// package, so the test replaces the bucket handle that the read uses.
	field := reflect.ValueOf(natSvc).Elem().FieldByName("eipKV")
	require.True(t, field.IsValid(), "the NAT gateway service must hold its address bucket in eipKV")
	handle := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
	direct, ok := handle.Interface().(jetstream.KeyValue)
	require.True(t, ok)
	handle.Set(reflect.ValueOf(&laggingKV{KeyValue: direct, seen: map[string]bool{}}))

	sys := &h.svc.deps.Launch.SystemVPC
	sys.VPC = storedSubnets{fakeSystemVPC: h.launch.sysvpc, t: t, kv: subnetKV}
	sys.NGW = natSvc
	sys.EIP = eipSvc

	_, err = h.svc.CreateDBInstance(ctx, validCreateInput(), testAccountID)
	require.NoError(t, err)

	out, err := natSvc.DescribeNatGateways(ctx, &ec2.DescribeNatGatewaysInput{}, awsidentifiers.GlobalAccountID)
	require.NoError(t, err)
	require.Len(t, out.NatGateways, 1, "the system VPC must have its NAT gateway")
}
