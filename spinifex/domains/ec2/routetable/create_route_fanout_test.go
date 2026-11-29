package routetable

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// countingSubnets counts every read of the subnet bucket.
type countingSubnets struct {
	jetstream.KeyValue

	reads atomic.Int64
}

func (kv *countingSubnets) Keys(ctx context.Context, opts ...jetstream.WatchOpt) ([]string, error) {
	kv.reads.Add(1)
	return kv.KeyValue.Keys(ctx, opts...)
}

func (kv *countingSubnets) ListKeys(ctx context.Context, opts ...jetstream.WatchOpt) (jetstream.KeyLister, error) {
	kv.reads.Add(1)
	return kv.KeyValue.ListKeys(ctx, opts...)
}

func (kv *countingSubnets) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	kv.reads.Add(1)
	return kv.KeyValue.Get(ctx, key)
}

// CreateRoute with an internet gateway target persists the route and returns:
// it reads no subnet and publishes no event. Reconcile applies the route.
func TestCreateRoute_IGWOnMainRTDoesNoPerSubnetWork(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	mainRT, err := svc.CreateRouteTableForVPC("vpc-test1", "10.0.0.0/16", testAccountID, true, "")
	require.NoError(t, err)
	_, err = svc.AssociateRouteTable(t.Context(), &ec2.AssociateRouteTableInput{
		RouteTableId: aws.String(createTestRtb(t, svc)),
		SubnetId:     aws.String("subnet-priv1"),
	}, testAccountID)
	require.NoError(t, err)

	sub, err := svc.natsConn.SubscribeSync("vpc.>")
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()
	subnets := &countingSubnets{KeyValue: svc.subnetKV}
	svc.subnetKV = subnets

	_, err = svc.CreateRoute(t.Context(), &ec2.CreateRouteInput{
		RouteTableId:         aws.String(mainRT.RouteTableId),
		DestinationCidrBlock: aws.String("0.0.0.0/0"),
		GatewayId:            aws.String("igw-test1"),
	}, testAccountID)
	require.NoError(t, err)

	require.Zero(t, subnets.reads.Load(), "CreateRoute must not read the subnet bucket")
	assertNoEvents(t, svc, sub, "CreateRoute must not publish per-subnet events")
	got, err := svc.getRouteTable(t.Context(), testAccountID, mainRT.RouteTableId)
	require.NoError(t, err)
	require.True(t, hasRoute(got, "0.0.0.0/0"), "the route must be stored")
}

func hasRoute(rec *RouteTableRecord, dest string) bool {
	for _, r := range rec.Routes {
		if r.DestinationCidrBlock == dest {
			return true
		}
	}
	return false
}
