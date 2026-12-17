package elbv2

import (
	"context"
	"log/slog"
	"maps"
	"strconv"
	"time"
)

// deregistrationDelay is the drain time of a deregistered gateway target.
func deregistrationDelay(tg *TargetGroupRecord) time.Duration {
	attrs := DefaultTargetGroupAttributes(tg.Protocol, tg.TargetType)
	maps.Copy(attrs, tg.Attributes)
	n, err := strconv.Atoi(attrs[attrDeregistrationDelay])
	if err != nil {
		n = gwlbDefaultDeregistrationDelay
	}
	return time.Duration(n) * time.Second
}

// drained reports whether a draining gateway target is past its delay.
func drained(tg *TargetGroupRecord, t Target, now time.Time) bool {
	return t.HealthState == TargetHealthDraining && now.Sub(t.DeregisteredAt) >= deregistrationDelay(tg)
}

// expireDrainedTargets removes each draining gateway target whose
// deregistration delay has passed. Nodes converge from their heartbeat.
func (s *ELBv2ServiceImpl) expireDrainedTargets(ctx context.Context, now time.Time) {
	tgs, err := s.store.ListTargetGroups(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "ELBv2 lifecycle reaper: failed to list target groups", "err", err)
		return
	}
	for _, tg := range tgs {
		if tg == nil || tg.Protocol != ProtocolGENEVE || !hasDrained(tg, now) {
			continue
		}
		_, err := s.updateTargetGroupCAS(ctx, tg.TargetGroupArn, tg.AccountID, "expireDrainedTargets", func(rec *TargetGroupRecord) (bool, error) {
			kept := rec.Targets[:0:0]
			for _, t := range rec.Targets {
				if !drained(rec, t, now) {
					kept = append(kept, t)
				}
			}
			changed := len(kept) != len(rec.Targets)
			rec.Targets = kept
			return changed, nil
		})
		if err != nil {
			slog.ErrorContext(ctx, "ELBv2 lifecycle reaper: failed to remove drained targets", "arn", tg.TargetGroupArn, "err", err)
		}
	}
}

func hasDrained(tg *TargetGroupRecord, now time.Time) bool {
	for _, t := range tg.Targets {
		if drained(tg, t, now) {
			return true
		}
	}
	return false
}
