package elbv2

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	resourcearn "github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// SetIpAddressType sets the LB IP address type; only "ipv4" is accepted.
func (s *ELBv2ServiceImpl) SetIpAddressType(ctx context.Context, input *elbv2.SetIpAddressTypeInput, accountID string) (*elbv2.SetIpAddressTypeOutput, error) {
	if input == nil || input.LoadBalancerArn == nil || *input.LoadBalancerArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if input.IpAddressType == nil || *input.IpAddressType == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	switch *input.IpAddressType {
	case IPAddressTypeIPv4:
	case elbv2.IpAddressTypeDualstack, elbv2.IpAddressTypeDualstackWithoutPublicIpv4:
		// Subnets here are IPv4-only, so a dual-stack type always lacks IPv6 subnets.
		return nil, awserrors.Errorf(awserrors.ErrorValidationError, "You must specify subnets with an associated IPv6 CIDR block.")
	default:
		return nil, errors.New(awserrors.ErrorELBv2InvalidConfigurationRequest)
	}

	lb, err := s.store.GetLoadBalancerByArn(ctx, *input.LoadBalancerArn)
	if err != nil {
		slog.ErrorContext(ctx, "SetIpAddressType: failed to get LB", "arn", *input.LoadBalancerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if lb == nil || lb.AccountID != accountID {
		return nil, errors.New(awserrors.ErrorELBv2LoadBalancerNotFound)
	}
	// The address-family update below applies to the appliance realization only.
	if lb.Realization != "" {
		return nil, awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
			"SetIpAddressType is not supported for load balancer %s with realization %q.", lb.LoadBalancerID, lb.Realization)
	}

	if lb.IPAddressType != IPAddressTypeIPv4 {
		lb.IPAddressType = IPAddressTypeIPv4
		if _, err := s.store.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(rec *LoadBalancerRecord) (bool, error) {
			rec.IPAddressType = lb.IPAddressType
			return true, nil
		}); err != nil {
			slog.ErrorContext(ctx, "SetIpAddressType: failed to persist LB", "arn", *input.LoadBalancerArn, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	return &elbv2.SetIpAddressTypeOutput{
		IpAddressType: aws.String(lb.IPAddressType),
	}, nil
}

// SetSecurityGroups replaces the security groups on an ALB, re-attaching them
// to every ENI via ModifyNetworkInterfaceAttribute before persisting.
func (s *ELBv2ServiceImpl) SetSecurityGroups(ctx context.Context, input *elbv2.SetSecurityGroupsInput, accountID string) (*elbv2.SetSecurityGroupsOutput, error) {
	if input == nil || input.LoadBalancerArn == nil || *input.LoadBalancerArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if len(input.SecurityGroups) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	lb, err := s.store.GetLoadBalancerByArn(ctx, *input.LoadBalancerArn)
	if err != nil {
		slog.ErrorContext(ctx, "SetSecurityGroups: failed to get LB", "arn", *input.LoadBalancerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if lb == nil || lb.AccountID != accountID {
		return nil, errors.New(awserrors.ErrorELBv2LoadBalancerNotFound)
	}
	// Group changes re-attach appliance ENIs, which only the appliance
	// realization owns. An OVN load balancer stores the groups for its intent.
	if lb.State == StateDeleting {
		return nil, errors.New(awserrors.ErrorELBv2LoadBalancerNotFound)
	}
	if lb.Realization != "" && lb.Realization != RealizationOVN {
		return nil, awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
			"SetSecurityGroups is not supported for load balancer %s with realization %q.", lb.LoadBalancerID, lb.Realization)
	}

	if lb.Type == LoadBalancerTypeGateway {
		return nil, awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
			"SetSecurityGroups is not supported for load balancers of type 'gateway'")
	}

	// SGs are fixed at create time on NLBs: they can be replaced on an NLB created
	// with SGs, but not added to one created without (it carries the managed SG
	// instead). ALBs always allow SetSecurityGroups. The empty-input case is
	// already rejected above, so this never strips an SG-NLB to zero.
	if lb.Type == LoadBalancerTypeNetwork && len(lb.SecurityGroups) == 0 {
		return nil, errors.New(awserrors.ErrorELBv2InvalidConfigurationRequest)
	}

	sgs := make([]string, 0, len(input.SecurityGroups))
	for _, sg := range input.SecurityGroups {
		if sg == nil || *sg == "" {
			return nil, errors.New(awserrors.ErrorInvalidParameterValue)
		}
		sgs = append(sgs, *sg)
	}
	if len(sgs) > maxLBSecurityGroups {
		return nil, errors.New(awserrors.ErrorELBv2InvalidConfigurationRequest)
	}

	if lb.Realization == RealizationOVN {
		if err := s.checkOVNSecurityGroups(ctx, lb.VpcId, sgs, accountID); err != nil {
			return nil, err
		}
		if err := s.store.PutDependencyKeys(ctx, lb.LoadBalancerID, dependencySecurityGroup, sgs); err != nil {
			slog.ErrorContext(ctx, "SetSecurityGroups: failed to mark security groups in use", "arn", *input.LoadBalancerArn, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	} else if s.VPCService != nil {
		// Re-attach to each ENI; failure aborts before the record is persisted.
		for _, eniID := range lb.ENIs {
			if _, err := s.VPCService.ModifyNetworkInterfaceAttribute(ctx, &ec2.ModifyNetworkInterfaceAttributeInput{
				NetworkInterfaceId: aws.String(eniID),
				Groups:             aws.StringSlice(sgs),
			}, accountID); err != nil {
				slog.ErrorContext(ctx, "SetSecurityGroups: failed to update ENI groups", "arn", *input.LoadBalancerArn, "eni", eniID, "err", err)
				return nil, err
			}
		}
	}

	lb.SecurityGroups = sgs
	if _, err := s.store.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(rec *LoadBalancerRecord) (bool, error) {
		rec.SecurityGroups = sgs
		return true, nil
	}); err != nil {
		slog.ErrorContext(ctx, "SetSecurityGroups: failed to persist LB", "arn", *input.LoadBalancerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}

	return &elbv2.SetSecurityGroupsOutput{
		SecurityGroupIds: aws.StringSlice(sgs),
	}, nil
}

// SetSubnets does a full add+remove of the LB's subnets and their ENIs.
// Because ENI hotplug is not supported, the LB VM is relaunched with the new ENI set.
func (s *ELBv2ServiceImpl) SetSubnets(ctx context.Context, input *elbv2.SetSubnetsInput, accountID string) (*elbv2.SetSubnetsOutput, error) {
	if input == nil || input.LoadBalancerArn == nil || *input.LoadBalancerArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	desired := flattenSubnetIDs(input.Subnets, input.SubnetMappings)
	if len(desired) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}

	lb, err := s.store.GetLoadBalancerByArn(ctx, *input.LoadBalancerArn)
	if err != nil {
		slog.ErrorContext(ctx, "SetSubnets: failed to get LB", "arn", *input.LoadBalancerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if lb == nil || lb.AccountID != accountID {
		return nil, errors.New(awserrors.ErrorELBv2LoadBalancerNotFound)
	}
	// Subnet changes rebuild appliance ENIs and the LB VM, which only the
	// appliance realization has.
	if lb.Realization != "" {
		return nil, awserrors.Errorf(awserrors.ErrorELBv2InvalidConfigurationRequest,
			"SetSubnets is not supported for load balancer %s with realization %q.", lb.LoadBalancerID, lb.Realization)
	}

	if lb.Type == LoadBalancerTypeGateway {
		if err := s.refuseGatewaySetSubnets(ctx, lb, desired, accountID); err != nil {
			return nil, err
		}
	}

	current := subnetENIMap(lb)
	desiredSet := make(map[string]bool, len(desired))
	for _, sn := range desired {
		desiredSet[sn] = true
	}

	var toAdd, toRemove []string
	for _, sn := range desired {
		if _, ok := current[sn]; !ok {
			toAdd = append(toAdd, sn)
		}
	}
	for sn := range current {
		if !desiredSet[sn] {
			toRemove = append(toRemove, sn)
		}
	}

	if len(toAdd) == 0 && len(toRemove) == 0 {
		return s.setSubnetsOutput(ctx, lb), nil // idempotent — no change
	}

	// No VPC service: just record the subnet set (launcher-less / test deployments).
	if s.VPCService == nil {
		lb.Subnets = desired
		lb.AvailZones = rebuildAvailZones(desired, lb.AvailZones, nil)
		if _, err := s.store.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(rec *LoadBalancerRecord) (bool, error) {
			rec.Subnets = lb.Subnets
			rec.AvailZones = lb.AvailZones
			return true, nil
		}); err != nil {
			slog.ErrorContext(ctx, "SetSubnets: failed to persist LB", "arn", *input.LoadBalancerArn, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		return s.setSubnetsOutput(ctx, lb), nil
	}

	// Exclude data-path repair before any ENI or VM call. It stays excluded once the
	// VM is terminated and is lifted when the new VM is published.
	if err := s.store.SuspendLBHealth(ctx, lb.LoadBalancerID); err != nil {
		slog.ErrorContext(ctx, "SetSubnets: failed to suspend data-path repair", "arn", *input.LoadBalancerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	resume := func() {
		if err := s.store.ResumeLBHealth(ctx, lb.LoadBalancerID, ""); err != nil {
			slog.WarnContext(ctx, "SetSubnets: failed to lift data-path suspension", "lbId", lb.LoadBalancerID, "err", err)
		}
	}

	// Create ENIs for added subnets; roll back on failure to avoid leaks.
	newENIBySubnet := make(map[string]string, len(toAdd))
	newAZBySubnet := make(map[string]string, len(toAdd))
	rollbackNewENIs := func() {
		for _, created := range newENIBySubnet {
			if _, delErr := s.VPCService.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{
				NetworkInterfaceId: aws.String(created),
			}, accountID); delErr != nil && !awserrors.IsNotFound(delErr) {
				slog.ErrorContext(ctx, "SetSubnets: rollback failed to delete ENI", "eni", created, "err", delErr)
			}
		}
	}
	for _, subnetID := range toAdd {
		eniID, az, eniErr := s.createLBENI(ctx, subnetID, lb, accountID)
		if eniErr != nil {
			rollbackNewENIs()
			resume()
			slog.ErrorContext(ctx, "SetSubnets: failed to create ENI", "subnet", subnetID, "err", eniErr)
			return nil, errors.New(awserrors.ErrorELBv2SubnetNotFound)
		}
		newENIBySubnet[subnetID] = eniID
		newAZBySubnet[subnetID] = az
	}

	// Assemble the new ENI set in desired-subnet order (primary = first subnet).
	newENIs := make([]string, 0, len(desired))
	for _, sn := range desired {
		if eniID, ok := current[sn]; ok {
			newENIs = append(newENIs, eniID)
		} else {
			newENIs = append(newENIs, newENIBySubnet[sn])
		}
	}

	// Terminate the LB VM before reshaping its ENI set, then relaunch on the new set.
	if lb.InstanceID != "" && s.InstanceLauncher != nil {
		if err := s.InstanceLauncher.TerminateSystemInstance(lb.InstanceID); err != nil {
			rollbackNewENIs()
			resume()
			slog.ErrorContext(ctx, "SetSubnets: failed to terminate LB VM for relaunch", "arn", *input.LoadBalancerArn, "instanceId", lb.InstanceID, "err", err)
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
	}

	removed := make(map[string]bool, len(toRemove))
	for _, sn := range toRemove {
		removed[current[sn]] = true
	}

	// Detach the ENIs that survive the reshape: TerminateSystemInstance doesn't
	// clear in-use status, and these are re-attached to the relaunched VM.
	for _, eniID := range current {
		if removed[eniID] {
			continue
		}
		if detachErr := s.VPCService.DetachENI(ctx, accountID, eniID); detachErr != nil {
			slog.WarnContext(ctx, "SetSubnets: failed to detach ENI before relaunch", "eni", eniID, "err", detachErr)
		}
	}

	// ENIs for removed subnets go through the single detach+delete flow. Two
	// separate calls let a lagging replica's re-read decide the outcome and
	// leak the ENI; force is correct because the LB owns them.
	for _, sn := range toRemove {
		eniID := current[sn]
		if _, delErr := s.VPCService.DetachAndDeleteENI(ctx, accountID, eniID, true); delErr != nil && !awserrors.IsNotFound(delErr) {
			slog.ErrorContext(ctx, "SetSubnets: failed to delete removed ENI", "subnet", sn, "eni", eniID, "err", delErr)
		}
	}

	launch := s.launchLBVM(ctx, lb.LoadBalancerID, lb.Scheme, newENIs, desired, accountID, lb.CrossAccountENIs, gatewayTrunk(lb.Type, lb.LoadBalancerID))
	availZones := rebuildAvailZones(desired, lb.AvailZones, newAZBySubnet)
	if launch.publicIP != "" && len(availZones) > 0 {
		availZones[0].PublicIP = launch.publicIP
	}

	lb.Subnets = desired
	lb.ENIs = newENIs
	lb.AvailZones = availZones
	lb.InstanceID = launch.instanceID
	lb.VPCIP = launch.vpcIP
	lb.HostPorts = launch.hostPorts
	lb.State, lb.StateReason = s.lbStateAfterLaunch(launch, lb.Scheme)

	if _, err := s.store.UpdateLoadBalancer(ctx, lb.LoadBalancerID, func(rec *LoadBalancerRecord) (bool, error) {
		rec.Subnets = lb.Subnets
		rec.ENIs = lb.ENIs
		rec.AvailZones = lb.AvailZones
		rec.InstanceID = lb.InstanceID
		rec.VPCIP = lb.VPCIP
		rec.HostPorts = lb.HostPorts
		rec.State = lb.State
		rec.StateReason = lb.StateReason
		return true, nil
	}); err != nil {
		slog.ErrorContext(ctx, "SetSubnets: failed to persist LB", "arn", *input.LoadBalancerArn, "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	// The relaunched VM has a new instance ID; drop the memoised recovery index.
	s.invalidateRecoveryLBIndex()
	if err := s.store.ResumeLBHealth(ctx, lb.LoadBalancerID, lb.InstanceID); err != nil {
		slog.WarnContext(ctx, "SetSubnets: failed to lift data-path suspension", "lbId", lb.LoadBalancerID, "err", err)
	}

	slog.InfoContext(ctx, "SetSubnets completed", "arn", *input.LoadBalancerArn, "subnets", len(desired), "added", len(toAdd), "removed", len(toRemove), "state", lb.State)
	return s.setSubnetsOutput(ctx, lb), nil
}

// flattenSubnetIDs deduplicates the explicit Subnets list and the SubnetMappings
// list into one ordered subnet-ID slice. LBC supplies ALB subnets via
// SubnetMappings, so both sources must be honoured wherever subnets are read.
func flattenSubnetIDs(subnets []*string, mappings []*elbv2.SubnetMapping) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(sn string) {
		if sn != "" && !seen[sn] {
			seen[sn] = true
			out = append(out, sn)
		}
	}
	for _, sn := range subnets {
		if sn != nil {
			add(*sn)
		}
	}
	for _, m := range mappings {
		if m != nil && m.SubnetId != nil {
			add(*m.SubnetId)
		}
	}
	return out
}

// subnetENIMap pairs each current subnet with its ENI using the parallel Subnets/ENIs arrays.
func subnetENIMap(lb *LoadBalancerRecord) map[string]string {
	m := make(map[string]string, len(lb.Subnets))
	for i, sn := range lb.Subnets {
		if i < len(lb.ENIs) {
			m[sn] = lb.ENIs[i]
		}
	}
	return m
}

// lbENIDescription is the AWS description of a load balancer's interface.
func lbENIDescription(arnPathSegment, name, lbID string) string {
	return fmt.Sprintf("ELB %s/%s/%s", arnPathSegment, name, lbID)
}

// createLBENI creates a managed ENI in the given subnet, returning the ENI ID and AZ.
func (s *ELBv2ServiceImpl) createLBENI(ctx context.Context, subnetID string, lb *LoadBalancerRecord, accountID string) (eniID, az string, err error) {
	eniIn := &ec2.CreateNetworkInterfaceInput{
		SubnetId:    aws.String(subnetID),
		Description: aws.String(lbENIDescription(resourcearn.ELBv2LBPathSegment(lb.Type), lb.Name, lb.LoadBalancerID)),
		TagSpecifications: []*ec2.TagSpecification{
			{
				ResourceType: aws.String("network-interface"),
				Tags: []*ec2.Tag{
					{Key: aws.String(elbv2ManagedByTag), Value: aws.String(elbv2ManagedByValue)},
					{Key: aws.String(elbv2LBTag), Value: aws.String(lb.LoadBalancerArn)},
				},
			},
		},
	}
	if groups := lbENIGroups(lb); len(groups) > 0 {
		eniIn.Groups = aws.StringSlice(groups)
	}
	out, err := s.createLBInterface(ctx, eniIn, lb.Type, accountID)
	if err != nil {
		return "", "", err
	}
	eni := out.NetworkInterface
	return aws.StringValue(eni.NetworkInterfaceId), aws.StringValue(eni.AvailabilityZone), nil
}

// rebuildAvailZones builds the AZ list for the new subnet set, preserving existing
// zone names and using newAZBySubnet for additions. PublicIP is cleared.
func rebuildAvailZones(subnets []string, existing []AvailZoneInfo, newAZBySubnet map[string]string) []AvailZoneInfo {
	bySubnet := make(map[string]AvailZoneInfo, len(existing))
	for _, az := range existing {
		bySubnet[az.SubnetId] = az
	}
	out := make([]AvailZoneInfo, 0, len(subnets))
	for _, sn := range subnets {
		if az, ok := bySubnet[sn]; ok {
			out = append(out, AvailZoneInfo{ZoneName: az.ZoneName, SubnetId: sn})
			continue
		}
		out = append(out, AvailZoneInfo{ZoneName: newAZBySubnet[sn], SubnetId: sn})
	}
	return out
}

// lbStateAfterLaunch returns the post-launch state and failure reason:
// provisioning if the VM came up, failed if the launch failed or if an
// internal LB has no mgmt return route.
func (s *ELBv2ServiceImpl) lbStateAfterLaunch(launch lbVMLaunch, scheme string) (string, string) {
	if launch.instanceID == "" {
		if launch.failed {
			return StateFailed, launch.failReason
		}
		return StateActive, ""
	}
	if scheme == SchemeInternal {
		if gw, tgt := s.resolveMgmtRoute(scheme); gw == "" || tgt == "" {
			slog.Error("SetSubnets: internal LB has no mgmt return route; marking failed (lb-agent cannot heartbeat AWSGW)",
				"mgmtBridgeIP", s.MgmtBridgeIP, "advertiseIP", s.AdvertiseIP)
			return StateFailed, "internal LB has no mgmt return route (lb-agent cannot heartbeat AWSGW)"
		}
	}
	return StateProvisioning, ""
}

// setSubnetsOutput builds the SetSubnets response from the persisted record.
func (s *ELBv2ServiceImpl) setSubnetsOutput(ctx context.Context, lb *LoadBalancerRecord) *elbv2.SetSubnetsOutput {
	sdk := s.lbRecordToSDK(ctx, lb)
	return &elbv2.SetSubnetsOutput{
		AvailabilityZones: sdk.AvailabilityZones,
		IpAddressType:     aws.String(lb.IPAddressType),
	}
}
