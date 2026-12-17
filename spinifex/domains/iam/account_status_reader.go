package iam

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// AccountStatusReader reads account status from spinifex-accounts and never
// writes. It is the read-only capability EC2's settings seal and the quota
// override seal both use to check their TERMINATING precondition.
type AccountStatusReader struct {
	accounts *kvstore.Bucket // AttachOnly: never creates the bucket
	js       jetstream.JetStream
}

// NewAccountStatusReader attaches to the existing spinifex-accounts bucket.
// It needs no master key and runs no migration: a caller that only reads
// account status must not bootstrap IAM's bucket out from under it.
func NewAccountStatusReader(js jetstream.JetStream) *AccountStatusReader {
	return &AccountStatusReader{
		accounts: kvstore.NewBucket(js, kvstore.Config{
			Name:       KVBucketAccounts,
			Missing:    "account status reader: nil jetstream client",
			AttachOnly: true,
		}),
		js: js,
	}
}

// AccountActive reports whether the account record exists with status ACTIVE.
// Unlike AccountTerminating, a missing record is (false, nil): a create that
// reads after account deletion removed the record must be refused.
func (r *AccountStatusReader) AccountActive(ctx context.Context, accountID string) (bool, error) {
	status, found, err := r.status(ctx, accountID)
	return found && status == AccountStatusActive, err
}

// AccountExists reports whether the account record exists, in any status.
// Only a failed read or decode is an error.
func (r *AccountStatusReader) AccountExists(ctx context.Context, accountID string) (bool, error) {
	_, found, err := r.status(ctx, accountID)
	return found, err
}

// AccountTerminating is a direct read, which suffices because TERMINATING is
// one-way until the record is deleted. A missing record is (false, nil); only
// a failed read or decode is an error.
func (r *AccountStatusReader) AccountTerminating(ctx context.Context, accountID string) (bool, error) {
	status, _, err := r.status(ctx, accountID)
	return status == AccountStatusTerminating, err
}

// status reads the account's status; found is false for a missing record.
func (r *AccountStatusReader) status(ctx context.Context, accountID string) (status string, found bool, err error) {
	kv, err := r.accounts.KV(ctx)
	if err != nil {
		return "", false, err
	}

	entry, err := kv.Get(ctx, accountID)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return "", false, nil
		}
		return "", false, err
	}

	var record struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		return "", false, err
	}
	return record.Status, true, nil
}

// AccountTermination reads the account's status and the deletion that owns it
// at the stream leader, so a caller matching an operation never acts on a
// lagging replica. A missing record is an empty status with no operation.
func (r *AccountStatusReader) AccountTermination(ctx context.Context, accountID string) (string, *TerminationOp, error) {
	if _, err := r.accounts.KV(ctx); err != nil {
		return "", nil, err
	}
	msg, err := kvstore.LeaderMsgGet(ctx, r.js, "KV_"+KVBucketAccounts,
		kvstore.MsgGetRequest{LastFor: "$KV." + KVBucketAccounts + "." + accountID})
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if op := msg.Header.Get("KV-Operation"); op == "DEL" || op == "PURGE" {
		return "", nil, nil
	}
	var record Account
	if err := json.Unmarshal(msg.Data, &record); err != nil {
		return "", nil, err
	}
	return record.Status, record.TerminationOp, nil
}
