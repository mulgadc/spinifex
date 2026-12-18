package run

import (
	"context"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"

	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
)

// iamAccounts reads the account owner from IAM at the stream leader, as the
// composition that wires a Sealer in production must do.
type iamAccounts struct {
	Reader *iamdomain.AccountStatusReader
}

var _ accounttermination.AccountReader = iamAccounts{}

// AccountTermination returns the IAM status and the owning operation, if any.
func (a iamAccounts) AccountTermination(ctx context.Context, accountID string) (string, string, uint64, error) {
	status, op, err := a.Reader.AccountTermination(ctx, accountID)
	if err != nil || op == nil {
		return status, "", 0, err
	}
	return status, op.OperationID, op.Fence, nil
}
