package igw

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// An absent gateway or VPC is NotFound; a failed read of a present one is a
// server error.
func TestIGWReadErrorIsServerInternalNotNotFound(t *testing.T) {
	t.Parallel()
	svc, _ := setupTestIGWService(t)
	igwID := createTestIGW(t, svc)
	attach := func(igwID, vpcID string) error {
		_, err := svc.AttachInternetGateway(t.Context(), &ec2.AttachInternetGatewayInput{InternetGatewayId: aws.String(igwID), VpcId: aws.String(vpcID)}, testAccountID)
		return err
	}
	detach := func(igwID string) error {
		_, err := svc.DetachInternetGateway(t.Context(), &ec2.DetachInternetGatewayInput{InternetGatewayId: aws.String(igwID), VpcId: aws.String("vpc-test123")}, testAccountID)
		return err
	}
	describe := func(igwID string) error {
		_, err := svc.DescribeInternetGateways(t.Context(), &ec2.DescribeInternetGatewaysInput{InternetGatewayIds: []*string{aws.String(igwID)}}, testAccountID)
		return err
	}
	createAttached := func(vpcID string) error {
		_, err := svc.CreateAttachedInternetGateway(t.Context(), testAccountID, "igw-default", vpcID)
		return err
	}

	testutil.RequireAWSCode(t, attach("igw-absent", "vpc-test123"), awserrors.ErrorInvalidInternetGatewayIDNotFound)
	testutil.RequireAWSCode(t, attach(igwID, "vpc-absent"), awserrors.ErrorInvalidVpcIDNotFound)
	testutil.RequireAWSCode(t, detach("igw-absent"), awserrors.ErrorInvalidInternetGatewayIDNotFound)
	testutil.RequireAWSCode(t, describe("igw-absent"), awserrors.ErrorInvalidInternetGatewayIDNotFound)
	testutil.RequireAWSCode(t, createAttached("vpc-absent"), awserrors.ErrorInvalidVpcIDNotFound)

	vpcKV := svc.vpcKV
	svc.vpcKV = testutil.FailingGetKV{KeyValue: vpcKV}
	testutil.RequireAWSCode(t, attach(igwID, "vpc-test123"), awserrors.ErrorServerInternal)
	testutil.RequireAWSCode(t, createAttached("vpc-test123"), awserrors.ErrorServerInternal)

	svc.vpcKV = vpcKV
	svc.igwKV = testutil.FailingGetKV{KeyValue: svc.igwKV}
	testutil.RequireAWSCode(t, attach(igwID, "vpc-test123"), awserrors.ErrorServerInternal)
	testutil.RequireAWSCode(t, detach(igwID), awserrors.ErrorServerInternal)
	testutil.RequireAWSCode(t, describe(igwID), awserrors.ErrorServerInternal)
}
