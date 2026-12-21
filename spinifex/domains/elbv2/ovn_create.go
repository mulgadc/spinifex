package elbv2

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/aws/aws-sdk-go/service/elbv2"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// nlbVIPAllocator reserves the private address of one load balancer mapping,
// either the next free one or one that the caller named.
type nlbVIPAllocator interface {
	vipReserver
	ReserveVIPAt(ctx context.Context, subnetID, cidrBlock, token, requested string) (string, error)
	// LookupVIP returns the address token holds, or "" when it holds none.
	LookupVIP(ctx context.Context, subnetID, cidrBlock, token string) (string, error)
	// ReleaseVIP frees ip only while token holds it.
	ReleaseVIP(ctx context.Context, subnetID, ip, token string) error
	// ReserveHealthSource returns the health check source address token holds in
	// the subnet, reserving one if it holds none.
	ReserveHealthSource(ctx context.Context, subnetID, cidrBlock, token string) (string, error)
	// LookupHealthSource returns the health source address token holds, or "".
	LookupHealthSource(ctx context.Context, subnetID, cidrBlock, token string) (string, error)
	// ReleaseHealthSource frees ip only while token holds it.
	ReleaseHealthSource(ctx context.Context, subnetID, ip, token string) error
	// ReserveProbeSource returns the probe port address token holds in the
	// subnet, reserving one if it holds none.
	ReserveProbeSource(ctx context.Context, subnetID, cidrBlock, token string) (string, error)
	// LookupProbeSource returns the probe port address token holds, or "".
	LookupProbeSource(ctx context.Context, subnetID, cidrBlock, token string) (string, error)
	// ReleaseProbeSource frees ip only while token holds it.
	ReleaseProbeSource(ctx context.Context, subnetID, ip, token string) error
}

var _ nlbVIPAllocator = (*ec2vpc.VPCServiceImpl)(nil)

// nlbVIPToken names the address reservation of one mapping. Release of the
// address of a load balancer that failed to create or was deleted uses it too.
func nlbVIPToken(lbID, subnetID string) string {
	return lbID + "/" + subnetID
}

// vipSource returns what reserves mapping addresses, or nil when there is none.
func (s *ELBv2ServiceImpl) vipSource() nlbVIPAllocator {
	if s.nlbVIPs != nil {
		return s.nlbVIPs
	}
	if s.VPCService != nil {
		return s.VPCService
	}
	return nil
}

// requestedMappingAddresses returns the private address asked for in each
// subnet mapping, by subnet ID. It is nil when no mapping names one.
func requestedMappingAddresses(mappings []*elbv2.SubnetMapping) map[string]string {
	var out map[string]string
	for _, m := range mappings {
		if m == nil || m.SubnetId == nil || m.PrivateIPv4Address == nil || *m.PrivateIPv4Address == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[*m.SubnetId] = *m.PrivateIPv4Address
	}
	return out
}

// ovnCreatePlan is what a create learns from its subnets before it stores
// anything.
type ovnCreatePlan struct {
	vpcID string
	zones []AvailZoneInfo
	cidrs map[string]string
	// public is the public address source of each subnet; nil when internal.
	public map[string]PublicAddress
}

// planOVNCreate checks the request of an OVN network load balancer against its
// subnets. It changes nothing.
func (s *ELBv2ServiceImpl) planOVNCreate(ctx context.Context, subnets, groups []string, requested map[string]string, accountID string) (ovnCreatePlan, error) {
	plan := ovnCreatePlan{cidrs: map[string]string{}}
	if s.VPCService == nil || s.vipSource() == nil {
		slog.ErrorContext(ctx, "CreateLoadBalancer: the OVN realization needs the VPC service")
		return plan, errors.New(awserrors.ErrorServerInternal)
	}
	if len(subnets) == 0 {
		return plan, errors.New(awserrors.ErrorELBv2SubnetNotFound)
	}
	for _, id := range subnets {
		sn, err := s.VPCService.GetSubnet(accountID, id)
		if err != nil || sn == nil || sn.Deleting {
			return plan, errors.New(awserrors.ErrorELBv2SubnetNotFound)
		}
		if plan.vpcID == "" {
			plan.vpcID = sn.VpcId
		} else if sn.VpcId != plan.vpcID {
			return plan, awserrors.Errorf(awserrors.ErrorInvalidSubnet, "The subnets must belong to the same VPC")
		}
		if slices.ContainsFunc(plan.zones, func(z AvailZoneInfo) bool { return z.ZoneName == sn.AvailabilityZone }) {
			return plan, awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
				"A load balancer cannot be attached to multiple subnets in the same Availability Zone")
		}
		plan.cidrs[id] = sn.CidrBlock
		plan.zones = append(plan.zones, AvailZoneInfo{ZoneName: sn.AvailabilityZone, SubnetId: id})
	}
	for id := range requested {
		if !slices.Contains(subnets, id) {
			return plan, errors.New(awserrors.ErrorELBv2SubnetNotFound)
		}
	}
	if err := s.checkOVNSecurityGroups(ctx, plan.vpcID, groups, accountID); err != nil {
		return plan, err
	}
	return plan, nil
}

// checkOVNSecurityGroups refuses a group that is not in the account and the
// VPC of the load balancer. An OVN load balancer has no ENI whose update would
// prove it, so the groups are read here.
func (s *ELBv2ServiceImpl) checkOVNSecurityGroups(ctx context.Context, vpcID string, groups []string, accountID string) error {
	if len(groups) == 0 {
		return nil
	}
	if s.VPCService == nil {
		return errors.New(awserrors.ErrorServerInternal)
	}
	err := s.VPCService.ValidateSecurityGroupsInVPC(ctx, accountID, groups, vpcID)
	if err == nil {
		return nil
	}
	switch awserrors.ValidErrorCodeFromError(err) {
	case awserrors.ErrorInvalidGroupNotFound, awserrors.ErrorInvalidParameterValue, awserrors.ErrorInvalidVpcIDNotFound:
		slog.InfoContext(ctx, "load balancer security group lookup refused", "err", err)
		return awserrors.Errorf(awserrors.ErrorELBv2InvalidSecurityGroup, "One or more security groups do not exist in VPC %s", vpcID)
	default:
		slog.ErrorContext(ctx, "failed to read the security groups of a load balancer", "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
}

// createOVNLoadBalancer stores the record of an OVN network load balancer, then
// reserves one private address for each mapping. The record exists before the
// first address does, so a failed create leaves a mark that cleanup acts on and
// never an address that nothing names.
func (s *ELBv2ServiceImpl) createOVNLoadBalancer(ctx context.Context, record *LoadBalancerRecord, plan ovnCreatePlan) (*elbv2.CreateLoadBalancerOutput, error) {
	// An Elastic IP is held before the record names it, so an address in use
	// is refused at once and two holders never share it.
	if err := s.claimPublicAllocations(ctx, &plan, record.LoadBalancerArn, record.AccountID); err != nil {
		s.releaseLBNameClaim(ctx, record.Name, record.AccountID, record.LoadBalancerID)
		return nil, err
	}
	record.PublicAddresses = plan.public
	// The subnets and groups are marked in use before the record names them.
	err := s.store.PutDependencyKeys(ctx, record.LoadBalancerID, dependencySubnet, record.Subnets)
	if err == nil {
		err = s.store.PutDependencyKeys(ctx, record.LoadBalancerID, dependencySecurityGroup, record.SecurityGroups)
	}
	if err != nil {
		slog.ErrorContext(ctx, "CreateLoadBalancer: failed to mark subnets and security groups in use", "lbId", record.LoadBalancerID, "err", err)
		s.unwindOVNCreate(ctx, record)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if err := s.store.PutLoadBalancer(ctx, record); err != nil {
		slog.ErrorContext(ctx, "CreateLoadBalancer: failed to persist record", "lbId", record.LoadBalancerID, "err", err)
		if stored, getErr := s.store.GetLoadBalancer(ctx, record.LoadBalancerID); getErr == nil && stored == nil {
			s.unwindOVNCreate(ctx, record)
		} else {
			s.releaseLBNameClaim(ctx, record.Name, record.AccountID, record.LoadBalancerID)
		}
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	vips := s.vipSource()
	for _, subnetID := range record.Subnets {
		token := nlbVIPToken(record.LoadBalancerID, subnetID)
		var err error
		if want := record.RequestedAddresses[subnetID]; want != "" {
			_, err = vips.ReserveVIPAt(ctx, subnetID, plan.cidrs[subnetID], token, want)
		} else {
			_, err = vips.ReserveVIP(ctx, subnetID, plan.cidrs[subnetID], token)
		}
		if err != nil {
			return nil, s.abandonOVNCreate(ctx, record, subnetID, record.RequestedAddresses[subnetID], err)
		}
	}
	for _, subnetID := range record.Subnets {
		addr := record.PublicAddresses[subnetID]
		if addr.Pool == "" {
			continue
		}
		token := nlbPublicToken(record.LoadBalancerID, subnetID)
		if _, err := s.publicPool.AllocateOwnedIP(ctx, addr.Pool, ec2vpc.PurposeNLBPublic, token); err != nil {
			return nil, s.abandonOVNCreate(ctx, record, subnetID, "", err)
		}
	}
	slog.InfoContext(ctx, "CreateLoadBalancer accepted", "name", record.Name, "lbArn", record.LoadBalancerArn,
		"realization", record.Realization, "state", record.State, "accountID", record.AccountID)
	return &elbv2.CreateLoadBalancerOutput{
		LoadBalancers: []*elbv2.LoadBalancer{s.lbRecordToSDK(ctx, record)},
	}, nil
}

// unwindOVNCreate gives back the name and the Elastic IP holds of a create
// whose record was never stored.
func (s *ELBv2ServiceImpl) unwindOVNCreate(ctx context.Context, record *LoadBalancerRecord) {
	var held []string
	for _, id := range record.Subnets {
		if alloc := record.PublicAddresses[id].AllocationID; alloc != "" {
			held = append(held, alloc)
		}
	}
	s.releasePublicAllocations(ctx, record.AccountID, record.LoadBalancerArn, held)
	s.releaseLBNameClaim(ctx, record.Name, record.AccountID, record.LoadBalancerID)
}

// abandonOVNCreate ends a create whose address reservation failed. The record
// becomes deleting, which hides it, and its name is free at once. Addresses
// that earlier mappings already hold stay under their token for the delete
// cleanup, which finds them by nlbVIPToken for each subnet of the record.
// It returns the error the caller gets.
func (s *ELBv2ServiceImpl) abandonOVNCreate(ctx context.Context, record *LoadBalancerRecord, subnetID, requested string, cause error) error {
	slog.WarnContext(ctx, "CreateLoadBalancer: address reservation failed", "lbId", record.LoadBalancerID, "subnet", subnetID, "err", cause)
	_, err := s.store.UpdateLoadBalancer(ctx, record.LoadBalancerID, func(rec *LoadBalancerRecord) (bool, error) {
		rec.State = StateDeleting
		rec.StateReason = "address reservation failed at create"
		return true, nil
	})
	if err != nil {
		// The record stays provisioning and keeps its name; the intent pass
		// reserves the addresses again.
		slog.ErrorContext(ctx, "CreateLoadBalancer: failed to mark the load balancer deleting", "lbId", record.LoadBalancerID, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	s.releaseLBNameClaim(ctx, record.Name, record.AccountID, record.LoadBalancerID)
	return reserveVIPError(cause, subnetID, requested)
}

// reserveVIPError maps an address reservation failure to the AWS error.
func reserveVIPError(err error, subnetID, requested string) error {
	switch {
	case errors.Is(err, ec2vpc.ErrVIPInUse):
		return awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
			"The private IPv4 address %s is already in use in subnet %s", requested, subnetID)
	case errors.Is(err, ec2vpc.ErrVIPNotUsable):
		return awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
			"The private IPv4 address %s is not an available address of subnet %s", requested, subnetID)
	case errors.Is(err, ec2vpc.ErrSubnetExhausted):
		return awserrors.Errorf(awserrors.ErrorInvalidSubnet,
			"The subnet %s is out of available addresses", subnetID)
	case awserrors.ValidErrorCodeFromError(err) == awserrors.ErrorInsufficientAddressCapacity:
		return awserrors.Errorf(awserrors.ErrorInvalidSubnet,
			"The public address pool of subnet %s is out of available addresses", subnetID)
	}
	return errors.New(awserrors.ErrorServerInternal)
}

const preserveClientIPKey = "preserve_client_ip.enabled"

// tgPreservesClientIP reports whether the group keeps the client address.
// UDP and TCP_UDP groups always do.
func tgPreservesClientIP(tg *TargetGroupRecord) bool {
	if tgPreservesClientIPAlways(tg) {
		return true
	}
	v, ok := tg.Attributes[preserveClientIPKey]
	if !ok || v == "" {
		v = DefaultTargetGroupAttributes(tg.Protocol, tg.TargetType)[preserveClientIPKey]
	}
	return v != "false"
}

func preservationOffError(tgArn string) error {
	return awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
		"Target group '%s' has client IP preservation disabled, which a network load balancer cannot serve here", tgArn)
}

// checkOVNListenerGroup refuses a group without client IP preservation for an
// OVN load balancer. The OVN realization does not support preservation off.
func checkOVNListenerGroup(lb *LoadBalancerRecord, tg *TargetGroupRecord) error {
	if lb == nil || lb.Realization != RealizationOVN || tgPreservesClientIP(tg) {
		return nil
	}
	return preservationOffError(tg.TargetGroupArn)
}

// checkOVNListenerProtocol refuses a TLS listener for an OVN load balancer.
// The OVN realization has no TLS tier yet, so it would drop the port.
func checkOVNListenerProtocol(lb *LoadBalancerRecord, protocol string) error {
	if lb == nil || lb.Realization != RealizationOVN || protocol != ProtocolTLS {
		return nil
	}
	return awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
		"Listener protocol '%s' is not supported by load balancer '%s'", protocol, lb.LoadBalancerArn)
}

// checkOVNGroupInUse refuses to turn preservation off on a group that a
// listener of an OVN load balancer forwards to. It reads only the keys of the
// group and the listeners they name.
func (s *ELBv2ServiceImpl) checkOVNGroupInUse(ctx context.Context, tgArn string) error {
	blocked, err := s.dependencyBlocks(ctx, dependencyTargetGroup, targetGroupID(tgArn), "")
	if err != nil {
		slog.ErrorContext(ctx, "failed to read the listeners of a target group", "tgArn", tgArn, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	if blocked {
		return preservationOffError(tgArn)
	}
	return nil
}

func tgPreservesClientIPAlways(tg *TargetGroupRecord) bool {
	return tg.Protocol == ProtocolUDP || tg.Protocol == ProtocolTCPUDP
}
