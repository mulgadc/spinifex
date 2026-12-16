package elbv2

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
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
