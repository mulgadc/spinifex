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

// KeyPrefixDependency indexes the subnets and security groups that OVN network
// load balancers name, so a delete check reads only the keys of its subject.
// A key is idx.<kind>.<subject>.<lb-id>.
const KeyPrefixDependency = "idx."

const (
	dependencySecurityGroup = "sg"
	dependencySubnet        = "subnet"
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

// PutDependencyKeys marks each subject of kind in use by lbID. A Put refreshes
// the mark time, so the sweep keeps a key that a request has just written.
func (s *Store) PutDependencyKeys(ctx context.Context, lbID, kind string, subjects []string) error {
	data, err := json.Marshal(dependencyMark{At: s.now()})
	if err != nil {
		return fmt.Errorf("marshal dependency mark: %w", err)
	}
	for _, subject := range subjects {
		key := dependencyKey(kind, subject, lbID)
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

// dependents returns the load balancer IDs whose keys name subject.
func (s *Store) dependents(ctx context.Context, kind, subject string) ([]string, error) {
	prefix := KeyPrefixDependency + kind + "." + subject + "."
	lister, err := s.kv.ListKeysFiltered(ctx, prefix+"*")
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("list %s: %w", prefix, err)
	}
	var ids []string
	for key := range lister.Keys() {
		if id, ok := strings.CutPrefix(key, prefix); ok && id != "" {
			ids = append(ids, id)
		}
	}
	// Cancellation closes the lister early, and a short list must not read as complete.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ids, nil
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

// dependencyBlocks reports whether an OVN network load balancer uses subject.
// It reads only the keys of the subject and the records they name. Any read
// error is returned, so the caller refuses the delete.
func (s *ELBv2ServiceImpl) dependencyBlocks(ctx context.Context, kind, subject, accountID string) (bool, error) {
	ids, err := s.store.dependents(ctx, kind, subject)
	if err != nil {
		return false, err
	}
	for _, lbID := range ids {
		rec, err := s.store.GetLoadBalancer(ctx, lbID)
		if err != nil {
			return false, err
		}
		if rec != nil {
			if isOVNNetworkLB(rec) && (accountID == "" || rec.AccountID == accountID) &&
				slices.Contains(dependencySubjects(rec, kind), subject) {
				return true, nil
			}
			continue
		}
		age, _, found, err := s.store.dependencyMarkAge(ctx, dependencyKey(kind, subject, lbID))
		if err != nil {
			return false, err
		}
		if found && age < dependencyMarkTTL {
			return true, nil
		}
	}
	return false, nil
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

// sweepDependencyKeys removes keys older than dependencyMarkTTL whose record
// is gone or no longer names the subject, and writes any missing key of a live
// OVN load balancer. lbs is the inventory that the pass has just read.
func (r *nlbIntentReconciler) sweepDependencyKeys(ctx context.Context, lbs []*LoadBalancerRecord) {
	st := r.svc.store
	byID := make(map[string]*LoadBalancerRecord, len(lbs))
	for _, lb := range lbs {
		if isOVNNetworkLB(lb) {
			byID[lb.LoadBalancerID] = lb
		}
	}
	present := map[string]bool{}
	lister, err := st.kv.ListKeysFiltered(ctx, KeyPrefixDependency+">")
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to list dependency keys", "err", err)
		return
	}
	var keys []string
	if lister != nil {
		for key := range lister.Keys() {
			keys = append(keys, key)
		}
	}
	if ctx.Err() != nil {
		return
	}
	for _, key := range keys {
		kind, subject, lbID, ok := parseDependencyKey(key)
		if !ok {
			continue
		}
		present[key] = true
		if rec := byID[lbID]; rec != nil && slices.Contains(dependencySubjects(rec, kind), subject) {
			continue
		}
		age, rev, found, err := st.dependencyMarkAge(ctx, key)
		if err != nil || !found || age < dependencyMarkTTL {
			continue
		}
		// The inventory can come from a lagging replica; the leader decides.
		rec, err := st.GetLoadBalancer(ctx, lbID)
		if err != nil || (isOVNNetworkLB(rec) && slices.Contains(dependencySubjects(rec, kind), subject)) {
			continue
		}
		if err := r.confirm(ctx); err != nil {
			return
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
}
