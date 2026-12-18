package elbv2

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/aws/aws-sdk-go/service/elbv2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
)

// isOVNNetworkLB reports whether the record is an OVN network load balancer.
func isOVNNetworkLB(lb *LoadBalancerRecord) bool {
	return lb != nil && lb.Realization == RealizationOVN && lb.Type == LoadBalancerTypeNetwork
}

// SubnetBlocksDeletion reports whether an OVN network load balancer maps the
// subnet. One that is being deleted counts too, because its address and data
// path in the subnet are not removed yet. The list must be complete to answer.
func (s *ELBv2ServiceImpl) SubnetBlocksDeletion(ctx context.Context, _, subnetID string) (bool, error) {
	lbs, err := s.store.ListLoadBalancersStrict(ctx)
	if err != nil {
		return false, err
	}
	for _, lb := range lbs {
		if isOVNNetworkLB(lb) && slices.Contains(lb.Subnets, subnetID) {
			return true, nil
		}
	}
	return false, nil
}

// SecurityGroupBlocksDeletion reports whether a live OVN network load balancer
// of the account uses the security group. Such a load balancer has no
// interface, so the VPC service cannot see the group in use without this check.
func (s *ELBv2ServiceImpl) SecurityGroupBlocksDeletion(ctx context.Context, accountID, groupID string) (bool, error) {
	lbs, err := s.store.ListLoadBalancersStrict(ctx)
	if err != nil {
		return false, err
	}
	for _, lb := range lbs {
		if isOVNNetworkLB(lb) && lb.AccountID == accountID && lb.State != StateDeleting && slices.Contains(lb.SecurityGroups, groupID) {
			return true, nil
		}
	}
	return false, nil
}

// deleteOVNLoadBalancer ends the request side of a delete. It marks the record
// deleting, frees the name and returns. It never waits for OVN or for the
// listeners: the intent pass removes the data path, the addresses and the
// listeners later. An OVN load balancer has no VM, ENI, floating IP or managed
// security group, so none of those steps run.
func (s *ELBv2ServiceImpl) deleteOVNLoadBalancer(ctx context.Context, lb *LoadBalancerRecord) (*elbv2.DeleteLoadBalancerOutput, error) {
	_, err := s.store.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(rec *LoadBalancerRecord) (bool, error) {
		if rec.State == StateDeleting {
			return false, nil
		}
		rec.State = StateDeleting
		rec.StateReason = "deleted"
		return true, nil
	})
	if err != nil && !errors.Is(err, ErrLoadBalancerNotFound) {
		slog.ErrorContext(ctx, "DeleteLoadBalancer: failed to mark the load balancer deleting", "lbId", lb.LoadBalancerID, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	s.releaseLBNameClaim(ctx, lb.Name, lb.AccountID, lb.LoadBalancerID)
	slog.InfoContext(ctx, "DeleteLoadBalancer accepted", "lbArn", lb.LoadBalancerArn, "lbId", lb.LoadBalancerID, "accountID", lb.AccountID)
	return &elbv2.DeleteLoadBalancerOutput{}, nil
}

// reapDeleting moves one deleting OVN load balancer toward removal. Each call
// does the next safe step and every step is idempotent, so a restart at any
// point converges on a later pass. An address is never freed before vpcd
// records, at the current intent generation, that no OVN state remains.
func (r *nlbIntentReconciler) reapDeleting(ctx context.Context, lb *LoadBalancerRecord, cache map[string]vpcSubnetsResult) error {
	if r.vips == nil {
		return errors.New("no address source")
	}
	subnets, err := r.vpcSubnetList(ctx, lb.AccountID, lb.VpcId, cache)
	if err != nil {
		return err
	}
	intent, err := r.deletingIntent(ctx, lb, subnets)
	if err != nil {
		return err
	}
	gen, err := r.store(ctx, intent)
	if err != nil || gen == 0 {
		return err
	}
	if absent, err := r.absentAt(ctx, lb, gen); err != nil || !absent {
		return err
	}
	held, err := r.releaseVIPs(ctx, lb, subnets)
	if err != nil {
		return err
	}
	if held {
		slog.InfoContext(ctx, "ELBv2 NLB delete: an address was held again, retry next pass", "lbId", lb.LoadBalancerID)
		return nil
	}
	if err := r.removeListeners(ctx, lb); err != nil {
		return err
	}
	return r.removeRecords(ctx, lb)
}

// removeListeners deletes the listeners and rules of a deleting load balancer.
// A failure keeps the record deleting, so the next pass deletes the rest.
func (r *nlbIntentReconciler) removeListeners(ctx context.Context, lb *LoadBalancerRecord) error {
	if err := r.confirm(ctx); err != nil {
		return fmt.Errorf("leadership not confirmed: %w", err)
	}
	listeners, err := r.svc.store.ListListenersByLB(ctx, lb.LoadBalancerArn)
	if err != nil {
		return fmt.Errorf("list listeners: %w", err)
	}
	for _, l := range listeners {
		if err := r.svc.deleteListenerCascade(ctx, l); err != nil {
			return err
		}
	}
	return nil
}

// deletingIntent builds the intent that asks for no OVN state. It starts from
// the stored intent, or from the record when there is none, and fills each
// empty address from the reservation so vpcd checks every address in use.
func (r *nlbIntentReconciler) deletingIntent(ctx context.Context, lb *LoadBalancerRecord, subnets []nlbSubnet) (networkv1.NLBIntent, error) {
	st := r.svc.store
	var intent networkv1.NLBIntent
	entry, err := st.intentGet(ctx, lb.LoadBalancerID)
	switch {
	case err == nil:
		if intent, err = networkv1.DecodeNLBIntent(entry.Value()); err != nil {
			return intent, fmt.Errorf("stored intent: %w", err)
		}
	case errors.Is(err, jetstream.ErrKeyNotFound):
		intent = networkv1.NLBIntent{
			FormatVersion:  networkv1.NLBIntentFormatVersion,
			AccountID:      lb.AccountID,
			VpcID:          lb.VpcId,
			LoadBalancerID: lb.LoadBalancerID,
		}
	default:
		return intent, fmt.Errorf("read stored intent: %w", err)
	}
	intent.Generation = 0
	intent.Deleting = true
	intent.SecurityGroupIDs = []string{}
	intent.InboundRules = []networkv1.NLBRule{}
	byID := map[string]*networkv1.NLBMapping{}
	for i := range intent.Mappings {
		intent.Mappings[i].Listeners = []networkv1.NLBListener{}
		byID[intent.Mappings[i].SubnetID] = &intent.Mappings[i]
	}
	for _, id := range lb.Subnets {
		if byID[id] != nil {
			continue
		}
		m := networkv1.NLBMapping{SubnetID: id, Listeners: []networkv1.NLBListener{}}
		for _, az := range lb.AvailZones {
			if az.SubnetId == id {
				m.AvailabilityZone = az.ZoneName
			}
		}
		intent.Mappings = append(intent.Mappings, m)
	}
	if intent.Mappings == nil {
		intent.Mappings = []networkv1.NLBMapping{}
	}
	slices.SortFunc(intent.Mappings, func(a, b networkv1.NLBMapping) int { return cmp.Compare(a.SubnetID, b.SubnetID) })
	for i := range intent.Mappings {
		m := &intent.Mappings[i]
		if m.PrivateVIP != "" {
			continue
		}
		cidr, ok := subnetCIDR(subnets, m.SubnetID)
		if !ok {
			continue
		}
		vip, err := r.vips.LookupVIP(ctx, m.SubnetID, cidr, nlbVIPToken(lb.LoadBalancerID, m.SubnetID))
		if err != nil {
			return intent, fmt.Errorf("look up address in %s: %w", m.SubnetID, err)
		}
		m.PrivateVIP = vip
	}
	return intent, nil
}

func subnetCIDR(subnets []nlbSubnet, id string) (string, bool) {
	i := slices.IndexFunc(subnets, func(sn nlbSubnet) bool { return sn.ID == id })
	if i < 0 {
		return "", false
	}
	return subnets[i].CIDR, true
}

// absentAt reports whether vpcd has recorded absence at generation gen.
func (r *nlbIntentReconciler) absentAt(ctx context.Context, lb *LoadBalancerRecord, gen uint64) (bool, error) {
	entry, err := r.svc.store.appliedGet(ctx, lb.LoadBalancerID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read applied record: %w", err)
	}
	applied, err := networkv1.DecodeNLBApplied(entry.Value())
	if err != nil {
		return false, fmt.Errorf("stored applied record: %w", err)
	}
	return applied.Absent && applied.Generation == gen && applied.VpcID == lb.VpcId, nil
}

// releaseVIPs frees the address that each mapping token holds, then looks again.
// It returns true when a token still holds an address, which a late reserve can
// cause. A subnet that no longer exists has nothing to free.
func (r *nlbIntentReconciler) releaseVIPs(ctx context.Context, lb *LoadBalancerRecord, subnets []nlbSubnet) (bool, error) {
	if err := r.confirm(ctx); err != nil {
		return false, fmt.Errorf("leadership not confirmed: %w", err)
	}
	for _, id := range lb.Subnets {
		cidr, ok := subnetCIDR(subnets, id)
		if !ok {
			continue
		}
		token := nlbVIPToken(lb.LoadBalancerID, id)
		ip, err := r.vips.LookupVIP(ctx, id, cidr, token)
		if err != nil {
			return false, fmt.Errorf("look up address in %s: %w", id, err)
		}
		if ip == "" {
			continue
		}
		if err := r.vips.ReleaseVIP(ctx, id, ip, token); err != nil {
			return false, fmt.Errorf("release address in %s: %w", id, err)
		}
	}
	for _, id := range lb.Subnets {
		cidr, ok := subnetCIDR(subnets, id)
		if !ok {
			continue
		}
		ip, err := r.vips.LookupVIP(ctx, id, cidr, nlbVIPToken(lb.LoadBalancerID, id))
		if err != nil {
			return false, fmt.Errorf("look up address in %s: %w", id, err)
		}
		if ip != "" {
			return true, nil
		}
	}
	return false, nil
}

// removeRecords deletes the intent, the applied record, the health evidence and
// last the load balancer record.
func (r *nlbIntentReconciler) removeRecords(ctx context.Context, lb *LoadBalancerRecord) error {
	st := r.svc.store
	id := lb.LoadBalancerID
	if err := r.confirm(ctx); err != nil {
		return fmt.Errorf("leadership not confirmed: %w", err)
	}
	if err := st.intentKV.Delete(ctx, id); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
		return fmt.Errorf("delete intent: %w", err)
	}
	if st.appliedKV != nil {
		if err := st.appliedKV.Delete(ctx, id); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
			return fmt.Errorf("delete applied record: %w", err)
		}
	}
	if err := st.DeleteLBHealth(ctx, id); err != nil {
		return fmt.Errorf("delete health evidence: %w", err)
	}
	if err := st.DeleteLoadBalancer(ctx, id); err != nil {
		return fmt.Errorf("delete load balancer record: %w", err)
	}
	slog.InfoContext(ctx, "ELBv2 NLB deleted", "lbId", id)
	return nil
}

// sweepOrphanApplied removes applied records whose intent is gone. vpcd can
// write one after the intent was deleted, when its pass started earlier.
func (r *nlbIntentReconciler) sweepOrphanApplied(ctx context.Context) {
	st := r.svc.store
	if st.appliedKV == nil || st.intentKV == nil {
		return
	}
	keys, err := st.appliedKV.Keys(ctx)
	if err != nil {
		if !errors.Is(err, jetstream.ErrNoKeysFound) {
			slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to list applied records", "err", err)
		}
		return
	}
	for _, key := range keys {
		if _, err := st.intentGet(ctx, key); !errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err := r.confirm(ctx); err != nil {
			return
		}
		if err := st.appliedKV.Delete(ctx, key); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
			slog.WarnContext(ctx, "ELBv2 NLB intent pass: failed to delete an orphan applied record", "lbId", key, "err", err)
		}
	}
}
