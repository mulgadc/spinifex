package routetable

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var malformedDestinations = []string{"10.0.0.999/24", "not-a-cidr", "10.0.0.0", "fd00::/64"}

// A destination that is not an IPv4 CIDR is refused and nothing is stored, so
// the network loader never meets a route it has to skip as matching nothing.
func TestCreateRoute_RejectsAMalformedDestination(t *testing.T) {
	for _, dest := range malformedDestinations {
		t.Run(dest, func(t *testing.T) {
			svc := setupTestService(t)
			id := tableWithRoutes(t, svc)
			before := routesByDest(t, svc, id)

			_, err := svc.CreateRoute(t.Context(), &ec2.CreateRouteInput{
				RouteTableId: aws.String(id), DestinationCidrBlock: aws.String(dest),
				GatewayId: aws.String("igw-test1")}, testAccountID)
			require.Error(t, err)
			code, _ := awserrors.ResolveErrorCode(err)
			assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)
			assert.Equal(t, before, routesByDest(t, svc, id), "a refused route changed the table")
		})
	}
}

// A malformed destination already stored is refused by ReplaceRoute with a
// valid target, and the stored route is left as it was.
func TestReplaceRoute_RejectsAMalformedDestination(t *testing.T) {
	for _, dest := range malformedDestinations {
		t.Run(dest, func(t *testing.T) {
			svc := setupTestService(t)
			id := tableWithRoutes(t, svc, RouteRecord{DestinationCidrBlock: dest, NatGatewayId: "nat-test1", State: "active"})
			before := routesByDest(t, svc, id)

			_, err := svc.ReplaceRoute(t.Context(), &ec2.ReplaceRouteInput{
				RouteTableId: aws.String(id), DestinationCidrBlock: aws.String(dest),
				GatewayId: aws.String("igw-test1")}, testAccountID)
			require.Error(t, err)
			code, _ := awserrors.ResolveErrorCode(err)
			assert.Equal(t, awserrors.ErrorInvalidParameterValue, code)
			assert.Equal(t, before, routesByDest(t, svc, id), "a refused replace changed the table")
		})
	}
}

// tableWithRoutes adds routes to a new table, with no concurrency hooks armed.
func tableWithRoutes(t *testing.T, svc *RouteTableServiceImpl, routes ...RouteRecord) string {
	t.Helper()
	id := createTestRtb(t, svc)
	record, err := svc.getRouteTable(t.Context(), testAccountID, id)
	require.NoError(t, err)
	record.Routes = append(record.Routes, routes...)
	require.NoError(t, svc.putRouteTable(t.Context(), testAccountID, record))
	return id
}
