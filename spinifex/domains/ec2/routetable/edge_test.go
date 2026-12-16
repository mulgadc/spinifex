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

func associateGateway(svc *RouteTableServiceImpl, rtbID, igwID string) (*ec2.AssociateRouteTableOutput, error) {
	return svc.AssociateRouteTable(context.Background(), &ec2.AssociateRouteTableInput{
		RouteTableId: aws.String(rtbID), GatewayId: aws.String(igwID),
	}, testAccountID)
}

func describeTable(t *testing.T, svc *RouteTableServiceImpl, filters ...*ec2.Filter) []*ec2.RouteTable {
	t.Helper()
	out, err := svc.DescribeRouteTables(context.Background(), &ec2.DescribeRouteTablesInput{Filters: filters}, testAccountID)
	require.NoError(t, err)
	return out.RouteTables
}

func TestAssociateRouteTable_GatewayBelowLevel(t *testing.T) {
	t.Parallel()
	plain := setupTestService(t)
	_, err := associateGateway(plain, createTestRtb(t, plain), "igw-test1")
	testutil.RequireAWSCode(t, err, awserrors.ErrorMissingParameter)

	svc, _, admit, rtbID := vpceService(t)
	admit.ok = false
	_, err = associateGateway(svc, rtbID, "igw-test1")
	testutil.RequireAWSCode(t, err, awserrors.ErrorMissingParameter)
	assert.Equal(t, admit.calls.Load(), admit.dones.Load())
}

// An edge table is shown with its gateway, holds only subnet-CIDR routes that
// do not lead back to the gateway, and is removed by its association ID.
func TestAssociateRouteTable_Gateway(t *testing.T) {
	t.Parallel()
	svc, _, _, rtbID := vpceService(t)
	out, err := associateGateway(svc, rtbID, "igw-test1")
	require.NoError(t, err)
	assert.Equal(t, "associating", aws.StringValue(out.AssociationState.State))
	assocID := aws.StringValue(out.AssociationId)

	tables := describeTable(t, svc, &ec2.Filter{Name: aws.String("association.gateway-id"), Values: aws.StringSlice([]string{"igw-test1"})})
	require.Len(t, tables, 1)
	require.Len(t, tables[0].Associations, 1)
	a := tables[0].Associations[0]
	assert.Equal(t, "igw-test1", aws.StringValue(a.GatewayId))
	assert.Nil(t, a.SubnetId)
	assert.Equal(t, "associated", aws.StringValue(a.AssociationState.State))

	_, err = associateGateway(svc, createTestRtb(t, svc), "igw-test1")
	testutil.RequireAWSCode(t, err, awserrors.ErrorResourceAlreadyAssociated)
	_, err = associateGateway(svc, createTestRtb(t, svc), "igw-0000000000000dead")
	testutil.RequireAWSError(t, err, awserrors.ErrorInvalidGatewayIDNotFound, "The gateway ID 'igw-0000000000000dead' does not exist")

	require.NoError(t, createVPCERoute(svc, rtbID, "10.0.11.0/24", testVPCE))
	testutil.RequireAWSError(t, createVPCERoute(svc, rtbID, "0.0.0.0/0", testVPCE), awserrors.ErrorRouteNotSupported,
		"Routes which are less specific to the VPC CIDR block are not supported in a Route Table associated with an Internet Gateway.")
	for _, dest := range []string{"10.0.11.0/25", "10.0.200.0/24"} {
		testutil.RequireAWSError(t, createVPCERoute(svc, rtbID, dest, testVPCE), awserrors.ErrorInvalidParameterValue,
			"Route destination doesn't match any subnet CIDR blocks.")
	}
	_, err = svc.CreateRoute(context.Background(), &ec2.CreateRouteInput{
		RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("10.0.1.0/24"), GatewayId: aws.String("igw-test1"),
	}, testAccountID)
	testutil.RequireAWSError(t, err, awserrors.ErrorRouteConflict, "Route table has a conflicting association with the gateway igw-test1")

	_, err = svc.AssociateRouteTable(context.Background(), &ec2.AssociateRouteTableInput{
		RouteTableId: aws.String(rtbID), SubnetId: aws.String("subnet-test1"),
	}, testAccountID)
	require.NoError(t, err, "an edge table can also have subnets")

	_, err = svc.DeleteRouteTable(context.Background(), &ec2.DeleteRouteTableInput{RouteTableId: aws.String(rtbID)}, testAccountID)
	testutil.RequireAWSCode(t, err, awserrors.ErrorDependencyViolation)
	_, err = svc.ReplaceRouteTableAssociation(context.Background(), &ec2.ReplaceRouteTableAssociationInput{
		AssociationId: aws.String(assocID), RouteTableId: aws.String(createTestRtb(t, svc)),
	}, testAccountID)
	testutil.RequireAWSCode(t, err, awserrors.ErrorInvalidParameterValue)

	_, err = svc.DisassociateRouteTable(context.Background(), &ec2.DisassociateRouteTableInput{AssociationId: aws.String(assocID)}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, describeTable(t, svc, &ec2.Filter{Name: aws.String("association.gateway-id"), Values: aws.StringSlice([]string{"igw-test1"})}))
	require.NoError(t, createVPCERoute(svc, rtbID, "0.0.0.0/0", testVPCE), "the edge rules leave with the association")
}

// A table whose routes break the edge rules cannot become an edge table.
func TestAssociateRouteTable_GatewayChecksExistingRoutes(t *testing.T) {
	t.Parallel()
	svc, _, _, rtbID := vpceService(t)
	require.NoError(t, createVPCERoute(svc, rtbID, "0.0.0.0/0", testVPCE))
	_, err := associateGateway(svc, rtbID, "igw-test1")
	testutil.RequireAWSCode(t, err, awserrors.ErrorRouteNotSupported)
	assert.Empty(t, describeTable(t, svc, &ec2.Filter{Name: aws.String("association.gateway-id"), Values: aws.StringSlice([]string{"igw-test1"})}))
}
