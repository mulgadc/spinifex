package routetable

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A request that names two targets is refused before anything else is read,
// with the message AWS gives for each operation, and nothing is stored.
// Verifies: Q-96.
func TestRouteWrites_RefuseTwoTargets(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	rtbID := createTestRtb(t, svc)

	_, err := svc.CreateRoute(t.Context(), &ec2.CreateRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"),
		GatewayId: aws.String("igw-test1"), NetworkInterfaceId: aws.String("eni-0123456789abcdef0"),
	}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterCombination, createRouteTargets)
	assert.Len(t, storedRoutes(t, svc, rtbID), 1, "only the local route")

	_, err = svc.CreateRoute(t.Context(), &ec2.CreateRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"),
		GatewayId: aws.String("igw-test1"), NatGatewayId: aws.String("nat-test1"),
	}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterCombination, createRouteTargets)

	require.NoError(t, createIGWRoute(svc, rtbID, "0.0.0.0/0"))
	before := storedRoutes(t, svc, rtbID)
	_, err = svc.ReplaceRoute(t.Context(), &ec2.ReplaceRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"),
		GatewayId: aws.String("igw-test1"), NatGatewayId: aws.String("nat-test1"),
	}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterCombination, replaceRouteTargets)
	_, err = svc.ReplaceRoute(t.Context(), &ec2.ReplaceRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"),
		GatewayId: aws.String("igw-test1"), LocalTarget: aws.Bool(true),
	}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterCombination, replaceRouteTargets)
	assert.Equal(t, before, storedRoutes(t, svc, rtbID))
}

func createIGWRoute(svc *RouteTableServiceImpl, rtbID, dest string) error {
	_, err := svc.CreateRoute(context.Background(), &ec2.CreateRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String(dest), GatewayId: aws.String("igw-test1"),
	}, testAccountID)
	return err
}

// A destination with host bits set names the same route as its masked form,
// on create, replace and delete, and the stored form is the masked one.
// Verifies: Q-96.
func TestRouteWrites_CanonicalDestination(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	rtbID := createTestRtb(t, svc)

	require.NoError(t, createIGWRoute(svc, rtbID, "192.0.2.1/24"))
	r := storedRoute(t, svc, rtbID, "192.0.2.0/24")
	assert.Equal(t, "igw-test1", r.GatewayId)
	require.NoError(t, createIGWRoute(svc, rtbID, "192.0.2.0/24"), "a repeated gateway route succeeds")
	assert.Len(t, storedRoutes(t, svc, rtbID), 2)

	_, err := svc.CreateRoute(t.Context(), &ec2.CreateRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("192.0.2.5/24"), NatGatewayId: aws.String("nat-test1"),
	}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorRouteAlreadyExists, "The route identified by 192.0.2.0/24 already exists.")

	_, err = svc.ReplaceRoute(t.Context(), &ec2.ReplaceRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("192.0.2.7/24"), GatewayId: aws.String("igw-test1"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, storedRoutes(t, svc, rtbID), 2)

	_, err = svc.DeleteRoute(t.Context(), &ec2.DeleteRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("192.0.2.9/24"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, storedRoutes(t, svc, rtbID), 1, "only the local route is left")
}

// A route stored before destinations were masked is still found by its
// masked form. Verifies: Q-96.
func TestRouteWrites_FindAStoredUnmaskedDestination(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	rtbID := tableWithRoutes(t, svc, RouteRecord{DestinationCidrBlock: "198.51.100.3/24", GatewayId: "igw-test1", State: "active"})

	_, err := svc.CreateRoute(t.Context(), &ec2.CreateRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("198.51.100.0/24"), NatGatewayId: aws.String("nat-test1"),
	}, testAccountID)
	testutil.RequireAWSCode(t, err, awserrors.ErrorRouteAlreadyExists)

	_, err = svc.DeleteRoute(t.Context(), &ec2.DeleteRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("198.51.100.0/24"),
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, storedRoutes(t, svc, rtbID), 1)
}

// An IPv6 destination beside the IPv4 one is refused, not ignored.
// Verifies: Q-96.
func TestRouteWrites_RefuseTwoDestinations(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	rtbID := createTestRtb(t, svc)

	_, err := svc.CreateRoute(t.Context(), &ec2.CreateRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"),
		DestinationIpv6CidrBlock: aws.String("::/0"), GatewayId: aws.String("igw-test1"),
	}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterCombination, routeDestinations)
	assert.Len(t, storedRoutes(t, svc, rtbID), 1, "only the local route")

	require.NoError(t, createIGWRoute(svc, rtbID, "0.0.0.0/0"))
	before := storedRoutes(t, svc, rtbID)
	_, err = svc.ReplaceRoute(t.Context(), &ec2.ReplaceRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"),
		DestinationIpv6CidrBlock: aws.String("::/0"), NetworkInterfaceId: aws.String("eni-0123456789abcdef0"),
	}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidParameterCombination, routeDestinations)
	assert.Equal(t, before, storedRoutes(t, svc, rtbID))
}
