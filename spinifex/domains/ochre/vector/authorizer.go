package vector

import (
	"context"

	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// The IAM actions a knowledge base store operation needs on the DB instance.
const (
	ActionDescribeDBInstances   = "rds:DescribeDBInstances"
	ActionExecuteStatement      = "rds-data:ExecuteStatement"
	ActionBatchExecuteStatement = "rds-data:BatchExecuteStatement"
)

// Authorizer reports whether the execution role's policy allows action on the
// resource ARN. It returns nil to allow. A nil Authorizer denies.
type Authorizer func(ctx context.Context, accountID, roleArn, action, resourceArn string) error

// AuthorizeStoreAccess checks that the execution role may describe the store's
// DB instance and run dataAction on it. Nothing is sent to the instance before
// both pass.
func AuthorizeStoreAccess(ctx context.Context, authorize Authorizer, accountID, roleArn, region, instance, dataAction string) error {
	if authorize == nil {
		return awserrors.Errorf(awserrors.ErrorAccessDeniedException, "the knowledge base execution role cannot be authorized")
	}
	resource := rdsinstance.FormatARN(rdsinstance.ResourceKindDBInstance, region, accountID, instance)
	for _, action := range []string{ActionDescribeDBInstances, dataAction} {
		if err := authorize(ctx, accountID, roleArn, action, resource); err != nil {
			return err
		}
	}
	return nil
}
