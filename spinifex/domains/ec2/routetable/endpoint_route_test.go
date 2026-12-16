package routetable

import (
	"context"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	ec2vpcendpoint "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testVPCE    = "vpce-0123456789abcdef0"
	pendingVPCE = "vpce-0123456789abcdef1"
	foreignVPCE = "vpce-0123456789abcdef2"
	s3VPCE      = "vpce-0123456789abcdef3"
)

type fakeEndpointTargets struct {
	mu      sync.Mutex
	targets map[string]*ec2vpcendpoint.RouteTarget
}

var _ EndpointTargets = (*fakeEndpointTargets)(nil)

func (f *fakeEndpointTargets) RouteTarget(_ context.Context, _, id string) (*ec2vpcendpoint.RouteTarget, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.targets[id], nil
}

func (f *fakeEndpointTargets) setState(id, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.targets[id].State = state
}

func vpceService(t *testing.T) (*RouteTableServiceImpl, *fakeEndpointTargets, *fakeAdmission, string) {
	t.Helper()
	svc := setupTestService(t)
	targets := &fakeEndpointTargets{targets: map[string]*ec2vpcendpoint.RouteTarget{
		testVPCE:    {GatewayLoadBalancer: true, VpcID: "vpc-test1", NetworkInterfaceID: "eni-0e0000000000000a1", State: "available"},
		pendingVPCE: {GatewayLoadBalancer: true, VpcID: "vpc-test1", NetworkInterfaceID: "eni-0e0000000000000a2", State: "pendingAcceptance"},
		foreignVPCE: {GatewayLoadBalancer: true, VpcID: "vpc-other", NetworkInterfaceID: "eni-0e0000000000000a3", State: "available"},
		s3VPCE:      {VpcID: "vpc-test1", State: "available"},
	}}
	admit := &fakeAdmission{ok: true}
	svc.SetEndpointRoutes(targets, admit.admit)
	return svc, targets, admit, createTestRtb(t, svc)
}

func createVPCERoute(svc *RouteTableServiceImpl, rtbID, dest, vpceID string) error {
	_, err := svc.CreateRoute(context.Background(), &ec2.CreateRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String(dest), VpcEndpointId: aws.String(vpceID),
	}, testAccountID)
	return err
}

func TestCreateRoute_EndpointRefusedBelowLevel(t *testing.T) {
	t.Parallel()
	plain := setupTestService(t)
	rtbID := createTestRtb(t, plain)
	testutil.RequireAWSCode(t, createVPCERoute(plain, rtbID, "0.0.0.0/0", testVPCE), awserrors.ErrorInvalidParameterValue)

	svc, _, admit, rtbID := vpceService(t)
	admit.ok = false
	testutil.RequireAWSCode(t, createVPCERoute(svc, rtbID, "0.0.0.0/0", testVPCE), awserrors.ErrorInvalidParameterValue)
	assert.Len(t, storedRoutes(t, svc, rtbID), 1, "only the local route")
	assert.Equal(t, admit.calls.Load(), admit.dones.Load())
}

func TestCreateRoute_EndpointTarget(t *testing.T) {
	t.Parallel()
	svc, _, admit, rtbID := vpceService(t)

	const unknown = "vpce-0bbbbbbbbbbbbbbbb"
	testutil.RequireAWSError(t, createVPCERoute(svc, rtbID, "0.0.0.0/0", unknown),
		awserrors.ErrorInvalidVpcEndpointIdNotFound, "The vpcEndpoint ID '"+unknown+"' does not exist")
	testutil.RequireAWSError(t, createVPCERoute(svc, rtbID, "0.0.0.0/0", pendingVPCE), awserrors.ErrorRouteNotSupported,
		"Route table contains unsupported route target: "+pendingVPCE+". VPC Endpoints of this type cannot be used as route targets.")
	testutil.RequireAWSError(t, createVPCERoute(svc, rtbID, "0.0.0.0/0", foreignVPCE), awserrors.ErrorInvalidParameterValue,
		"route table "+rtbID+" and interface interface-0e0000000000000a3 belong to different networks")
	testutil.RequireAWSCode(t, createVPCERoute(svc, rtbID, "0.0.0.0/0", s3VPCE), awserrors.ErrorInvalidParameterValue)
	_, err := svc.CreateRoute(t.Context(), &ec2.CreateRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"), GatewayId: aws.String(testVPCE),
	}, testAccountID)
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidGatewayIDNotFound)
	assert.Len(t, storedRoutes(t, svc, rtbID), 1)

	require.NoError(t, createVPCERoute(svc, rtbID, "0.0.0.0/0", testVPCE))
	require.NoError(t, createVPCERoute(svc, rtbID, "0.0.0.0/0", testVPCE), "a repeated route to the same endpoint succeeds")
	r := storedRoute(t, svc, rtbID, "0.0.0.0/0")
	assert.Equal(t, testVPCE, r.VpcEndpointId)
	assert.Empty(t, r.GatewayId)

	shown := describedRoute(t, svc, rtbID, "0.0.0.0/0")
	assert.Equal(t, testVPCE, aws.StringValue(shown.GatewayId), "AWS shows the endpoint as the gateway")
	assert.Equal(t, ec2.RouteStateActive, aws.StringValue(shown.State))
	assert.Equal(t, admit.calls.Load(), admit.dones.Load())
}

// Destinations follow the interface rules: a subnet CIDR inside the VPC is
// allowed, a narrower prefix is not.
func TestCreateRoute_EndpointDestinationInsideVPC(t *testing.T) {
	t.Parallel()
	svc, _, _, rtbID := vpceService(t)
	require.NoError(t, createVPCERoute(svc, rtbID, "10.0.1.0/24", testVPCE))
	testutil.RequireAWSError(t, createVPCERoute(svc, rtbID, "10.0.1.0/25", testVPCE),
		awserrors.ErrorInvalidParameterValue, "Route destination doesn't match any subnet CIDR blocks.")
}

func TestEndpointRoute_BlackholeAndDeleteGuard(t *testing.T) {
	t.Parallel()
	svc, targets, _, rtbID := vpceService(t)
	require.NoError(t, createVPCERoute(svc, rtbID, "0.0.0.0/0", testVPCE))

	routed, err := svc.EndpointRouted(t.Context(), testAccountID, "vpc-test1", testVPCE)
	require.NoError(t, err)
	assert.True(t, routed)
	routed, err = svc.EndpointRouted(t.Context(), testAccountID, "vpc-test1", pendingVPCE)
	require.NoError(t, err)
	assert.False(t, routed)

	targets.setState(testVPCE, "deleting")
	assert.Equal(t, ec2.RouteStateBlackhole, aws.StringValue(describedRoute(t, svc, rtbID, "0.0.0.0/0").State))

	out, err := svc.DescribeRouteTables(t.Context(), &ec2.DescribeRouteTablesInput{Filters: []*ec2.Filter{
		{Name: aws.String("route.gateway-id"), Values: aws.StringSlice([]string{testVPCE})},
	}}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.RouteTables, 1)

	_, err = svc.DeleteRoute(t.Context(), &ec2.DeleteRouteInput{RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0")}, testAccountID)
	require.NoError(t, err)
	routed, err = svc.EndpointRouted(t.Context(), testAccountID, "vpc-test1", testVPCE)
	require.NoError(t, err)
	assert.False(t, routed)
}

func TestReplaceRoute_ToAndFromEndpoint(t *testing.T) {
	t.Parallel()
	svc, _, _, rtbID := vpceService(t)
	require.NoError(t, createIGWRoute(svc, rtbID, "0.0.0.0/0"))
	_, err := svc.ReplaceRoute(t.Context(), &ec2.ReplaceRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"), VpcEndpointId: aws.String(testVPCE),
	}, testAccountID)
	require.NoError(t, err)
	r := storedRoute(t, svc, rtbID, "0.0.0.0/0")
	assert.Equal(t, testVPCE, r.VpcEndpointId)
	assert.Empty(t, r.GatewayId)

	_, err = svc.ReplaceRoute(t.Context(), &ec2.ReplaceRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"), GatewayId: aws.String("igw-test1"),
	}, testAccountID)
	require.NoError(t, err)
	r = storedRoute(t, svc, rtbID, "0.0.0.0/0")
	assert.Empty(t, r.VpcEndpointId)
	assert.Equal(t, "igw-test1", r.GatewayId)
}
