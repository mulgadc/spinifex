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
// deregistration delay has passed. When the group asks for connection
// termination, it first records a pending flush for each OVN load balancer
// that uses the group. Gateway targets have their own reaper.
func (r *nlbIntentReconciler) expireDrained(ctx context.Context, users map[string][]*LoadBalancerRecord) {
	st := r.svc.store
	now := r.svc.clockNow().UTC()
	tgs, err := st.ListTargetGroups(ctx)
	if err != nil {
		slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to list target groups", "err", err)
		return
	}
	for _, tg := range tgs {
		if tg == nil || !networkTargetProtocol(tg.Protocol) {
			continue
		}
		if !slices.ContainsFunc(tg.Targets, func(t Target) bool { return drained(t, deregistrationDelay(tg), now) }) {
			continue
		}
		if err := r.confirm(ctx); err != nil {
			slog.DebugContext(ctx, "ELBv2 NLB intent pass: drain expiry stopped: leadership not confirmed", "err", err)
			return
		}
		if err := r.flushDrainedTargets(ctx, tg, users[tg.TargetGroupID], now); err != nil {
			slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to record pending flush; target kept", "tgId", tg.TargetGroupID, "err", err)
			continue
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
