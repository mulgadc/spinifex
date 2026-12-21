package elbv2

import (
	"context"
	"errors"
	"log/slog"
	"slices"
)

// networkTargetProtocol reports whether a target group of protocol can serve
// a network load balancer.
func networkTargetProtocol(protocol string) bool {
	switch protocol {
	case ProtocolTCP, ProtocolUDP, ProtocolTCPUDP, ProtocolTLS:
		return true
	}
	return false
}

// expireDrained removes each draining target of a network target group whose
// deregistration delay has passed. A group in keep has a pending flush that
// is not written yet, so its targets stay. Gateway targets have their own reaper.
func (r *nlbIntentReconciler) expireDrained(ctx context.Context, keep map[string]bool) {
	st := r.svc.store
	now := r.svc.clockNow().UTC()
	tgs, err := st.ListTargetGroups(ctx)
	if err != nil {
		slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to list target groups", "err", err)
		return
	}
	for _, tg := range tgs {
		if tg == nil || !networkTargetProtocol(tg.Protocol) || keep[tg.TargetGroupID] {
			continue
		}
		if !slices.ContainsFunc(tg.Targets, func(t Target) bool { return drained(t, deregistrationDelay(tg), now) }) {
			continue
		}
		if err := r.confirm(ctx); err != nil {
			slog.DebugContext(ctx, "ELBv2 NLB intent pass: drain expiry stopped: leadership not confirmed", "err", err)
			return
		}
		_, err := st.UpdateTargetGroup(ctx, tg.TargetGroupID, func(rec *TargetGroupRecord) (bool, error) {
			delay := deregistrationDelay(rec)
			kept := slices.DeleteFunc(slices.Clone(rec.Targets), func(t Target) bool { return drained(t, delay, now) })
			changed := len(kept) != len(rec.Targets)
			rec.Targets = kept
			return changed, nil
		})
		if err != nil && !errors.Is(err, ErrTargetGroupNotFound) {
			slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to remove drained targets", "tgId", tg.TargetGroupID, "err", err)
		}
	}
}
