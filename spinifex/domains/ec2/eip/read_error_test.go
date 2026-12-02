package eip

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// An absent allocation is NotFound; a failed read of a present one is a server
// error, so delete tooling never reads a stored address as released.
func TestEIPReadErrorIsServerInternalNotNotFound(t *testing.T) {
	t.Parallel()
	svc, _, _ := setupTestEIP(t)
	allocID, _ := allocateEIP(t, svc)

	cases := []struct {
		name, notFound string
		call           func(id string) error
	}{
		{"ReleaseAddress", awserrors.ErrorInvalidAllocationIDNotFound, func(id string) error {
			_, err := svc.ReleaseAddress(t.Context(), &ec2.ReleaseAddressInput{AllocationId: aws.String(id)}, testAccountID)
			return err
		}},
		{"AssociateAddress", awserrors.ErrorInvalidAllocationIDNotFound, func(id string) error {
			_, err := svc.AssociateAddress(t.Context(), &ec2.AssociateAddressInput{AllocationId: aws.String(id)}, testAccountID)
			return err
		}},
		{"DescribeAddresses", awserrors.ErrorInvalidAllocationIDNotFound, func(id string) error {
			_, err := svc.DescribeAddresses(t.Context(), &ec2.DescribeAddressesInput{AllocationIds: []*string{aws.String(id)}}, testAccountID)
			return err
		}},
		{"DisassociateAddress", awserrors.ErrorInvalidAssociationIDNotFound, func(string) error {
			_, err := svc.DisassociateAddress(t.Context(), &ec2.DisassociateAddressInput{AssociationId: aws.String("eipassoc-absent")}, testAccountID)
			return err
		}},
	}
	for _, tc := range cases {
		testutil.RequireAWSCode(t, tc.call("eipalloc-absent"), tc.notFound)
		testutil.RequireAWSCode(t, tc.call("eipalloc-a b"), tc.notFound)
	}

	svc.eipKV = testutil.FailingGetKV{KeyValue: svc.eipKV}
	for _, tc := range cases {
		err := tc.call(allocID)
		testutil.RequireAWSCode(t, err, awserrors.ErrorServerInternal)
		t.Logf("%s on failed read: %v", tc.name, err)
	}
}
