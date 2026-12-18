package run

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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
// migration, or has no copy state that this build knows, so no drain writes it.
var ErrRecordShape = errors.New("the record does not match its key or is not a supported record")

// checkShape refuses a record whose payload names another account or
// migration than its key, or whose copy or apply state this build does not know.
func (m *Migration) checkShape(accountID, id string) error {
	known := slices.Contains([]string{CopyRequested, CopyClaimed, CopyCopying, CopyCopied, CopyFailed}, m.CopyState)
	if m.AccountID != accountID || m.MigrationID != id || !known {
		return fmt.Errorf("%w: migration %s of account %s", ErrRecordShape, id, accountID)
	}
	applyKnown := slices.Contains([]string{"", ApplyClaimed, ApplyFailed, ApplyHeld, ApplyQueued, ApplyDone}, m.ApplyState)
	if !applyKnown || (m.ApplyState != "" && (m.Role == nil || m.ApplyGen < 1)) {
		return fmt.Errorf("%w: apply state %q of migration %s", ErrRecordShape, m.ApplyState, id)
	}
	if err := m.checkPointers(accountID, id); err != nil {
		return err
	}
	if m.Role != nil {
		return m.Role.check(accountID, id)
	}
	return nil
}

// MarkDeleteRequested sets the delete request on one record by compare-and-swap.
// Each copy writer stops at it and no executor claims the record after it.
// changed is false when the record already carried it. A record of another
// shape is refused with ErrRecordShape and nothing is written.
func (s *Store) MarkDeleteRequested(ctx context.Context, accountID, id string) (m *Migration, changed bool, err error) {
	m, err = s.updateRecord(ctx, accountID, id, func(cur *Migration) error {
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

// stopCloseDue is true for a delete-requested copy whose holder is gone and
// that has no open export. A record with an open export stays as it is, as no
// close of it can be proven.
func (m *Migration) stopCloseDue(now time.Time) bool {
	if !m.DeleteRequested || m.claimLive(now) || m.exportOpen() {
		return false
	}
	return m.CopyState == CopyClaimed || m.CopyState == CopyCopying
}

// stopClose ends a delete-requested copy whose holder is gone. One write moves
// the epoch, so the old holder can write nothing more, and ends the copy. It
// holds no admission, so it writes no status after the record.
func (e *Executor) stopClose(ctx context.Context, accountID, id string) {
	_, err := e.Store.updateRecord(ctx, accountID, id, func(cur *Migration) error {
		if err := cur.checkShape(accountID, id); err != nil {
			return err
		}
		now := e.now()
		if !cur.stopCloseDue(now) {
			return errNotClaimable
		}
		if err := cur.finishFailed(msgDeleteStopped, now); err != nil {
			return err
		}
		cur.ClaimNode = ""
		cur.ClaimEpoch++
		return nil
	})
	if err != nil && !errors.Is(err, errNotClaimable) && !errors.Is(err, ErrNotFound) && ctx.Err() == nil {
		slog.WarnContext(ctx, "migration copy: stop close failed", "migrationId", id, "err", err)
	}
}
