package routetable

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// An absent VPC, gateway or subnet is NotFound; a failed read of a present one
// is a server error.
func TestRouteTableReadErrorIsServerInternalNotNotFound(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	rtbID := createTestRtb(t, svc)
	createTable := func(vpcID string) error {
		_, err := svc.CreateRouteTable(t.Context(), &ec2.CreateRouteTableInput{VpcId: aws.String(vpcID)}, testAccountID)
		return err
	}
	createIGWRoute := func(igwID string) error {
		_, err := svc.CreateRoute(t.Context(), &ec2.CreateRouteInput{RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"), GatewayId: aws.String(igwID)}, testAccountID)
		return err
	}
	createNATRoute := func(natID string) error {
		_, err := svc.CreateRoute(t.Context(), &ec2.CreateRouteInput{RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"), NatGatewayId: aws.String(natID)}, testAccountID)
		return err
	}
	replaceIGWRoute := func(igwID string) error {
		_, err := svc.ReplaceRoute(t.Context(), &ec2.ReplaceRouteInput{RouteTableId: aws.String(rtbID), DestinationCidrBlock: aws.String("0.0.0.0/0"), GatewayId: aws.String(igwID)}, testAccountID)
		return err
	}
	associate := func(subnetID string) error {
		_, err := svc.AssociateRouteTable(t.Context(), &ec2.AssociateRouteTableInput{RouteTableId: aws.String(rtbID), SubnetId: aws.String(subnetID)}, testAccountID)
		return err
	}

	testutil.RequireAWSCode(t, createTable("vpc-absent"), awserrors.ErrorInvalidVpcIDNotFound)
	testutil.RequireAWSCode(t, createIGWRoute("igw-absent"), awserrors.ErrorInvalidGatewayIDNotFound)
	testutil.RequireAWSCode(t, createNATRoute("nat-absent"), awserrors.ErrorInvalidNatGatewayIDNotFound)
	testutil.RequireAWSCode(t, replaceIGWRoute("igw-absent"), awserrors.ErrorInvalidGatewayIDNotFound)
	testutil.RequireAWSCode(t, associate("subnet-absent"), awserrors.ErrorInvalidSubnetIDNotFound)

	svc.vpcKV = testutil.FailingGetKV{KeyValue: svc.vpcKV}
	svc.igwKV = testutil.FailingGetKV{KeyValue: svc.igwKV}
	svc.natgwKV = testutil.FailingGetKV{KeyValue: svc.natgwKV}
	svc.subnetKV = testutil.FailingGetKV{KeyValue: svc.subnetKV}
	testutil.RequireAWSCode(t, createTable("vpc-test1"), awserrors.ErrorServerInternal)
	testutil.RequireAWSCode(t, createIGWRoute("igw-test1"), awserrors.ErrorServerInternal)
	testutil.RequireAWSCode(t, createNATRoute("nat-test1"), awserrors.ErrorServerInternal)
	testutil.RequireAWSCode(t, replaceIGWRoute("igw-test1"), awserrors.ErrorServerInternal)
	testutil.RequireAWSCode(t, associate("subnet-test1"), awserrors.ErrorServerInternal)
}
