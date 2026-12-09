package eigw

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// An absent VPC is NotFound; a failed read of a present one is a server error.
func TestCreateEgressOnlyInternetGatewayVPCReadError(t *testing.T) {
	t.Parallel()
	svc := setupTestEIGWService(t)
	create := func(vpcID string) error {
		_, err := svc.CreateEgressOnlyInternetGateway(t.Context(), &ec2.CreateEgressOnlyInternetGatewayInput{VpcId: aws.String(vpcID)}, testAccountID)
		return err
	}

	testutil.RequireAWSCode(t, create("vpc-absent"), awserrors.ErrorInvalidVpcIDNotFound)

	svc.vpcKV = testutil.FailingGetKV{KeyValue: svc.vpcKV}
	testutil.RequireAWSCode(t, create("vpc-test123"), awserrors.ErrorServerInternal)
}
