package elbv2

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/nats-io/nats.go/jetstream"
)

// IGWAttachment reports whether a VPC has an internet gateway, with one read.
// While it cannot answer with one read, it returns an error with
// IndexNotReady() true.
type IGWAttachment interface {
	AttachedToVPC(ctx context.Context, accountID, vpcID string) (bool, error)
}

// EIPHolder makes a load balancer the holder of an Elastic IP and gives the
// address back. The allocation always stays with the customer. A claim that
// another holder blocks returns an error with AddressHeld() true.
type EIPHolder interface {
	ClaimForLoadBalancer(ctx context.Context, accountID, allocID, lbArn, vpcID string) (string, error)
	ReleaseLoadBalancerHold(ctx context.Context, accountID, allocID, lbArn string) error
}

// PublicPool hands out external pool addresses that a load balancer owns by
// token.
type PublicPool interface {
	OwnedPool(region, az string) (string, bool)
	AllocateOwnedIP(ctx context.Context, poolName, purpose, token string) (string, error)
	LookupOwnedIP(ctx context.Context, poolName, purpose, token string) (string, bool, error)
	ReleaseIP(ctx context.Context, poolName, ip, ownerENIID string) error
}

var _ PublicPool = (*ec2vpc.ExternalIPAM)(nil)

// indexNotReady reports whether err says the gateway index cannot answer yet.
func indexNotReady(err error) bool {
	var n interface{ IndexNotReady() bool }
	return errors.As(err, &n) && n.IndexNotReady()
}

// addressHeld reports whether err is a claim that another holder blocks.
func addressHeld(err error) bool {
	var h interface{ AddressHeld() bool }
	return errors.As(err, &h) && h.AddressHeld()
}

// SetPublicAddressSources wires what an internet-facing OVN network load
// balancer needs. Without all three, such load balancers stay on the system
// VM realization. Call it before the service serves requests.
func (s *ELBv2ServiceImpl) SetPublicAddressSources(igws IGWAttachment, eips EIPHolder, pool PublicPool) {
	s.igws, s.eips, s.publicPool = igws, eips, pool
}

// nlbPublicToken names the external pool address of one mapping.
func nlbPublicToken(lbID, subnetID string) string {
	return "nlb-" + lbID + "-" + subnetID
}

// requestedAllocations returns the Elastic IP named in each subnet mapping, by
// subnet ID. It is nil when no mapping names one.
func requestedAllocations(mappings []*elbv2.SubnetMapping) map[string]string {
	var out map[string]string
	for _, m := range mappings {
		if m == nil || m.SubnetId == nil || aws.StringValue(m.AllocationId) == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[*m.SubnetId] = *m.AllocationId
	}
	return out
}

// ovnServesPublic reports whether the OVN realization can give every subnet
// a public address: an Elastic IP the caller named, or a pool that owns
// addresses by token. A subnet that cannot be read is left to planOVNCreate,
// which refuses it.
func (s *ELBv2ServiceImpl) ovnServesPublic(subnets []string, allocations map[string]string, accountID string) bool {
	if s.igws == nil || s.eips == nil || s.publicPool == nil || s.VPCService == nil {
		return false
	}
	for _, id := range subnets {
		if allocations[id] != "" {
			continue
		}
		sn, err := s.VPCService.GetSubnet(accountID, id)
		if err != nil || sn == nil {
			continue
		}
		if _, ok := s.publicPool.OwnedPool(s.region, sn.AvailabilityZone); !ok {
			return false
		}
	}
	return true
}

// planOVNPublic checks an internet-facing request against its VPC and records
// the pool of each subnet that takes a pool address. It changes nothing.
func (s *ELBv2ServiceImpl) planOVNPublic(ctx context.Context, plan *ovnCreatePlan, allocations map[string]string, accountID string) error {
	seen := map[string]bool{}
	for id, alloc := range allocations {
		if _, ok := plan.cidrs[id]; !ok {
			return errors.New(awserrors.ErrorELBv2SubnetNotFound)
		}
		if alloc == "" {
			continue
		}
		if seen[alloc] {
			return awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
				"The allocation ID '%s' is used by more than one subnet mapping", alloc)
		}
		seen[alloc] = true
	}
	attached, err := s.igws.AttachedToVPC(ctx, accountID, plan.vpcID)
	if indexNotReady(err) {
		return awserrors.Errorf(awserrors.ErrorServiceUnavailable, "The service is unavailable. Try again later.")
	}
	if err != nil {
		slog.ErrorContext(ctx, "CreateLoadBalancer: failed to read the internet gateway of the VPC", "vpcId", plan.vpcID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	if !attached {
		return awserrors.Errorf(awserrors.ErrorInvalidSubnet, "VPC %s has no internet gateway", plan.vpcID)
	}
	plan.public = map[string]PublicAddress{}
	for _, z := range plan.zones {
		if alloc := allocations[z.SubnetId]; alloc != "" {
			plan.public[z.SubnetId] = PublicAddress{AllocationID: alloc}
			continue
		}
		pool, ok := s.publicPool.OwnedPool(s.region, z.ZoneName)
		if !ok {
			return awserrors.Errorf(awserrors.ErrorInvalidSubnet, "The subnet %s has no public address pool", z.SubnetId)
		}
		plan.public[z.SubnetId] = PublicAddress{Pool: pool}
	}
	return nil
}

// claimPublicAllocations makes the load balancer the holder of each Elastic IP
// in plan and records its address. On a refusal it gives back what it took.
func (s *ELBv2ServiceImpl) claimPublicAllocations(ctx context.Context, plan *ovnCreatePlan, lbArn, accountID string) error {
	var claimed []string
	for _, z := range plan.zones {
		addr := plan.public[z.SubnetId]
		if addr.AllocationID == "" {
			continue
		}
		ip, err := s.eips.ClaimForLoadBalancer(ctx, accountID, addr.AllocationID, lbArn, plan.vpcID)
		if err != nil {
			s.releasePublicAllocations(ctx, accountID, lbArn, claimed)
			return claimError(ctx, err, addr.AllocationID)
		}
		claimed = append(claimed, addr.AllocationID)
		addr.PublicIP = ip
		plan.public[z.SubnetId] = addr
	}
	return nil
}

// releasePublicAllocations gives back the holds of a create that failed.
func (s *ELBv2ServiceImpl) releasePublicAllocations(ctx context.Context, accountID, lbArn string, allocIDs []string) {
	for _, id := range allocIDs {
		if err := s.eips.ReleaseLoadBalancerHold(ctx, accountID, id, lbArn); err != nil {
			slog.WarnContext(ctx, "CreateLoadBalancer: Elastic IP stays held by a load balancer that does not exist",
				"allocationId", id, "lbArn", lbArn, "err", err)
		}
	}
}

// claimError maps a refused Elastic IP claim to the AWS error.
func claimError(ctx context.Context, err error, allocID string) error {
	switch {
	case addressHeld(err):
		return awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
			"The allocation ID '%s' is already in use", allocID)
	case errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey):
		return awserrors.Errorf(awserrors.ErrorELBv2AllocationIdNotFound,
			"The allocation ID '%s' does not exist", allocID)
	}
	slog.ErrorContext(ctx, "CreateLoadBalancer: failed to claim an Elastic IP", "allocationId", allocID, "err", err)
	return errors.New(awserrors.ErrorServerInternal)
}

// reservePublicVIPs gives each mapping of an internet-facing load balancer its
// public address. When any mapping fails, the caller keeps the stored intent.
func (r *nlbIntentReconciler) reservePublicVIPs(ctx context.Context, lb *LoadBalancerRecord, intent *networkv1.NLBIntent) error {
	if lb.Scheme != SchemeInternetFacing {
		return nil
	}
	for i := range intent.Mappings {
		m := &intent.Mappings[i]
		addr, ok := lb.PublicAddresses[m.SubnetID]
		if !ok {
			return fmt.Errorf("subnet %s has no public address", m.SubnetID)
		}
		if addr.AllocationID != "" {
			m.PublicVIP, m.PublicOwner = addr.PublicIP, addr.AllocationID
			continue
		}
		if r.svc.publicPool == nil {
			return errors.New("no public address source")
		}
		token := nlbPublicToken(lb.LoadBalancerID, m.SubnetID)
		ip, err := r.svc.publicPool.AllocateOwnedIP(ctx, addr.Pool, ec2vpc.PurposeNLBPublic, token)
		if err != nil {
			return fmt.Errorf("reserve public address in %s: %w", m.SubnetID, err)
		}
		m.PublicVIP, m.PublicOwner = ip, token
	}
	return nil
}

// lookupPublicVIP returns the public address a mapping holds, or "".
func (r *nlbIntentReconciler) lookupPublicVIP(ctx context.Context, lb *LoadBalancerRecord, subnetID string) (string, error) {
	addr, ok := lb.PublicAddresses[subnetID]
	switch {
	case !ok:
		return "", nil
	case addr.AllocationID != "":
		return addr.PublicIP, nil
	case r.svc.publicPool == nil:
		return "", errors.New("no public address source")
	}
	ip, _, err := r.svc.publicPool.LookupOwnedIP(ctx, addr.Pool, ec2vpc.PurposeNLBPublic, nlbPublicToken(lb.LoadBalancerID, subnetID))
	return ip, err
}

// releasePublicAddresses gives back the public address of each mapping: the
// pool address goes back to the pool, and an Elastic IP returns to allocated.
// It returns true when a pool token still holds an address.
func (r *nlbIntentReconciler) releasePublicAddresses(ctx context.Context, lb *LoadBalancerRecord) (bool, error) {
	if len(lb.PublicAddresses) == 0 {
		return false, nil
	}
	if err := r.confirm(ctx); err != nil {
		return false, fmt.Errorf("leadership not confirmed: %w", err)
	}
	for _, id := range lb.Subnets {
		addr, ok := lb.PublicAddresses[id]
		if !ok {
			continue
		}
		if addr.AllocationID != "" {
			if r.svc.eips == nil {
				return false, errors.New("no Elastic IP source")
			}
			if err := r.svc.eips.ReleaseLoadBalancerHold(ctx, lb.AccountID, addr.AllocationID, lb.LoadBalancerArn); err != nil {
				return false, fmt.Errorf("release Elastic IP %s: %w", addr.AllocationID, err)
			}
			continue
		}
		ip, err := r.lookupPublicVIP(ctx, lb, id)
		if err != nil {
			return false, fmt.Errorf("look up public address in %s: %w", id, err)
		}
		if ip == "" {
			continue
		}
		// The entry names no interface, so only an unscoped release frees it.
		if err := r.svc.publicPool.ReleaseIP(ctx, addr.Pool, ip, ""); err != nil {
			return false, fmt.Errorf("release public address in %s: %w", id, err)
		}
	}
	for _, id := range lb.Subnets {
		if addr, ok := lb.PublicAddresses[id]; !ok || addr.AllocationID != "" {
			continue
		}
		ip, err := r.lookupPublicVIP(ctx, lb, id)
		if err != nil {
			return false, fmt.Errorf("look up public address in %s: %w", id, err)
		}
		if ip != "" {
			return true, nil
		}
	}
	return false, nil
}

// allocationIDs returns the Elastic IP of each subnet that names one.
func allocationIDs(addrs map[string]PublicAddress) map[string]string {
	var out map[string]string
	for id, a := range addrs {
		if a.AllocationID == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[id] = a.AllocationID
	}
	return out
}
