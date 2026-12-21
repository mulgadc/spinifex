package elbv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// KeyPrefixDependency indexes the subnets, security groups and target groups
// that OVN network load balancers use, so a check reads only its subject's keys.
// A key is idx.<kind>.<subject>.<holder>; the holder is a load balancer or listener.
const KeyPrefixDependency = "idx."

const (
	dependencySecurityGroup = "sg"
	dependencySubnet        = "subnet"
	dependencyTargetGroup   = "tg"
)

// dependencyMarkTTL is how long a key with no load balancer record still counts
// as in use: a create writes the key before the record.
const dependencyMarkTTL = lbNameClaimTTL

type dependencyMark struct {
	At time.Time `json:"at"`
}

func dependencyKey(kind, subject, lbID string) string {
	return KeyPrefixDependency + kind + "." + subject + "." + lbID
}

// parseDependencyKey splits a key into its kind, subject and load balancer ID.
func parseDependencyKey(key string) (kind, subject, lbID string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(key, KeyPrefixDependency), ".")
	if !strings.HasPrefix(key, KeyPrefixDependency) || len(parts) != 3 {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}

// dependencySubjects returns the subjects of kind that the record names.
func dependencySubjects(lb *LoadBalancerRecord, kind string) []string {
	switch kind {
	case dependencySubnet:
		return lb.Subnets
	case dependencySecurityGroup:
		return lb.SecurityGroups
	}
	return nil
}

// PutDependencyKeys marks each subject of kind in use by holderID. A Put refreshes
// the mark time, so the sweep keeps a key that a request has just written.
func (s *Store) PutDependencyKeys(ctx context.Context, holderID, kind string, subjects []string) error {
	data, err := json.Marshal(dependencyMark{At: s.now()})
	if err != nil {
		return fmt.Errorf("marshal dependency mark: %w", err)
	}
	for _, subject := range subjects {
		key := dependencyKey(kind, subject, holderID)
		if _, err := s.kv.Put(ctx, key, data); err != nil {
			return fmt.Errorf("kv put %s: %w", key, err)
		}
	}
	return nil
}

// DeleteDependencyKeys removes the keys of the subnets and groups that lb names.
func (s *Store) DeleteDependencyKeys(ctx context.Context, lb *LoadBalancerRecord) error {
	var errs []error
	for _, kind := range []string{dependencySubnet, dependencySecurityGroup} {
		for _, subject := range dependencySubjects(lb, kind) {
			key := dependencyKey(kind, subject, lb.LoadBalancerID)
			if err := s.kv.Delete(ctx, key); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
				errs = append(errs, fmt.Errorf("kv delete %s: %w", key, err))
			}
		}
	}
	return errors.Join(errs...)
}

// dependents returns the holder IDs whose keys name subject.
func (s *Store) dependents(ctx context.Context, kind, subject string) ([]string, error) {
	var ids []string
	_, err := s.eachDependent(ctx, kind, subject, func(id string) (bool, error) {
		ids = append(ids, id)
		return false, nil
	})
	return ids, err
}

// eachDependent calls fn with each holder ID whose key names subject, as the
// keys arrive, until fn returns true. It reports whether fn stopped the walk.
func (s *Store) eachDependent(ctx context.Context, kind, subject string, fn func(id string) (bool, error)) (bool, error) {
	prefix := KeyPrefixDependency + kind + "." + subject + "."
	lister, err := s.kv.ListKeysFiltered(ctx, prefix+"*")
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return false, nil
		}
		return false, fmt.Errorf("list %s: %w", prefix, err)
	}
	defer func() { _ = lister.Stop() }()
	for key := range lister.Keys() {
		id, ok := strings.CutPrefix(key, prefix)
		if !ok || id == "" {
			continue
		}
		if stop, err := fn(id); err != nil || stop {
			return stop, err
		}
	}
	// Cancellation closes the lister early, and a short list must not read as complete.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, nil
}

// dependencyMarkAge returns how long ago the key was written. found is false
// when the key is gone.
func (s *Store) dependencyMarkAge(ctx context.Context, key string) (age time.Duration, revision uint64, found bool, err error) {
	entry, err := s.pointGet(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("kv get %s: %w", key, err)
	}
	// An unreadable mark has no age, so it counts as old.
	age = dependencyMarkTTL
	var mark dependencyMark
	if json.Unmarshal(entry.Value(), &mark) == nil {
		age = s.now().Sub(mark.At)
	}
	return age, entry.Revision(), true, nil
}

// targetGroupID returns the short ID at the end of a target group ARN.
func targetGroupID(arn string) string {
	if _, id, ok := strings.CutLast(arn, "/"); ok {
		return id
	}
	return ""
}

// listenerTargetGroupIDs returns the IDs of the target groups that the
// listener forwards to.
func listenerTargetGroupIDs(l *ListenerRecord) []string {
	var ids []string
	for _, a := range l.DefaultActions {
		if a.Type != ActionTypeForward || a.TargetGroupArn == "" {
			continue
		}
		if id := targetGroupID(a.TargetGroupArn); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// dependencyHolds reads the holder that a key names at the leader. exists is
// false when the holder record is gone. A subnet or group key names a load
// balancer; a target group key names a listener of an OVN load balancer.
func (s *ELBv2ServiceImpl) dependencyHolds(ctx context.Context, kind, subject, holderID, accountID string) (exists, holds bool, err error) {
	if kind == dependencyTargetGroup {
		l, err := s.store.GetListener(ctx, holderID)
		if err != nil || l == nil {
			return false, false, err
		}
		if !slices.Contains(listenerTargetGroupIDs(l), subject) {
			return true, false, nil
		}
		lb, err := s.store.GetLoadBalancerByArn(ctx, l.LoadBalancerArn)
		if err != nil {
			return true, false, err
		}
		return true, isOVNNetworkLB(lb), nil
	}
	rec, err := s.store.GetLoadBalancer(ctx, holderID)
	if err != nil || rec == nil {
		return false, false, err
	}
	return true, isOVNNetworkLB(rec) && (accountID == "" || rec.AccountID == accountID) &&
		slices.Contains(dependencySubjects(rec, kind), subject), nil
}

// dependencyBlocks reports whether an OVN network load balancer uses subject.
// It reads the keys of the subject and the records they name, and stops at the
// first holder the leader confirms. Any read error is returned, so the caller
// refuses the change.
func (s *ELBv2ServiceImpl) dependencyBlocks(ctx context.Context, kind, subject, accountID string) (bool, error) {
	return s.store.eachDependent(ctx, kind, subject, func(holderID string) (bool, error) {
		exists, holds, err := s.dependencyHolds(ctx, kind, subject, holderID, accountID)
		if err != nil || holds || exists {
			return holds, err
		}
		age, _, found, err := s.store.dependencyMarkAge(ctx, dependencyKey(kind, subject, holderID))
		if err != nil {
			return false, err
		}
		return found && age < dependencyMarkTTL, nil
	})
}

// SubnetBlocksDeletion reports whether an OVN network load balancer maps the
// subnet. A deleting one counts until its record is gone, because the address
// it holds in the subnet is released only after its data path is absent.
func (s *ELBv2ServiceImpl) SubnetBlocksDeletion(ctx context.Context, _, subnetID string) (bool, error) {
	return s.dependencyBlocks(ctx, dependencySubnet, subnetID, "")
}

// SecurityGroupBlocksDeletion reports whether an OVN network load balancer of
// the account uses the security group. A deleting one counts until its record
// is gone, because its filter can still name the group until vpcd removes it.
func (s *ELBv2ServiceImpl) SecurityGroupBlocksDeletion(ctx context.Context, accountID, groupID string) (bool, error) {
	return s.dependencyBlocks(ctx, dependencySecurityGroup, groupID, accountID)
}

// deleteListenerDependencyKeys removes the target group keys of a listener
// that is gone. It deletes only keys that exist, so other listeners add nothing.
func (s *Store) deleteListenerDependencyKeys(ctx context.Context, l *ListenerRecord) error {
	var errs []error
	for _, tgID := range listenerTargetGroupIDs(l) {
		key := dependencyKey(dependencyTargetGroup, tgID, l.ListenerID)
		if _, err := s.kv.Get(ctx, key); errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err := s.kv.Delete(ctx, key); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
			errs = append(errs, fmt.Errorf("kv delete %s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

// sweepDependencyKeys removes keys older than dependencyMarkTTL whose holder
// is gone or no longer names the subject, and writes any missing subnet or
// group key of a live OVN load balancer. lbs is the inventory that the pass
// has just read. It returns the keys it found, for the listener backfill.
func (r *nlbIntentReconciler) sweepDependencyKeys(ctx context.Context, lbs []*LoadBalancerRecord) map[string]bool {
	st := r.svc.store
	byID := make(map[string]*LoadBalancerRecord, len(lbs))
	for _, lb := range lbs {
		if isOVNNetworkLB(lb) {
			byID[lb.LoadBalancerID] = lb
		}
	}
	lister, err := st.kv.ListKeysFiltered(ctx, KeyPrefixDependency+">")
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to list dependency keys", "err", err)
		return nil
	}
	var keys []string
	if lister != nil {
		for key := range lister.Keys() {
			keys = append(keys, key)
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	present := map[string]bool{}
	for _, key := range keys {
		kind, subject, holderID, ok := parseDependencyKey(key)
		if !ok {
			continue
		}
		present[key] = true
		if rec := byID[holderID]; rec != nil && slices.Contains(dependencySubjects(rec, kind), subject) {
			continue
		}
		age, rev, found, err := st.dependencyMarkAge(ctx, key)
		if err != nil || !found || age < dependencyMarkTTL {
			continue
		}
		// The inventory can come from a lagging replica; the leader decides.
		if _, holds, err := r.svc.dependencyHolds(ctx, kind, subject, holderID, ""); err != nil || holds {
			continue
		}
		if err := r.confirm(ctx); err != nil {
			return present
		}
		if err := st.kv.Delete(ctx, key, jetstream.LastRevision(rev)); err != nil &&
			!errors.Is(err, jetstream.ErrKeyNotFound) && !definiteKVConflict(err) {
			slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to delete a stale dependency key", "key", key, "err", err)
		}
	}
	for _, lb := range byID {
		if lb.State == StateDeleting {
			continue
		}
		for _, kind := range []string{dependencySubnet, dependencySecurityGroup} {
			var missing []string
			for _, subject := range dependencySubjects(lb, kind) {
				if !present[dependencyKey(kind, subject, lb.LoadBalancerID)] {
					missing = append(missing, subject)
				}
			}
			if len(missing) == 0 {
				continue
			}
			if err := st.PutDependencyKeys(ctx, lb.LoadBalancerID, kind, missing); err != nil {
				slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to write a dependency key", "lbId", lb.LoadBalancerID, "err", err)
			}
		}
	}
	return present
}

// backfillListenerKeys writes any missing target group key of a listener of a
// live OVN load balancer. present is nil when the sweep could not list keys.
func (r *nlbIntentReconciler) backfillListenerKeys(ctx context.Context, listeners []*ListenerRecord, liveArns map[string]bool, present map[string]bool) {
	if present == nil {
		return
	}
	for _, l := range listeners {
		if !liveArns[l.LoadBalancerArn] {
			continue
		}
		var missing []string
		for _, tgID := range listenerTargetGroupIDs(l) {
			if !present[dependencyKey(dependencyTargetGroup, tgID, l.ListenerID)] {
				missing = append(missing, tgID)
			}
		}
		for _, tgID := range missing {
			if err := r.svc.store.PutDependencyKeys(ctx, l.ListenerID, dependencyTargetGroup, []string{tgID}); err != nil {
				slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to write a target group key", "listenerId", l.ListenerID, "err", err)
			}
		}
	}
}
