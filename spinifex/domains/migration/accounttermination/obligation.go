package accounttermination

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
)

// Obligation is one recorded cleanup obligation and its stored revision.
type Obligation struct {
	Mark

	Revision uint64
}

// leaderMark reads key at the stream leader. found is false when the key was
// never written or was deleted.
func (s *Sealer) leaderMark(ctx context.Context, accountID, key string) (m Mark, found bool, err error) {
	if !validToken(accountID) || s.JS == nil || s.Bucket == "" {
		return Mark{}, false, fmt.Errorf("%w: leader read not wired", ErrNotReady)
	}
	msg, err := kvstore.LeaderMsgGet(ctx, s.JS, "KV_"+s.Bucket, kvstore.MsgGetRequest{LastFor: "$KV." + s.Bucket + "." + key})
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return Mark{}, false, nil
	}
	if err != nil {
		return Mark{}, false, fmt.Errorf("%w: read %s: %w", ErrUnknown, key, err)
	}
	if op := msg.Header.Get("KV-Operation"); op == "DEL" || op == "PURGE" {
		return Mark{}, false, nil
	}
	if json.Unmarshal(msg.Data, &m) != nil || m.AccountID != accountID {
		return Mark{}, false, fmt.Errorf("%w: unreadable mark %s", ErrUnknown, key)
	}
	return m, true, nil
}

// Sealed reports, from a read at the stream leader, whether a seal names an
// operation for the account.
func (s *Sealer) Sealed(ctx context.Context, accountID string) (bool, error) {
	_, found, err := s.leaderMark(ctx, accountID, SealKey(accountID))
	return found, err
}

// Pending reports, from a read at the stream leader, whether the account's
// cleanup obligation exists.
func (s *Sealer) Pending(ctx context.Context, accountID string) (bool, error) {
	_, found, err := s.leaderMark(ctx, accountID, ObligationKey(accountID))
	return found, err
}

// Resolved reports, from reads at the stream leader, whether the seal names
// this operation and fence while the cleanup obligation is gone.
func (s *Sealer) Resolved(ctx context.Context, accountID, operationID string, fence uint64) (bool, error) {
	seal, found, err := s.leaderMark(ctx, accountID, SealKey(accountID))
	if err != nil || !found || seal.OperationID != operationID || seal.Fence != fence {
		return false, err
	}
	_, pending, err := s.leaderMark(ctx, accountID, ObligationKey(accountID))
	if err != nil {
		return false, err
	}
	return !pending, nil
}

// Obligations lists every readable cleanup obligation.
func (s *Sealer) Obligations(ctx context.Context) ([]Obligation, error) {
	if s.KV == nil {
		return nil, fmt.Errorf("%w: obligation store not wired", ErrNotReady)
	}
	keys, err := ListKeys(ctx, s.KV, ObligationFilter())
	if err != nil {
		return nil, err
	}
	out := make([]Obligation, 0, len(keys))
	for _, key := range keys {
		e, err := s.KV.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", key, err)
		}
		var m Mark
		if json.Unmarshal(e.Value(), &m) != nil || ObligationKey(m.AccountID) != key || m.OperationID == "" {
			// An unreadable obligation stays, so its account stays not clean.
			slog.WarnContext(ctx, "Migration cleanup obligation unreadable; it stays", "key", key)
			continue
		}
		out = append(out, Obligation{Mark: m, Revision: e.Revision()})
	}
	return out, nil
}

// Resolve deletes the obligation at its listed revision, so an obligation
// that a later seal rewrote stays. The seal stays.
func (s *Sealer) Resolve(ctx context.Context, o Obligation) error {
	if s.KV == nil {
		return fmt.Errorf("%w: obligation store not wired", ErrNotReady)
	}
	return s.KV.Delete(ctx, ObligationKey(o.AccountID), jetstream.LastRevision(o.Revision))
}
