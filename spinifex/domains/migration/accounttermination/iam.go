package accounttermination

import (
	"context"

	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
)

// IAMAccounts reads the account owner from IAM at the stream leader.
type IAMAccounts struct {
	Reader *iamdomain.AccountStatusReader
}

var _ AccountReader = IAMAccounts{}

// AccountTermination returns the IAM status and the owning operation, if any.
func (a IAMAccounts) AccountTermination(ctx context.Context, accountID string) (string, string, uint64, error) {
	status, op, err := a.Reader.AccountTermination(ctx, accountID)
	if err != nil || op == nil {
		return status, "", 0, err
	}
	return status, op.OperationID, op.Fence, nil
}
