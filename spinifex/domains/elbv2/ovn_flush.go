package elbv2

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	otelsetup "github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/nats-io/nats.go/jetstream"
)

const (
	// KeyPrefixNLBFlush is the key prefix of the pending conntrack flushes.
	KeyPrefixNLBFlush = "nlbflush."

	attrDeregistrationTermination = "deregistration_delay.connection_termination.enabled"
	attrUnhealthyTermination      = "target_health_state.unhealthy.connection_termination.enabled"

	flushReasonDeregistered = "deregistered"
	flushReasonUnhealthy    = "unhealthy"

	// nlbFlushBound is how long a pending flush may wait before the leader
	// drops it.
	nlbFlushBound = 15 * time.Minute
)

// nlbFlushPending is the obligation to flush the connections of one target
// that a network load balancer stopped serving. Generation is zero until the
// intent that no longer holds the target is stored. A deregistered target
// keeps the flows of the intent that served it and waits for NotBefore.
type nlbFlushPending struct {
	LoadBalancerID string                   `json:"load_balancer_id"`
	VpcID          string                   `json:"vpc_id"`
	TargetGroupID  string                   `json:"target_group_id"`
	TargetIP       string                   `json:"target_ip"`
	TargetPort     int                      `json:"target_port"`
	Reason         string                   `json:"reason"`
	CreatedAt      time.Time                `json:"created_at"`
	Generation     uint64                   `json:"generation"`
	Served         bool                     `json:"served,omitempty"`
	Flows          []networkv1.NLBFlushFlow `json:"flows,omitempty"`
	NotBefore      time.Time                `json:"not_before,omitzero"`
}

var flushTokenReplacer = strings.NewReplacer(".", "-", ":", "-")

// nlbFlushKey names the pending flush of one target of one group at one
// load balancer. It is empty when the parts are not a valid KV key.
func nlbFlushKey(lbID, tgID, ip string, port int) string {
	key := KeyPrefixNLBFlush + lbID + "." + tgID + "." + flushTokenReplacer.Replace(ip) + "-" + strconv.Itoa(port)
	if !kvstore.ValidLiteralKVKey(key) {
		return ""
	}
	return key
}

func nlbFlushLBPrefix(lbID string) string { return KeyPrefixNLBFlush + lbID + "." }

// targetGroupAttr returns an attribute of the group over its protocol default.
func targetGroupAttr(tg *TargetGroupRecord, key string) string {
	if v, ok := tg.Attributes[key]; ok {
		return v
	}
	return DefaultTargetGroupAttributes(tg.Protocol, tg.TargetType)[key]
}

// effectiveTargetPort is the port a target serves: its own or the group's.
func effectiveTargetPort(tg *TargetGroupRecord, t Target) int {
	if t.Port != 0 {
		return int(t.Port)
	}
	return int(tg.Port)
}

func canonicalIP(ip string) string {
	if a, err := netip.ParseAddr(ip); err == nil {
		return a.String()
	}
	return ip
}

// putFlushPending writes the pending flush of one target for one load
// balancer, over any earlier one. Leadership is confirmed first.
func (r *nlbIntentReconciler) putFlushPending(ctx context.Context, lb *LoadBalancerRecord, tg *TargetGroupRecord, t Target, reason string) error {
	ip := canonicalIP(t.PrivateIP)
	port := effectiveTargetPort(tg, t)
	key := nlbFlushKey(lb.LoadBalancerID, tg.TargetGroupID, ip, port)
	if key == "" {
		return fmt.Errorf("pending flush of %s:%d is not a KV key", ip, port)
	}
	rec := nlbFlushPending{
		LoadBalancerID: lb.LoadBalancerID, VpcID: lb.VpcId, TargetGroupID: tg.TargetGroupID,
		TargetIP: ip, TargetPort: port, Reason: reason, CreatedAt: r.svc.clockNow().UTC(),
	}
	return r.writeFlushPending(ctx, key, rec)
}

func (r *nlbIntentReconciler) writeFlushPending(ctx context.Context, key string, rec nlbFlushPending) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode pending flush: %w", err)
	}
	if err := r.confirm(ctx); err != nil {
		return fmt.Errorf("leadership not confirmed: %w", err)
	}
	put := r.putFlush
	if put == nil {
		put = func(ctx context.Context, key string, data []byte) error {
			_, err := r.svc.store.kv.Put(ctx, key, data)
			return err
		}
	}
	if err := put(ctx, key, data); err != nil {
		return fmt.Errorf("write pending flush %s: %w", key, err)
	}
	return nil
}

func (r *nlbIntentReconciler) deleteFlushPending(ctx context.Context, key string) error {
	if err := r.confirm(ctx); err != nil {
		return fmt.Errorf("leadership not confirmed: %w", err)
	}
	if err := r.svc.store.kv.Delete(ctx, key); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
		return fmt.Errorf("delete pending flush %s: %w", key, err)
	}
	return nil
}

type storedFlushPending struct {
	nlbFlushPending

	key string
}

// listFlushPendings reads the pending flushes whose key starts with prefix,
// from the stream leader.
func (r *nlbIntentReconciler) listFlushPendings(ctx context.Context, prefix string) ([]storedFlushPending, error) {
	st := r.svc.store
	lister, err := st.kv.ListKeysFiltered(ctx, prefix+">")
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("list keys: %w", err)
	}
	var keys []string
	for key := range lister.Keys() {
		keys = append(keys, key)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	slices.Sort(keys)
	var out []storedFlushPending
	for _, key := range keys {
		entry, err := st.pointGet(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", key, err)
		}
		var rec nlbFlushPending
		if err := json.Unmarshal(entry.Value(), &rec); err != nil {
			slog.WarnContext(ctx, "ELBv2 NLB pending flush is not readable", "key", key, "err", err)
			continue
		}
		out = append(out, storedFlushPending{key: key, nlbFlushPending: rec})
	}
	return out, nil
}

// intentServes reports whether any listener of the intent for the group has
// the target among its backends.
func intentServes(in networkv1.NLBIntent, tgID, ip string, port int) bool {
	for _, m := range in.Mappings {
		for _, l := range m.Listeners {
			if l.TargetGroupID != tgID {
				continue
			}
			if slices.Contains(l.Backends, networkv1.NLBBackend{IP: ip, Port: port}) {
				return true
			}
		}
	}
	return false
}

// flushFlowsFor lists the flows that reached the target through the listeners
// of the intent for its group, on the private and the public VIP.
func flushFlowsFor(in networkv1.NLBIntent, p nlbFlushPending) []networkv1.NLBFlushFlow {
	var out []networkv1.NLBFlushFlow
	for _, m := range in.Mappings {
		for _, vip := range []string{m.PrivateVIP, m.PublicVIP} {
			if vip == "" {
				continue
			}
			for _, l := range m.Listeners {
				if l.TargetGroupID != p.TargetGroupID {
					continue
				}
				out = append(out, networkv1.NLBFlushFlow{
					VIP: vip, Port: l.Port, Protocol: l.Protocol, TargetIP: p.TargetIP, TargetPort: p.TargetPort,
				})
			}
		}
	}
	return sortFlushFlows(out)
}

func sortFlushFlows(flows []networkv1.NLBFlushFlow) []networkv1.NLBFlushFlow {
	slices.SortFunc(flows, func(a, b networkv1.NLBFlushFlow) int {
		return cmp.Or(cmp.Compare(a.VIP, b.VIP), cmp.Compare(a.Port, b.Port), cmp.Compare(a.Protocol, b.Protocol),
			cmp.Compare(a.TargetIP, b.TargetIP), cmp.Compare(a.TargetPort, b.TargetPort))
	})
	return slices.Compact(flows)
}

// failOpenServes reports whether fail open still serves the unhealthy target
// of the pending flush: the group still holds it unhealthy, registered before
// the flush was recorded.
func failOpenServes(p nlbFlushPending, tgs map[string]*TargetGroupRecord) bool {
	if p.Reason != flushReasonUnhealthy {
		return false
	}
	for _, tg := range tgs {
		if tg == nil || tg.TargetGroupID != p.TargetGroupID {
			continue
		}
		for _, t := range tg.Targets {
			if canonicalIP(t.PrivateIP) == p.TargetIP && effectiveTargetPort(tg, t) == p.TargetPort {
				return t.HealthState == TargetHealthUnhealthy && !t.RegisteredAt.After(p.CreatedAt)
			}
		}
	}
	return false
}

// resolveFlushes settles the unresolved pending flushes of lb against the
// stored intent at generation gen. A target the intent still serves is never
// flushed. A target fail open serves keeps its pending until it leaves.
func (r *nlbIntentReconciler) resolveFlushes(ctx context.Context, lb *LoadBalancerRecord, gen uint64, intent networkv1.NLBIntent, tgs map[string]*TargetGroupRecord) error {
	pend, err := r.listFlushPendings(ctx, nlbFlushLBPrefix(lb.LoadBalancerID))
	if err != nil {
		return err
	}
	now := r.svc.clockNow().UTC()
	for _, p := range pend {
		if p.Generation != 0 {
			if gen <= p.Generation || !intentServes(intent, p.TargetGroupID, p.TargetIP, p.TargetPort) {
				continue
			}
			// A newer intent serves the target again, so its connections stay.
			if failOpenServes(p.nlbFlushPending, tgs) {
				p.Generation, p.Flows, p.Served = 0, nil, true
				if err := r.writeFlushPending(ctx, p.key, p.nlbFlushPending); err != nil {
					return err
				}
				continue
			}
			if err := r.deleteFlushPending(ctx, p.key); err != nil {
				return err
			}
			continue
		}
		if now.Before(p.NotBefore) {
			continue
		}
		if intentServes(intent, p.TargetGroupID, p.TargetIP, p.TargetPort) {
			if failOpenServes(p.nlbFlushPending, tgs) {
				if p.Served {
					continue
				}
				p.Served = true
				if err := r.writeFlushPending(ctx, p.key, p.nlbFlushPending); err != nil {
					return err
				}
				continue
			}
			if err := r.deleteFlushPending(ctx, p.key); err != nil {
				return err
			}
			continue
		}
		flows := p.Flows
		if len(flows) == 0 {
			flows = flushFlowsFor(intent, p.nlbFlushPending)
		}
		if len(flows) == 0 {
			if err := r.deleteFlushPending(ctx, p.key); err != nil {
				return err
			}
			continue
		}
		p.Generation, p.Flows, p.Served = gen, flows, false
		if err := r.writeFlushPending(ctx, p.key, p.nlbFlushPending); err != nil {
			return err
		}
	}
	return nil
}

// publishFlushes sends the flush requests that are due. A pending waits until
// vpcd has applied a generation without the target and recorded an nb_cfg for
// it. live holds the IDs of the live OVN load balancers.
func (r *nlbIntentReconciler) publishFlushes(ctx context.Context, live map[string]bool) {
	pend, err := r.listFlushPendings(ctx, KeyPrefixNLBFlush)
	if err != nil {
		slog.WarnContext(ctx, "ELBv2 NLB flush pass: failed to list pending flushes", "err", err)
		return
	}
	now := r.svc.clockNow().UTC()
	byLB := map[string][]storedFlushPending{}
	var order []string
	for _, p := range pend {
		if _, ok := byLB[p.LoadBalancerID]; !ok {
			order = append(order, p.LoadBalancerID)
		}
		byLB[p.LoadBalancerID] = append(byLB[p.LoadBalancerID], p)
	}
	for _, lbID := range order {
		group := byLB[lbID]
		if !live[lbID] {
			for _, p := range group {
				slog.InfoContext(ctx, "ELBv2 NLB pending flush dropped: load balancer is not a live OVN load balancer", "lbId", lbID, "tgId", p.TargetGroupID)
				if err := r.deleteFlushPending(ctx, p.key); err != nil {
					slog.DebugContext(ctx, "ELBv2 NLB flush pass stopped", "err", err)
					return
				}
			}
			continue
		}
		applied, haveApplied := r.readApplied(ctx, lbID)
		var due []storedFlushPending
		for _, p := range group {
			ready := haveApplied && p.Generation > 0 && applied.VpcID == p.VpcID &&
				!applied.Absent && applied.Generation >= p.Generation && applied.NbCfg != 0
			if ready {
				due = append(due, p)
				continue
			}
			start := p.CreatedAt
			if p.NotBefore.After(start) {
				start = p.NotBefore
			}
			age := now.Sub(start)
			if age < nlbFlushBound {
				continue
			}
			level := slog.LevelWarn
			if p.Served {
				level = slog.LevelInfo
			}
			slog.Log(ctx, level, "ELBv2 NLB pending flush dropped at the bound",
				"lbId", lbID, "tgId", p.TargetGroupID, "target", p.TargetIP+":"+strconv.Itoa(p.TargetPort),
				"reason", p.Reason, "age_ms", otelsetup.Millis(age))
			if err := r.deleteFlushPending(ctx, p.key); err != nil {
				slog.DebugContext(ctx, "ELBv2 NLB flush pass stopped", "err", err)
				return
			}
		}
		if len(due) == 0 {
			continue
		}
		var flows []networkv1.NLBFlushFlow
		for _, p := range due {
			flows = append(flows, p.Flows...)
		}
		msg := networkv1.NLBFlush{
			FormatVersion: networkv1.NLBFlushFormatVersion, VpcID: due[0].VpcID, LoadBalancerID: lbID,
			NbCfg: applied.NbCfg, Flows: sortFlushFlows(flows),
		}
		if r.svc.nc == nil {
			if !r.noFlushConn {
				r.noFlushConn = true
				slog.WarnContext(ctx, "ELBv2 NLB flush pass: no NATS connection; pending flushes are kept")
			}
			continue
		}
		data, err := json.Marshal(msg)
		if err != nil {
			slog.WarnContext(ctx, "ELBv2 NLB flush not sent: encode failed", "lbId", lbID, "err", err)
			continue
		}
		if err := r.confirm(ctx); err != nil {
			slog.DebugContext(ctx, "ELBv2 NLB flush pass stopped: leadership not confirmed", "err", err)
			return
		}
		if err := r.svc.nc.Publish(networkv1.NLBFlushSubject, data); err != nil {
			slog.WarnContext(ctx, "ELBv2 NLB flush not sent; kept for the next pass", "lbId", lbID, "err", err)
			continue
		}
		slog.InfoContext(ctx, "ELBv2 NLB flush sent", "lbId", lbID, "nb_cfg", msg.NbCfg, "flows", len(msg.Flows))
		for _, p := range due {
			if err := r.deleteFlushPending(ctx, p.key); err != nil {
				slog.DebugContext(ctx, "ELBv2 NLB flush pass stopped", "err", err)
				return
			}
		}
	}
}

// readApplied reads the applied record of a load balancer from the stream
// leader. ok is false when none is usable.
func (r *nlbIntentReconciler) readApplied(ctx context.Context, lbID string) (networkv1.NLBApplied, bool) {
	entry, err := r.svc.store.appliedGet(ctx, lbID)
	if err != nil {
		if !errors.Is(err, jetstream.ErrKeyNotFound) {
			slog.WarnContext(ctx, "ELBv2 NLB flush pass: failed to read applied record", "lbId", lbID, "err", err)
		}
		return networkv1.NLBApplied{}, false
	}
	a, err := networkv1.DecodeNLBApplied(entry.Value())
	if err != nil {
		slog.WarnContext(ctx, "ELBv2 NLB flush pass: applied record is not readable", "lbId", lbID, "err", err)
		return networkv1.NLBApplied{}, false
	}
	return a, true
}

// recordDrainFlushes writes the pending flush of each draining target of each
// live OVN load balancer whose group asks for connection termination. The flows
// come from the stored intent, which still serves the target on the listeners
// it had at deregistration. It returns the load balancers and groups whose
// pendings were not all written, so the pass keeps their intent and targets.
func (r *nlbIntentReconciler) recordDrainFlushes(ctx context.Context, lbs []*LoadBalancerRecord, listeners []*ListenerRecord) (failedLBs, failedTGs map[string]bool) {
	failedLBs, failedTGs = map[string]bool{}, map[string]bool{}
	st := r.svc.store
	now := r.svc.clockNow().UTC()
	groups := map[string]*TargetGroupRecord{}
	for _, lb := range lbs {
		if !isOVNNetworkLB(lb) || lb.State == StateDeleting {
			continue
		}
		var stored networkv1.NLBIntent
		entry, err := st.intentGet(ctx, lb.LoadBalancerID)
		switch {
		case err == nil:
			if stored, err = networkv1.DecodeNLBIntent(entry.Value()); err != nil {
				slog.WarnContext(ctx, "ELBv2 NLB intent pass: stored intent is not readable", "lbId", lb.LoadBalancerID, "err", err)
				failedLBs[lb.LoadBalancerID] = true
				continue
			}
		case !errors.Is(err, jetstream.ErrKeyNotFound):
			slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to read stored intent", "lbId", lb.LoadBalancerID, "err", err)
			failedLBs[lb.LoadBalancerID] = true
			continue
		}
		var ids []string
		for _, m := range stored.Mappings {
			for _, l := range m.Listeners {
				ids = append(ids, l.TargetGroupID)
			}
		}
		for _, l := range listeners {
			if l.LoadBalancerArn == lb.LoadBalancerArn {
				ids = append(ids, listenerTargetGroupIDs(l)...)
			}
		}
		slices.Sort(ids)
		for _, tgID := range slices.Compact(ids) {
			tg, seen := groups[tgID]
			if !seen {
				if tg, err = st.GetTargetGroup(ctx, tgID); err != nil {
					slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to read target group", "tgId", tgID, "err", err)
					failedLBs[lb.LoadBalancerID], failedTGs[tgID] = true, true
					continue
				}
				groups[tgID] = tg
			}
			if tg == nil || targetGroupAttr(tg, attrDeregistrationTermination) != "true" {
				continue
			}
			for _, t := range tg.Targets {
				if t.HealthState != TargetHealthDraining || t.PrivateIP == "" {
					continue
				}
				if err := r.recordDrainFlush(ctx, lb, tg, t, stored, now); err != nil {
					slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to record pending flush; intent and target kept", "lbId", lb.LoadBalancerID, "tgId", tgID, "err", err)
					failedLBs[lb.LoadBalancerID], failedTGs[tgID] = true, true
				}
			}
		}
	}
	return failedLBs, failedTGs
}

// recordDrainFlush writes the pending flush of one draining target unless one
// for this drain exists. A stored intent that no longer serves the target
// gives no flows, so the target is not flushed.
func (r *nlbIntentReconciler) recordDrainFlush(ctx context.Context, lb *LoadBalancerRecord, tg *TargetGroupRecord, t Target, stored networkv1.NLBIntent, now time.Time) error {
	ip := canonicalIP(t.PrivateIP)
	port := effectiveTargetPort(tg, t)
	key := nlbFlushKey(lb.LoadBalancerID, tg.TargetGroupID, ip, port)
	if key == "" {
		return fmt.Errorf("pending flush of %s:%d is not a KV key", ip, port)
	}
	notBefore := t.DeregisteredAt.Add(deregistrationDelay(tg)).UTC()
	var cur nlbFlushPending
	entry, err := r.svc.store.pointGet(ctx, key)
	exists := err == nil
	switch {
	case exists:
		if json.Unmarshal(entry.Value(), &cur) == nil && cur.Reason == flushReasonDeregistered && cur.NotBefore.Equal(notBefore) {
			return nil
		}
	case !errors.Is(err, jetstream.ErrKeyNotFound):
		return fmt.Errorf("read %s: %w", key, err)
	}
	rec := nlbFlushPending{
		LoadBalancerID: lb.LoadBalancerID, VpcID: lb.VpcId, TargetGroupID: tg.TargetGroupID,
		TargetIP: ip, TargetPort: port, Reason: flushReasonDeregistered, CreatedAt: now, NotBefore: notBefore,
	}
	if intentServes(stored, tg.TargetGroupID, ip, port) {
		if rec.Flows = flushFlowsFor(stored, rec); len(rec.Flows) == 0 {
			return nil
		}
		return r.writeFlushPending(ctx, key, rec)
	}
	if exists || r.unflushedDrains[key] {
		return nil
	}
	if r.unflushedDrains == nil {
		r.unflushedDrains = map[string]bool{}
	}
	r.unflushedDrains[key] = true
	slog.WarnContext(ctx, "ELBv2 NLB draining target is not in the stored intent; its connections are not flushed",
		"lbId", lb.LoadBalancerID, "tgId", tg.TargetGroupID, "target", ip+":"+strconv.Itoa(port))
	return nil
}
