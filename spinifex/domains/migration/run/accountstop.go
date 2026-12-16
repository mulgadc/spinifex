package run

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// errAccountClosed is the cause of a job that an account seal stopped.
var errAccountClosed = errors.New("the account is being closed")

// msgAccountClosed is the status message of a job that an account seal stopped.
const msgAccountClosed = "The account is being closed."

// msgDeleteStopped is the status message of a copy that a delete request stopped.
const msgDeleteStopped = "Stopped: delete requested"

// accountJobs are the running jobs of one account in this process.
type accountJobs struct {
	closed  bool
	next    uint64
	cancels map[uint64]context.CancelCauseFunc
}

// track registers one job of the account and returns its context. A job of an
// account that StopAccount closed gets a context that has already ended.
func (s *Service) track(parent context.Context, accountID string) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accounts == nil {
		s.accounts = map[string]*accountJobs{}
	}
	aj := s.accounts[accountID]
	if aj == nil {
		aj = &accountJobs{cancels: map[uint64]context.CancelCauseFunc{}}
		s.accounts[accountID] = aj
	}
	if aj.closed {
		cancel(errAccountClosed)
		return ctx, func() {}
	}
	id := aj.next
	aj.next++
	aj.cancels[id] = cancel
	return ctx, func() {
		s.mu.Lock()
		delete(aj.cancels, id)
		if !aj.closed && len(aj.cancels) == 0 && s.accounts[accountID] == aj {
			delete(s.accounts, accountID)
		}
		s.mu.Unlock()
		cancel(nil)
	}
}

// StopAccount stops each assessment and apply of the account in this process
// and every later one. An OpenTofu run gets SIGTERM and writes its state.
func (s *Service) StopAccount(accountID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accounts == nil {
		s.accounts = map[string]*accountJobs{}
	}
	aj := s.accounts[accountID]
	if aj == nil {
		aj = &accountJobs{cancels: map[uint64]context.CancelCauseFunc{}}
		s.accounts[accountID] = aj
	}
	aj.closed = true
	for _, cancel := range aj.cancels {
		cancel(errAccountClosed)
	}
}

// stoppedMessage is the status message of a job that ended with err in ctx.
func stoppedMessage(ctx context.Context, err error) string {
	switch {
	case errors.Is(context.Cause(ctx), errAccountClosed):
		return msgAccountClosed
	case errors.Is(context.Cause(ctx), errGatewayStop):
		return "The gateway stopped during apply. Retry the migration."
	}
	return err.Error()
}

// errMarked means the record already carries the delete request.
var errMarked = errors.New("delete already requested")

// ErrRecordShape means a record does not name its own key's account and
// migration, or has no copy obligation, so no drain writes it.
var ErrRecordShape = errors.New("the record does not match its key or is not a supported record")

// checkShape refuses a record whose payload names another account or
// migration than its key, or that predates the copy obligation.
func (m *Migration) checkShape(accountID, id string) error {
	if m.AccountID != accountID || m.MigrationID != id || m.CopyState == "" {
		return fmt.Errorf("%w: migration %s of account %s", ErrRecordShape, id, accountID)
	}
	return nil
}

// MarkDeleteRequested sets the delete request on one record by compare-and-swap.
// Each copy writer stops at it and no executor claims the record after it.
// changed is false when the record already carried it. A record of another
// shape is refused with ErrRecordShape and nothing is written.
func (s *Store) MarkDeleteRequested(ctx context.Context, accountID, id string) (m *Migration, changed bool, err error) {
	m, err = s.UpdateMigration(ctx, accountID, id, func(cur *Migration) error {
		if err := cur.checkShape(accountID, id); err != nil {
			return err
		}
		if cur.DeleteRequested {
			return errMarked
		}
		cur.DeleteRequested = true
		return nil
	})
	if errors.Is(err, errMarked) {
		m, err = s.GetMigration(ctx, accountID, id)
		return m, false, err
	}
	return m, err == nil, err
}

// exportOpen is true while a volume export is not confirmed closed.
func (m *Migration) exportOpen() bool {
	for _, v := range m.Volumes {
		if v.ExportOpen {
			return true
		}
	}
	return false
}

// publishPending is true while an open export has no answered publish, so a
// publish request may still open it after any close.
func (m *Migration) publishPending() bool {
	for _, v := range m.Volumes {
		if v.ExportOpen && !v.PublishDone {
			return true
		}
	}
	return false
}

// claimLive is true while a holder may still write under the claim at now.
func (m *Migration) claimLive(now time.Time) bool {
	return m.ClaimNode != "" && ms(now) <= m.LeaseExpiresAt+takeoverGrace.Milliseconds()
}

// stopCloseDue is true for a delete-requested record whose holder is gone and
// that has an export to close or a copy state to end. A record with a publish
// that has no answer is not taken: the record stays as it is, for the drain.
func (m *Migration) stopCloseDue(now time.Time) bool {
	if !m.DeleteRequested || m.claimLive(now) || m.publishPending() {
		return false
	}
	return m.exportOpen() || m.CopyState == CopyClaimed || m.CopyState == CopyCopying
}

// stopClose closes the exports of a delete-requested record whose copy ended
// without a confirmed close, terminal records included. It claims the record
// with a new epoch, so each of its writes is fenced like a copy write, and no
// writer can start a publish after it. An export stays open on the record
// until its node confirms the close.
func (e *Executor) stopClose(ctx context.Context, accountID, id string) {
	start := e.now()
	claimed, err := e.Store.UpdateMigration(ctx, accountID, id, func(cur *Migration) error {
		if err := cur.checkShape(accountID, id); err != nil {
			return err
		}
		if !cur.stopCloseDue(start) {
			return errNotClaimable
		}
		cur.ClaimNode = e.NodeID
		cur.ClaimEpoch++
		cur.renew(start)
		return nil
	})
	if err != nil {
		if !errors.Is(err, errNotClaimable) && !errors.Is(err, ErrNotFound) && ctx.Err() == nil {
			slog.WarnContext(ctx, "migration copy: stop claim failed", "migrationId", id, "err", err)
		}
		return
	}
	epoch := claimed.ClaimEpoch
	held := func(cur *Migration) error {
		if err := cur.checkShape(accountID, id); err != nil {
			return err
		}
		if cur.ClaimNode != e.NodeID || cur.ClaimEpoch != epoch {
			return errLostClaim
		}
		return nil
	}
	for _, v := range claimed.Volumes {
		if !v.ExportOpen || !v.PublishDone {
			continue
		}
		if err := e.unpublish(ctx, accountID, v); err != nil {
			slog.WarnContext(ctx, "migration copy: export not confirmed closed", "migrationId", id, "volumeId", v.TargetVolumeID, "err", err)
			continue
		}
		src := v.SourceVolumeID
		_, err := e.Store.UpdateMigration(ctx, accountID, id, func(cur *Migration) error {
			if err := held(cur); err != nil {
				return err
			}
			for k := range cur.Volumes {
				if cur.Volumes[k].SourceVolumeID == src {
					cur.Volumes[k].ExportOpen, cur.Volumes[k].PublishDone = false, false
				}
			}
			cur.renew(e.now())
			return nil
		})
		if err != nil {
			slog.WarnContext(ctx, "migration copy: store export close", "migrationId", id, "err", err)
			return
		}
	}
	now := e.now()
	_, err = e.Store.UpdateMigration(ctx, accountID, id, func(cur *Migration) error {
		if err := held(cur); err != nil {
			return err
		}
		for _, v := range cur.Volumes {
			if v.ExportOpen {
				// The record keeps the claim until its lease ends; a later scan tries again.
				cur.StatusMessage = msgDeleteStopped + "; the export of volume " + v.SourceVolumeID + " is not confirmed closed"
				return nil
			}
		}
		if cur.CopyState == CopyClaimed || cur.CopyState == CopyCopying {
			if err := cur.finishFailed(msgDeleteStopped, now); err != nil {
				return err
			}
		}
		cur.ClaimNode = ""
		return nil
	})
	if err != nil && !errors.Is(err, errLostClaim) {
		slog.WarnContext(ctx, "migration copy: write stop close", "migrationId", id, "err", err)
	}
}

// unpublish asks the node that published the volume to close its export.
func (e *Executor) unpublish(ctx context.Context, accountID string, v VolumeCopy) error {
	if v.ExportNode == "" || v.TargetVolumeID == "" {
		return fmt.Errorf("the record names no export node for volume %s", v.SourceVolumeID)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	return e.Exports.Unpublish(ctx, accountID, v.TargetVolumeID, v.ExportNode)
}
