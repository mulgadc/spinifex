package elbv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
)

// errOVNProjectionIncomplete means the evidence for a load balancer mapping is
// unreadable or contradicts itself, so no candidate and no absence is known.
var errOVNProjectionIncomplete = errors.New("elbv2: load balancer projection incomplete")

// ovnLeaderParents reads the VPC and subnet a mapping names at the leader.
type ovnLeaderParents interface {
	VPC(ctx context.Context, accountID, vpcID string) (*ec2vpc.VPCRecord, uint64, error)
	Subnet(ctx context.Context, accountID, subnetID string) (*ec2vpc.SubnetRecord, uint64, error)
}

var _ ovnLeaderParents = (*ec2vpc.LeaderParents)(nil)

// ovnFixtureCandidate is one sealed internal IPv4 network load balancer
// mapping at one owner revision. It is a copy; a change to it changes no store.
type ovnFixtureCandidate struct {
	AccountID       string
	Region          string
	LoadBalancerID  string
	LoadBalancerArn string
	VpcID           string
	SubnetID        string
	OwnerRevision   uint64
	AllocationToken string
	VIP             string
	ListenerArn     string
	ListenerPort    int64
	TargetGroupArn  string
	TargetPort      int64
	// Digest is the SHA-256 of the persisted listener and target snapshot.
	Digest         string
	Targets        []fixtureTarget
	SecurityGroups []string
}

// projectOVNFixture reads the mapping of the sealed load balancer arn from
// leader evidence and makes no write. nil with no error is a known missing,
// replaced, unsealed, marked, listenerless or unreserved mapping.
func (s *ELBv2ServiceImpl) projectOVNFixture(ctx context.Context, arn, accountID string) (*ovnFixtureCandidate, error) {
	owner, err := s.ovnFixtureOwner(ctx, arn, accountID)
	if err != nil || owner == nil {
		return nil, err
	}
	root := owner.Root
	if !owner.Sealed || root.LoadBalancerArn != arn || owner.Deleting {
		return nil, nil
	}
	if owner.Listener == nil {
		return nil, nil
	}
	if err := s.ovn.owners.requireOwnerSlots(ctx, root); err != nil {
		return nil, fmt.Errorf("%w: %w", errOVNProjectionIncomplete, err)
	}
	cidr, err := s.ovn.leaderParentCIDR(ctx, accountID, root.VpcId, root.Subnets[0])
	if err != nil {
		return nil, err
	}
	vip, err := s.ovn.vips.LookupVIP(ctx, root.Subnets[0], cidr, root.LoadBalancerID)
	if err != nil {
		return nil, fmt.Errorf("%w: look up address of %s: %w", errOVNProjectionIncomplete, arn, err)
	}
	if vip == "" {
		return nil, nil
	}
	snapshot, err := json.Marshal(owner.Listener)
	if err != nil {
		return nil, fmt.Errorf("%w: encode listener of %s: %w", errOVNProjectionIncomplete, arn, err)
	}
	digest := sha256.Sum256(snapshot)
	l := owner.Listener
	return &ovnFixtureCandidate{
		AccountID:       accountID,
		Region:          s.region,
		LoadBalancerID:  root.LoadBalancerID,
		LoadBalancerArn: root.LoadBalancerArn,
		VpcID:           root.VpcId,
		SubnetID:        root.Subnets[0],
		OwnerRevision:   owner.OwnerRevision,
		AllocationToken: root.LoadBalancerID,
		VIP:             vip,
		ListenerArn:     l.ListenerArn,
		ListenerPort:    l.Port,
		TargetGroupArn:  l.TargetGroupArn,
		TargetPort:      l.TargetPort,
		Digest:          hex.EncodeToString(digest[:]),
		Targets:         slices.Clone(l.Targets),
		SecurityGroups:  slices.Clone(root.SecurityGroups),
	}, nil
}

// ovnFixtureOwner reads the owner the load balancer arn names and checks its
// identity and profile. nil with no error is a missing owner.
func (s *ELBv2ServiceImpl) ovnFixtureOwner(ctx context.Context, arn, accountID string) (*fixtureOwner, error) {
	if s.ovn == nil || s.ovn.vips == nil || s.ovn.leaderParents == nil {
		return nil, fmt.Errorf("%w: no owner, parent or address reader", errOVNProjectionIncomplete)
	}
	name, _, err := s.ovnProjectionIdentity(arn, accountID)
	if err != nil {
		return nil, err
	}
	key := LBNameKey(name, accountID)
	_, owner, err := s.ovn.owners.read(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("%w: read owner of %s: %w", errOVNProjectionIncomplete, arn, err)
	}
	if owner == nil {
		return nil, nil
	}
	root := owner.Root
	if err := checkFixtureIdentity(owner, name, s.region, accountID); err != nil {
		return nil, fmt.Errorf("%w: %w", errOVNProjectionIncomplete, err)
	}
	if root.Realization != realizationOVN || root.Type != LoadBalancerTypeNetwork ||
		root.Scheme != SchemeInternal || root.IPAddressType != IPAddressTypeIPv4 ||
		root.VpcId == "" || len(root.Subnets) != 1 || root.Subnets[0] == "" {
		return nil, fmt.Errorf("%w: %s is not an internal IPv4 OVN network load balancer in one subnet", errOVNProjectionIncomplete, root.LoadBalancerArn)
	}
	return owner, nil
}

// ovnFixtureWithdrawal is the mapping of one sealed owner marked for deletion
// at its marked owner revision, with the VIP allocation it still holds.
type ovnFixtureWithdrawal struct {
	AccountID       string
	Region          string
	LoadBalancerID  string
	VpcID           string
	SubnetID        string
	OwnerRevision   uint64
	AllocationToken string
	VIP             string
}

// projectOVNFixtureWithdrawal reads the marked mapping of the load balancer
// arn from leader evidence and makes no write. nil with no error is a missing,
// replaced, unsealed or unmarked owner, or a marked owner with no reservation.
func (s *ELBv2ServiceImpl) projectOVNFixtureWithdrawal(ctx context.Context, arn, accountID string) (*ovnFixtureWithdrawal, error) {
	owner, err := s.ovnFixtureOwner(ctx, arn, accountID)
	if err != nil || owner == nil {
		return nil, err
	}
	root := owner.Root
	if !owner.Sealed || root.LoadBalancerArn != arn || !owner.Deleting {
		return nil, nil
	}
	if err := s.ovn.owners.requireOwnerSlots(ctx, root); err != nil {
		return nil, fmt.Errorf("%w: %w", errOVNProjectionIncomplete, err)
	}
	cidr, err := s.ovn.leaderParentCIDR(ctx, accountID, root.VpcId, root.Subnets[0])
	if err != nil {
		return nil, err
	}
	vip, err := s.ovn.vips.LookupVIP(ctx, root.Subnets[0], cidr, root.LoadBalancerID)
	if err != nil {
		return nil, fmt.Errorf("%w: look up address of %s: %w", errOVNProjectionIncomplete, arn, err)
	}
	if vip == "" {
		return nil, nil
	}
	return &ovnFixtureWithdrawal{
		AccountID:       accountID,
		Region:          s.region,
		LoadBalancerID:  root.LoadBalancerID,
		VpcID:           root.VpcId,
		SubnetID:        root.Subnets[0],
		OwnerRevision:   owner.OwnerRevision,
		AllocationToken: root.LoadBalancerID,
		VIP:             vip,
	}, nil
}

// ovnProjectionIdentity returns the load balancer name and ID an ARN names in
// this region and account. Any other ARN is an error, raised before any read.
func (s *ELBv2ServiceImpl) ovnProjectionIdentity(arn, accountID string) (string, string, error) {
	if name, id, ok := fixtureArnName(arn, s.region, accountID); ok {
		return name, id, nil
	}
	return "", "", fmt.Errorf("%w: %q is not a network load balancer ARN of this account and region", errOVNProjectionIncomplete, arn)
}

// leaderParentCIDR is parentCIDR answered by the leader: the VPC and subnet
// must exist there, carry no deletion mark and be the pair the owner names.
func (o *ovnFixture) leaderParentCIDR(ctx context.Context, accountID, vpcID, subnetID string) (string, error) {
	vpc, _, err := o.leaderParents.VPC(ctx, accountID, vpcID)
	if err != nil {
		return "", fmt.Errorf("%w: read VPC %s: %w", errOVNProjectionIncomplete, vpcID, err)
	}
	if vpc == nil || vpc.Deleting || vpc.VpcId != vpcID {
		return "", fmt.Errorf("%w: VPC %s is absent or being deleted at the leader", errOVNProjectionIncomplete, vpcID)
	}
	subnet, _, err := o.leaderParents.Subnet(ctx, accountID, subnetID)
	if err != nil {
		return "", fmt.Errorf("%w: read subnet %s: %w", errOVNProjectionIncomplete, subnetID, err)
	}
	if subnet == nil || subnet.Deleting || subnet.SubnetId != subnetID || subnet.VpcId != vpcID {
		return "", fmt.Errorf("%w: subnet %s is absent, being deleted or outside VPC %s at the leader", errOVNProjectionIncomplete, subnetID, vpcID)
	}
	return subnet.CidrBlock, nil
}
