package elbv2

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strconv"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// GatewayAdmission holds the gateway load balancer feature level for one write.
// The caller calls done exactly once on every path.
type GatewayAdmission func(ctx context.Context) (done func(), ok bool, err error)

// SetGatewayActivation installs the admission that gateway writes hold. Until it
// is set, a gateway type or a GENEVE protocol gets the answer it got before
// gateway load balancers existed.
func (s *ELBv2ServiceImpl) SetGatewayActivation(admit GatewayAdmission) { s.gatewayAdmit = admit }

// admitGateway holds the feature level for a gateway write, or answers as a
// release without gateway load balancers does.
func (s *ELBv2ServiceImpl) admitGateway(ctx context.Context, op string) (func(), error) {
	if s.gatewayAdmit == nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	done, ok, err := s.gatewayAdmit(ctx)
	if err != nil {
		done()
		slog.ErrorContext(ctx, op+": feature level read failed", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if !ok {
		done()
		return nil, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	return done, nil
}

// validateGatewayCreate applies the refusals AWS gives a gateway load balancer
// before any resource is made.
func (s *ELBv2ServiceImpl) validateGatewayCreate(ctx context.Context, input *elbv2.CreateLoadBalancerInput, subnets []string, accountID string) error {
	if aws.StringValue(input.Scheme) != "" {
		return awserrors.Errorf(awserrors.ErrorValidationError, "Scheme is not supported for Gateway Load Balancers.")
	}
	if len(input.SecurityGroups) > 0 {
		return awserrors.Errorf(awserrors.ErrorValidationError, "Security Groups are not supported for Gateway Load Balancers.")
	}
	for _, m := range input.SubnetMappings {
		if m != nil && aws.StringValue(m.PrivateIPv4Address) != "" {
			return awserrors.Errorf(awserrors.ErrorValidationError, "Private IPv4 specification is not supported on load balancers with type 'gateway'.")
		}
	}
	return s.checkGatewayMappings(ctx, subnets, accountID)
}

// checkGatewayMappings allows one subnet mapping. Two subnets in one zone get
// the AWS refusal; a second zone is beyond the single-node profile.
func (s *ELBv2ServiceImpl) checkGatewayMappings(ctx context.Context, subnets []string, accountID string) error {
	if len(subnets) <= 1 {
		return nil
	}
	if s.VPCService == nil {
		return errors.New(awserrors.ErrorELBv2AvailabilityZoneNotSupported)
	}
	zones := make(map[string]bool, len(subnets))
	for _, id := range subnets {
		sn, err := s.VPCService.GetSubnet(accountID, id)
		if err != nil || sn == nil {
			slog.DebugContext(ctx, "gateway subnet lookup failed", "subnet", id, "err", err)
			return errors.New(awserrors.ErrorELBv2SubnetNotFound)
		}
		if zones[sn.AvailabilityZone] {
			return awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
				"A load balancer cannot be attached to multiple subnets in the same Availability Zone")
		}
		zones[sn.AvailabilityZone] = true
	}
	return awserrors.Errorf(awserrors.ErrorELBv2AvailabilityZoneNotSupported,
		"Gateway Load Balancers support one Availability Zone in this release")
}

// gatewayManagedSGName is the group that keeps a gateway load balancer's port
// in a port group. AWS shows the interface with no groups.
func gatewayManagedSGName(lbID string) string {
	return "spinifex-gwlb-" + lbID
}

// createGatewayManagedSG makes the gateway's group and opens it to all
// traffic, because AWS applies no group to a gateway load balancer.
func (s *ELBv2ServiceImpl) createGatewayManagedSG(ctx context.Context, lbID, lbArn, subnetID, accountID string) (string, error) {
	subnet, err := s.VPCService.GetSubnet(accountID, subnetID)
	if err != nil {
		return "", fmt.Errorf("resolve subnet %s vpc: %w", subnetID, err)
	}
	if subnet == nil || subnet.VpcId == "" {
		return "", fmt.Errorf("subnet %s has no vpc", subnetID)
	}
	out, err := s.VPCService.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
		GroupName:   aws.String(gatewayManagedSGName(lbID)),
		Description: aws.String("Managed group for Gateway Load Balancer " + lbID),
		VpcId:       aws.String(subnet.VpcId),
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String("security-group"),
			Tags: []*ec2.Tag{
				{Key: aws.String(elbv2ManagedByTag), Value: aws.String(elbv2ManagedByValue)},
				{Key: aws.String(elbv2LBTag), Value: aws.String(lbArn)},
			},
		}},
	}, accountID)
	if err != nil {
		return "", fmt.Errorf("create gateway SG: %w", err)
	}
	if out == nil || aws.StringValue(out.GroupId) == "" {
		return "", errors.New("CreateSecurityGroup returned empty GroupId")
	}
	sgID := aws.StringValue(out.GroupId)
	if _, err := s.VPCService.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId: aws.String(sgID),
		IpPermissions: []*ec2.IpPermission{{
			IpProtocol: aws.String("-1"),
			IpRanges:   []*ec2.IpRange{{CidrIp: aws.String("0.0.0.0/0")}},
		}},
	}, accountID); err != nil && !awserrors.IsErrorCode(err, awserrors.ErrorInvalidPermissionDuplicate) {
		s.deleteNLBManagedSG(ctx, sgID, accountID)
		return "", fmt.Errorf("open gateway SG: %w", err)
	}
	return sgID, nil
}

// createLBInterface creates a load balancer's interface. A gateway's interface
// has its own type and no source/destination check, as in AWS.
func (s *ELBv2ServiceImpl) createLBInterface(ctx context.Context, in *ec2.CreateNetworkInterfaceInput, lbType, accountID string) (*ec2.CreateNetworkInterfaceOutput, error) {
	if lbType != LoadBalancerTypeGateway {
		return s.VPCService.CreateNetworkInterface(ctx, in, accountID)
	}
	return s.VPCService.CreateManagedNetworkInterface(ctx, in, accountID, ec2vpc.ManagedInterface{
		InterfaceType:           ec2vpc.InterfaceTypeGatewayLoadBalancer,
		SourceDestCheckDisabled: true,
	})
}

// refuseGatewaySetSubnets keeps every existing subnet and allows no second
// mapping. The same set is an idempotent no-op.
func (s *ELBv2ServiceImpl) refuseGatewaySetSubnets(ctx context.Context, lb *LoadBalancerRecord, desired []string, accountID string) error {
	want := make(map[string]bool, len(desired))
	for _, sn := range desired {
		want[sn] = true
	}
	for _, sn := range lb.Subnets {
		if !want[sn] {
			return awserrors.Errorf(awserrors.ErrorValidationError,
				"Subnet removal is not supported for Gateway Load Balancers. You must specify all existing subnets along with any new ones")
		}
	}
	return s.checkGatewayMappings(ctx, desired, accountID)
}

// checkGENEVEPort requires port 6081, with the AWS text for a missing port and
// for a wrong one.
func checkGENEVEPort(port *int64, wrong string) error {
	if port == nil {
		return awserrors.Errorf(awserrors.ErrorValidationError, "A port must be specified")
	}
	if *port != GENEVEPort {
		return awserrors.Errorf(awserrors.ErrorValidationError, "%s", wrong)
	}
	return nil
}

// checkGENEVEHealthCheckProtocol allows the probes a GENEVE group can run.
func checkGENEVEHealthCheckProtocol(protocol string) error {
	switch protocol {
	case ProtocolTCP, ProtocolHTTP, ProtocolHTTPS:
		return nil
	}
	return awserrors.Errorf(awserrors.ErrorValidationError, "Health check protocol '%s' must be one of 'TCP, HTTP, HTTPS'", protocol)
}

// privateTargetRanges are the ranges AWS allows for an IP target outside the
// group's VPC: RFC 1918 and RFC 6598.
var privateTargetRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
}

// checkGENEVETargetAddress refuses an IP target that is not in the group's VPC
// and not in a private range, with the AWS text.
func (s *ELBv2ServiceImpl) checkGENEVETargetAddress(ctx context.Context, tg *TargetGroupRecord, ip string) error {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return errors.New(awserrors.ErrorInvalidParameterValue)
	}
	for _, p := range privateTargetRanges {
		if p.Contains(addr) {
			return nil
		}
	}
	if cidr, err := s.vpcCIDR(ctx, tg.VpcId, tg.AccountID); err == nil {
		if p, err := netip.ParsePrefix(cidr); err == nil && p.Contains(addr) {
			return nil
		}
	}
	return awserrors.Errorf(awserrors.ErrorValidationError,
		"The IP address '%s' is not allowed, as it must be an address from a VPC subnet, RFC1918, or RFC6598", ip)
}

// GENEVE target group attribute keys and values, as AWS names them.
const (
	AttrStickinessEnabled         = "stickiness.enabled"
	AttrStickinessType            = "stickiness.type"
	AttrFailoverOnDeregistration  = "target_failover.on_deregistration"
	AttrFailoverOnUnhealthy       = "target_failover.on_unhealthy"
	AttrResetOnDeregistration     = "send_tcp_reset.on_deregistration.enabled"
	AttrResetOnUnhealthy          = "send_tcp_reset.on_unhealthy.enabled"
	StickinessSourceIPDestIPProto = "source_ip_dest_ip_proto"
	StickinessSourceIPDestIP      = "source_ip_dest_ip"
	FailoverNoRebalance           = "no_rebalance"
	FailoverRebalance             = "rebalance"
)

// validateGENEVEAttribute checks one GENEVE group value. A reset is refused
// until the node can send one.
func validateGENEVEAttribute(key, value string) error {
	switch key {
	case AttrStickinessType:
		if value != StickinessSourceIPDestIPProto && value != StickinessSourceIPDestIP {
			return awserrors.Errorf(awserrors.ErrorValidationError, "'%s' must be one of [%s, %s]", value, StickinessSourceIPDestIPProto, StickinessSourceIPDestIP)
		}
	case AttrFailoverOnDeregistration, AttrFailoverOnUnhealthy:
		if value != FailoverNoRebalance && value != FailoverRebalance {
			return awserrors.Errorf(awserrors.ErrorValidationError, "'%s' must be one of [%s, %s]", value, FailoverNoRebalance, FailoverRebalance)
		}
	case AttrStickinessEnabled:
		if value != "true" && value != "false" {
			return awserrors.Errorf(awserrors.ErrorValidationError, "'%s' must be one of [true, false]", value)
		}
	case AttrResetOnDeregistration, AttrResetOnUnhealthy:
		switch value {
		case "false":
		case "true":
			return awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest, "Target group attribute key '%s' cannot be enabled in this release", key)
		default:
			return awserrors.Errorf(awserrors.ErrorValidationError, "'%s' must be one of [true, false]", value)
		}
	case "deregistration_delay.timeout_seconds":
		if n, err := strconv.Atoi(value); err != nil || n < 0 || n > 3600 {
			return awserrors.Errorf(awserrors.ErrorValidationError, "'%s' value '%s' must be between '0-3600' inclusive", key, value)
		}
	}
	return nil
}

// validateFailoverPair requires the two failover keys together and equal.
func validateFailoverPair(pairs []attrPair) error {
	var dereg, unhealthy *string
	for i := range pairs {
		switch pairs[i].Key {
		case AttrFailoverOnDeregistration:
			dereg = &pairs[i].Value
		case AttrFailoverOnUnhealthy:
			unhealthy = &pairs[i].Value
		}
	}
	if dereg == nil && unhealthy == nil {
		return nil
	}
	if dereg == nil || unhealthy == nil || *dereg != *unhealthy {
		return awserrors.Errorf(awserrors.ErrorValidationError,
			"Target group attribute keys '%s' and '%s' must both be set to the same value for this target group", AttrFailoverOnUnhealthy, AttrFailoverOnDeregistration)
	}
	return nil
}

// errGatewayListenerPort is the AWS refusal of a protocol or port on a gateway listener.
func errGatewayListenerPort() error {
	return awserrors.Errorf(awserrors.ErrorValidationError, "A port cannot be specified for gateway listeners")
}

// incompatibleGroupError refuses a group the listener cannot forward to. AWS
// answers a gateway listener as if a non-GENEVE group did not exist.
func incompatibleGroupError(listenerProtocol, tgArn string) error {
	if listenerProtocol == "" {
		return awserrors.Errorf(awserrors.ErrorELBv2TargetGroupNotFound, "Target groups '[%s]' not found", tgArn)
	}
	return errors.New(awserrors.ErrorInvalidParameterValue)
}

// gatewayTrunk is a gateway node's endpoint trunk: a NIC with no address
// whose port carries each endpoint as a VLAN. Other types have none.
func gatewayTrunk(lbType, lbID string) *TrunkInput {
	if lbType != LoadBalancerTypeGateway {
		return nil
	}
	return &TrunkInput{Port: topology.TrunkPort(lbID), MAC: networkids.TrunkMAC(lbID)}
}

// withTrunk adds the trunk's NIC, which has no address, after the extra ENIs.
func withTrunk(nics []NICConfig, trunk *TrunkInput) []NICConfig {
	if trunk == nil {
		return nics
	}
	return append(nics, NICConfig{MAC: trunk.MAC})
}
