package run

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// revokeEpoch removes every passed-role session of one apply epoch.
func (e *Executor) revokeEpoch(ctx context.Context, accountID, id string, epoch int64) error {
	if e.Roles == nil {
		return errors.New("no role session issuer to revoke the sessions")
	}
	return e.Roles.RevokeRoleSessions(ctx, accountID, id, epoch)
}

// fenceApply holds the apply of a dead holder whose record does not show all
// of its effects. The epoch does not change, so no command or retry starts.
func (e *Executor) fenceApply(ctx context.Context, seen *Migration) {
	now := e.now()
	epoch := seen.ClaimEpoch
	got, err := e.Store.UpdateMigration(ctx, seen.AccountID, seen.MigrationID, func(m *Migration) error {
		if m.ClaimEpoch != epoch || !m.applyLeaseEnded(now) || m.takeoverReady(now) {
			return fmt.Errorf("%w: the claim changed", errNotClaimable)
		}
		m.ApplyState = ApplyHeld
		m.StatusMessage = msgApplyHeld + ": the apply on node " + m.ClaimNode + " stopped, and " + m.applyBase()
		return nil
	})
	if err != nil {
		if !errors.Is(err, errNotClaimable) && !errors.Is(err, ErrNotFound) && ctx.Err() == nil {
			slog.WarnContext(ctx, "migration apply: fence a stopped apply", "migrationId", seen.MigrationID, "err", err)
		}
		return
	}
	slog.ErrorContext(ctx, "migration apply: held, the holder stopped", "migrationId", got.MigrationID,
		"node", got.ClaimNode, "epoch", epoch)
	if err := e.revokeEpoch(ctx, got.AccountID, got.MigrationID, epoch); err != nil {
		slog.WarnContext(ctx, "migration apply: revoke the sessions of a stopped apply", "migrationId", got.MigrationID, "err", err)
	}
}
