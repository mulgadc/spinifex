package instance

import (
	"context"
	"strings"
	"testing"
	"time"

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

// The first CreateDBInstance on a cluster builds the system VPC. No read of the
// address that the request allocated can go to a replica, which can lack it.
func TestCreateDBInstance_FirstCreateReadsItsNewAddressFromTheLeader(t *testing.T) {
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

	sys := &h.svc.deps.Launch.SystemVPC
	sys.VPC = storedSubnets{fakeSystemVPC: h.launch.sysvpc, t: t, kv: subnetKV}
	sys.NGW = natSvc
	sys.EIP = eipSvc

	sub, err := h.nc.SubscribeSync("$JS.API.>")
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()
	require.NoError(t, h.nc.Flush())

	_, err = h.svc.CreateDBInstance(ctx, validCreateInput(), testAccountID)
	require.NoError(t, err)

	// The flush round trip delivers every earlier message to sub first.
	require.NoError(t, h.nc.Flush())
	n, _, err := sub.Pending()
	require.NoError(t, err)
	leaderGets := 0
	for range n {
		msg, err := sub.NextMsg(time.Second)
		require.NoError(t, err)
		require.False(t, strings.HasPrefix(msg.Subject, "$JS.API.DIRECT.GET.KV_"+ec2eip.KVBucketEIPs),
			"a replica can answer %s before it has the allocation", msg.Subject)
		if msg.Subject == "$JS.API.STREAM.MSG.GET.KV_"+ec2eip.KVBucketEIPs {
			leaderGets++
		}
	}
	require.Equal(t, 1, leaderGets, "the NAT gateway's address check is one leader read")

	out, err := natSvc.DescribeNatGateways(ctx, &ec2.DescribeNatGatewaysInput{}, awsidentifiers.GlobalAccountID)
	require.NoError(t, err)
	require.Len(t, out.NatGateways, 1, "the system VPC must have its NAT gateway")
}
