package run

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/nats-io/nats.go/jetstream"
)

// permitAttempts bounds the compare-and-swap tries of one permit publish.
const permitAttempts = 5

// retryByPermit requests the next apply generation of a job with a retry
// permit. It reads and writes only the permit. handled is false when the job
// has no permit, so the caller takes the path of a job without one.
func (s *Service) retryByPermit(ctx context.Context, accountID, id string, delegate RoleDelegate) (handled bool, err error) {
	e, err := s.Store.KV.Get(ctx, retryPermitKey(accountID, id))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("read the retry permit: %w", err)
	}
	p, err := decodePermit(accountID, id, e.Value())
	if err != nil {
		return true, err
	}
	if !s.roleStarts() {
		return true, capability.Refusal()
	}
	if p.State != PermitReady {
		return true, refused("migration %s is not ready to retry", id)
	}
	if delegate == nil {
		return true, capability.Refusal()
	}
	role, err := delegate(ctx, p.Role.RoleARN)
	if err != nil {
		return true, err
	}
	if role.RoleID != p.Role.RoleID {
		return true, fmt.Errorf("%w: migration %s", ErrRoleReplaced, id)
	}
	p.State = PermitRequested
	if err := s.Store.updatePermit(ctx, p, e.Revision()); err != nil {
		if isRevisionConflict(err) {
			return true, refused("migration %s changed while its role was checked; try again", id)
		}
		return true, fmt.Errorf("request the retry: %w", err)
	}
	return true, nil
}

// retryable is true for a failed apply generation whose copy is kept, so
// the next generation can use it.
func (m *Migration) retryable() bool {
	_, complete := copiedResults(m)
	return m.Role != nil && m.ApplyState == ApplyFailed && m.ApplyGen >= 1 && m.ClaimEpoch > 0 &&
		!m.DeleteRequested && m.CopyState == CopyCopied && complete
}

// publishPermit makes the permit ready for the failed generation of m. It
// writes only a permit of an earlier generation, or the idle permit of this
// one, so a stale publisher cannot touch a later generation.
func (e *Executor) publishPermit(ctx context.Context, m *Migration) error {
	if !m.retryable() || e.Admissions == nil {
		return nil
	}
	release, err := e.Admissions.Admit(ctx, m.AccountID, "retry-permit")
	if err != nil {
		return err
	}
	defer release()
	for range permitAttempts {
		p, rev, err := e.Store.getPermit(ctx, m.AccountID, m.MigrationID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if p.Gen > m.ApplyGen || (p.Gen == m.ApplyGen && p.State != PermitIdle) {
			return nil
		}
		next := &RetryPermit{AccountID: m.AccountID, MigrationID: m.MigrationID, Role: *m.Role, Gen: m.ApplyGen,
			State: PermitReady, FailedEpoch: m.ClaimEpoch}
		err = e.Store.updatePermit(ctx, next, rev)
		if err == nil || !isRevisionConflict(err) {
			return err
		}
	}
	return errors.New("the retry permit changed on each try")
}

// reconcilePermit brings the permit of a failed or queued job in line with
// the record: it publishes a lost permit, consumes a request, and moves a
// permit that a crash left at an earlier generation.
func (e *Executor) reconcilePermit(ctx context.Context, m *Migration) {
	p, rev, err := e.Store.getPermit(ctx, m.AccountID, m.MigrationID)
	if errors.Is(err, ErrNotFound) {
		return
	}
	if err != nil {
		slog.WarnContext(ctx, "migration apply: read the retry permit", "migrationId", m.MigrationID, "err", err)
		return
	}
	switch {
	case m.ApplyState == ApplyFailed && p.Gen == m.ApplyGen && p.State == PermitRequested:
		err = e.consume(ctx, p, rev)
	case m.ApplyState == ApplyFailed && (p.Gen < m.ApplyGen || (p.Gen == m.ApplyGen && p.State == PermitIdle)):
		err = e.publishPermit(ctx, m)
	case p.Gen < m.ApplyGen:
		next := &RetryPermit{AccountID: m.AccountID, MigrationID: m.MigrationID, Role: *m.Role, Gen: m.ApplyGen, State: PermitIdle}
		err = e.Store.updatePermit(ctx, next, rev)
	}
	if err != nil && !errors.Is(err, errNotClaimable) && ctx.Err() == nil {
		slog.WarnContext(ctx, "migration apply: reconcile the retry permit", "migrationId", m.MigrationID, "err", err)
	}
}

// consume queues the next generation once for a requested permit. The record
// is the authority: it moves only from the failed generation and epoch that
// the permit names. The permit then moves to idle at the next generation.
func (e *Executor) consume(ctx context.Context, p *RetryPermit, rev uint64) error {
	if e.Admissions == nil {
		return nil
	}
	release, err := e.Admissions.Admit(ctx, p.AccountID, "apply")
	if err != nil {
		return err
	}
	defer release()
	_, err = e.Store.UpdateMigration(ctx, p.AccountID, p.MigrationID, func(cur *Migration) error {
		if !cur.retryable() || cur.ApplyGen != p.Gen || cur.ClaimEpoch != p.FailedEpoch || *cur.Role != p.Role {
			return fmt.Errorf("%w: the record does not match the retry permit", errNotClaimable)
		}
		cur.ApplyState, cur.ApplyGen = ApplyQueued, p.Gen+1
		cur.Status, cur.StatusMessage, cur.FinishedAt = StatusRunning, "Waiting for a node to apply", 0
		return nil
	})
	if err != nil {
		return err
	}
	next := &RetryPermit{AccountID: p.AccountID, MigrationID: p.MigrationID, Role: p.Role, Gen: p.Gen + 1, State: PermitIdle}
	return e.Store.updatePermit(ctx, next, rev)
}
