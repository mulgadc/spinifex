package elbv2

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	lbagent "github.com/mulgadc/spinifex/spinifex/agents/elbv2"
)

// healthChecker processes target health reports from LB agents pushed via
// LBAgentHeartbeat, mapping backend statuses back to targets in the store.
type healthChecker struct {
	store *Store

	// onChanged, when set, is called with the IDs of target groups whose
	// target states were just persisted, so load balancers can re-render.
	onChanged func(ctx context.Context, tgIDs []string)

	mu       sync.Mutex
	counters map[string]*targetCounter // key: "tgID:targetId:port"
}

// targetCounter tracks consecutive pass/fail counts for threshold logic.
type targetCounter struct {
	consecutiveHealthy   int64
	consecutiveUnhealthy int64
}

func newHealthChecker(store *Store) *healthChecker {
	return &healthChecker{
		store:    store,
		counters: make(map[string]*targetCounter),
	}
}

// handleHealthReportDirect processes a health report without a JSON round-trip.
func (hc *healthChecker) handleHealthReportDirect(ctx context.Context, report lbagent.HealthReport) {
	if len(report.Servers) == 0 {
		return
	}

	// Build a map of HAProxy server name → UP/DOWN status
	serverUp := make(map[string]bool, len(report.Servers))
	for _, srv := range report.Servers {
		serverUp[srv.Server] = srv.Status == "UP"
	}

	// Look up target groups for this LB; fall back to all TGs if LBID is missing.
	var tgs []*TargetGroupRecord
	var err error
	if report.LBID != "" {
		tgs, err = hc.store.TargetGroupsForLB(ctx, report.LBID)
	} else {
		tgs, err = hc.store.ListTargetGroups(ctx)
	}
	if err != nil {
		slog.WarnContext(ctx, "healthChecker: failed to list target groups", "lbId", report.LBID, "err", err)
		return
	}

	// An OVN load balancer has its own writer of target state.
	ovn, err := hc.store.ovnServedTargetGroups(ctx)
	if err != nil {
		slog.WarnContext(ctx, "healthChecker: failed to find target groups of OVN load balancers", "lbId", report.LBID, "err", err)
		return
	}
	tgs = slices.DeleteFunc(tgs, func(tg *TargetGroupRecord) bool { return ovn[tg.TargetGroupID] })

	// Collect changed TGs under the lock; persist outside to avoid holding it across KV I/O.
	hc.mu.Lock()
	var changedTGs []*TargetGroupRecord
	var staleTGs []string
	for _, tg := range tgs {
		changed := false
		stale := false
		for i := range tg.Targets {
			target := &tg.Targets[i]

			if target.PrivateIP == "" || target.HealthState == TargetHealthDraining {
				continue
			}

			healthy, exists := serverUp[targetServerName(tg, *target)]
			if !exists {
				// An agent still on a config rendered before names carried the
				// port reports the bare instance name; re-render so it converges.
				if _, legacy := serverUp[sanitizeName("srv", target.Id)]; legacy {
					stale = true
				}
				continue
			}

			key := fmt.Sprintf("%s:%s:%d", tg.TargetGroupID, target.Id, resolvedTargetPort(tg, *target))
			ctr, ok := hc.counters[key]
			if !ok {
				ctr = &targetCounter{}
				hc.counters[key] = ctr
			}

			if healthy {
				ctr.consecutiveHealthy++
				ctr.consecutiveUnhealthy = 0
			} else {
				ctr.consecutiveUnhealthy++
				ctr.consecutiveHealthy = 0
			}

			newState, newDesc := evaluateHealth(target.HealthState, ctr, tg.HealthCheck)
			if newState != target.HealthState {
				slog.InfoContext(ctx, "Target health changed",
					"targetId", target.Id,
					"from", target.HealthState,
					"to", newState,
				)
				target.HealthState = newState
				target.HealthDesc = newDesc
				changed = true
			}
		}

		if changed {
			changedTGs = append(changedTGs, tg)
		} else if stale {
			staleTGs = append(staleTGs, tg.TargetGroupID)
		}
	}
	hc.mu.Unlock()

	if len(staleTGs) > 0 && hc.onChanged != nil {
		hc.onChanged(ctx, staleTGs)
	}

	// Apply the new states field-by-field under CAS. A whole-record Put here
	// would discard any target registered since this scan read the group, which
	// is the one write on this key that runs on its own schedule.
	var persisted []string
	for _, tg := range changedTGs {
		states := make(map[string]Target, len(tg.Targets))
		for _, t := range tg.Targets {
			states[targetKey(t.Id, t.Port)] = t
		}
		_, err := hc.store.UpdateTargetGroup(ctx, tg.TargetGroupID, applyHealthStates(states))
		if err != nil && !errors.Is(err, ErrTargetGroupNotFound) {
			slog.ErrorContext(ctx, "healthChecker: failed to persist target group", "tgId", tg.TargetGroupID, "err", err)
			continue
		}
		if err == nil {
			persisted = append(persisted, tg.TargetGroupID)
		}
	}
	if len(persisted) > 0 && hc.onChanged != nil {
		hc.onChanged(ctx, persisted)
	}
}

// applyHealthStates writes the scanned states onto the stored targets. A
// target deregistered since the scan keeps draining.
func applyHealthStates(states map[string]Target) func(*TargetGroupRecord) (bool, error) {
	return func(rec *TargetGroupRecord) (bool, error) {
		changed := false
		for i := range rec.Targets {
			cur := &rec.Targets[i]
			want, ok := states[targetKey(cur.Id, cur.Port)]
			if !ok || cur.HealthState == want.HealthState || cur.HealthState == TargetHealthDraining {
				continue
			}
			cur.HealthState = want.HealthState
			cur.HealthDesc = want.HealthDesc
			changed = true
		}
		return changed, nil
	}
}

// targetServerName is the agent-side server name of one target. It carries the
// port, so one instance registered on two ports has two independent health states.
func targetServerName(tg *TargetGroupRecord, t Target) string {
	return fmt.Sprintf("%s_%d", sanitizeName("srv", t.Id), resolvedTargetPort(tg, t))
}

// resolvedTargetPort returns the target's port, or the group port when unset.
func resolvedTargetPort(tg *TargetGroupRecord, t Target) int64 {
	if t.Port == 0 {
		return tg.Port
	}
	return t.Port
}

// evaluateHealth applies threshold logic to determine a target's new state.
// From "initial", one healthy probe transitions to healthy (AWS fast-start);
// from "healthy"/"unhealthy", full threshold counts are required.
func evaluateHealth(current string, ctr *targetCounter, cfg HealthCheckConfig) (string, string) {
	healthyThreshold := cfg.HealthyThreshold
	if healthyThreshold == 0 {
		healthyThreshold = DefaultHealthyThreshold
	}
	unhealthyThreshold := cfg.UnhealthyThreshold
	if unhealthyThreshold == 0 {
		unhealthyThreshold = DefaultUnhealthyThreshold
	}

	switch current {
	case TargetHealthInitial:
		if ctr.consecutiveHealthy >= 1 {
			return TargetHealthHealthy, "Target is healthy"
		}
		if ctr.consecutiveUnhealthy >= unhealthyThreshold {
			return TargetHealthUnhealthy, "Health check failed"
		}
		return current, "Target registration is in progress"

	case TargetHealthHealthy:
		if ctr.consecutiveUnhealthy >= unhealthyThreshold {
			return TargetHealthUnhealthy, "Health check failed"
		}
		return current, "Target is healthy"

	case TargetHealthUnhealthy:
		if ctr.consecutiveHealthy >= healthyThreshold {
			return TargetHealthHealthy, "Target is healthy"
		}
		return current, "Health check failed"

	default:
		return current, ""
	}
}

// removeTarget cleans up counters for a deregistered target.
func (hc *healthChecker) removeTarget(tgID, targetId string, port int64) {
	hc.mu.Lock()
	defer hc.mu.Unlock()
	delete(hc.counters, fmt.Sprintf("%s:%s:%d", tgID, targetId, port))
}
