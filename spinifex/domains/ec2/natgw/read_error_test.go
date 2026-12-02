package natgw

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// An absent subnet or allocation is NotFound; a failed read of a present one
// is a server error.
func TestCreateNatGatewayReadError(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	create := func(subnetID, allocID string) error {
		_, err := svc.CreateNatGateway(t.Context(), &ec2.CreateNatGatewayInput{
			SubnetId: aws.String(subnetID), AllocationId: aws.String(allocID),
		}, testAccountID)
		return err
	}

	testutil.RequireAWSCode(t, create("subnet-absent", "eipalloc-test1"), awserrors.ErrorInvalidSubnetIDNotFound)
	testutil.RequireAWSCode(t, create("subnet-pub1", "eipalloc-absent"), awserrors.ErrorInvalidElasticIpIDNotFound)

	eipKV := svc.eipKV
	svc.eipKV = testutil.FailingGetKV{KeyValue: eipKV}
	testutil.RequireAWSCode(t, create("subnet-pub1", "eipalloc-test1"), awserrors.ErrorServerInternal)

	svc.eipKV = eipKV
	svc.subnetKV = testutil.FailingGetKV{KeyValue: svc.subnetKV}
	testutil.RequireAWSCode(t, create("subnet-pub1", "eipalloc-test1"), awserrors.ErrorServerInternal)
}
