package run

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"time"
)

// SweepInterval is how often a daemon sweeps the cleanup obligations.
const SweepInterval = 15 * time.Second

// Sweeper resolves the recorded cleanup obligations. For each one it drains
// and retires the account under the operation and fence that the obligation
// names, and deletes the obligation after a clean pass. The seal stays.
type Sweeper struct {
	Retire *AccountRetire
	// Interval is the time between passes; zero is SweepInterval.
	Interval time.Duration
}

// Pass sweeps each obligation once and returns how many it resolved. An
// obligation that is not clean stays for the next pass.
func (s *Sweeper) Pass(ctx context.Context) (int, error) {
	if s.Retire == nil || s.Retire.Drain == nil || s.Retire.Drain.Sealer == nil {
		return 0, errors.New("migration sweeper is not wired")
	}
	sealer := s.Retire.Drain.Sealer
	obligations, err := sealer.Obligations(ctx)
	if err != nil {
		return 0, err
	}
	resolved := 0
	for _, o := range obligations {
		if err := ctx.Err(); err != nil {
			return resolved, err
		}
		rep, err := s.Retire.Retire(ctx, o.AccountID, o.OperationID, o.Fence)
		if err != nil {
			slog.WarnContext(ctx, "Migration sweep: retire failed; the obligation stays", "account", o.AccountID, "err", err)
			continue
		}
		if !rep.Clean {
			slog.InfoContext(ctx, "Migration sweep: account not clean yet", "account", o.AccountID, "blocked", len(rep.Blocked), "removed", rep.Removed)
			continue
		}
		if err := sealer.Resolve(ctx, o); err != nil {
			slog.WarnContext(ctx, "Migration sweep: obligation not resolved", "account", o.AccountID, "err", err)
			continue
		}
		slog.InfoContext(ctx, "Migration sweep: obligation resolved", "account", o.AccountID, "removed", rep.Removed)
		resolved++
	}
	return resolved, nil
}

// Run sweeps until ctx ends.
func (s *Sweeper) Run(ctx context.Context) {
	tick := time.NewTicker(cmp.Or(s.Interval, SweepInterval))
	defer tick.Stop()
	for {
		if _, err := s.Pass(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "Migration sweep: pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
