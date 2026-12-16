package daemon

import (
	"context"
	"errors"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// daemonENICreator adapts the daemon's VPCServiceImpl to the
// ec2instance.ENICreator interface so RunInstances can stay free of
// the wider VPC service surface. Returned subnet records are translated to
// ec2instance.SubnetInfo to avoid a cyclic instance↔vpc import.
type daemonENICreator struct {
	d *Daemon
}

var _ ec2instance.ENICreator = (*daemonENICreator)(nil)

func (a *daemonENICreator) GetDefaultSubnet(_ context.Context, accountID string) (*ec2instance.SubnetInfo, error) {
	rec, err := a.d.vpcService.GetDefaultSubnet(accountID)
	if err != nil {
		return nil, err
	}
	return &ec2instance.SubnetInfo{
		SubnetID:            rec.SubnetId,
		VpcID:               rec.VpcId,
		MapPublicIpOnLaunch: rec.MapPublicIpOnLaunch,
	}, nil
}

func (a *daemonENICreator) GetSubnet(_ context.Context, accountID, subnetID string) (*ec2instance.SubnetInfo, error) {
	rec, err := a.d.vpcService.GetSubnet(accountID, subnetID)
	if err != nil {
		return nil, err
	}
	return &ec2instance.SubnetInfo{
		SubnetID:            rec.SubnetId,
		VpcID:               rec.VpcId,
		MapPublicIpOnLaunch: rec.MapPublicIpOnLaunch,
	}, nil
}

func (a *daemonENICreator) GetENI(_ context.Context, accountID, eniID string) (*ec2instance.ENIInfo, error) {
	rec, err := a.d.vpcService.GetENIRecord(accountID, eniID)
	if err != nil {
		return nil, err
	}
	return &ec2instance.ENIInfo{
		NetworkInterfaceID:  rec.NetworkInterfaceId,
		SubnetID:            rec.SubnetId,
		VpcID:               rec.VpcId,
		PrivateIpAddress:    rec.PrivateIpAddress,
		MacAddress:          rec.MacAddress,
		Description:         rec.Description,
		Status:              rec.Status,
		SecurityGroupIDs:    rec.SecurityGroupIds,
		PublicIpAddress:     rec.PublicIpAddress,
		PublicIpPool:        rec.PublicIpPool,
		DeleteOnTermination: rec.DeletesOnTermination(),
		SourceDestCheck:     rec.SourceDestCheckEnabled(),
	}, nil
}

func (a *daemonENICreator) CreateNetworkInterface(ctx context.Context, input *ec2.CreateNetworkInterfaceInput, accountID string) (*ec2.CreateNetworkInterfaceOutput, error) {
	return a.d.vpcService.CreateNetworkInterface(ctx, input, accountID)
}

func (a *daemonENICreator) AttachENI(_ context.Context, accountID, eniID, instanceID string, deviceIndex int64) (string, error) {
	return a.d.vpcService.AttachENI(accountID, eniID, instanceID, deviceIndex)
}

func (a *daemonENICreator) DetachENI(ctx context.Context, accountID, eniID string) error {
	return a.d.vpcService.DetachENI(ctx, accountID, eniID)
}

func (a *daemonENICreator) UpdateENIPublicIP(_ context.Context, accountID, eniID, publicIP, poolName string) error {
	return a.d.vpcService.UpdateENIPublicIP(accountID, eniID, publicIP, poolName)
}

func (a *daemonENICreator) SwapENIPublicIP(ctx context.Context, accountID, eniID, from, to, poolName string) (bool, error) {
	return a.d.vpcService.SwapENIPublicIP(ctx, accountID, eniID, from, to, poolName)
}

func (a *daemonENICreator) ENIHasEIP(ctx context.Context, accountID, eniID string) (bool, error) {
	return a.d.vpcService.ENIHasEIP(ctx, accountID, eniID)
}

func (a *daemonENICreator) ListInstanceENIs(_ context.Context, accountID, instanceID string) ([]ec2instance.ENIInfo, error) {
	records, err := a.d.vpcService.ListInstanceENIs(accountID, instanceID)
	if err != nil {
		return nil, err
	}
	out := make([]ec2instance.ENIInfo, 0, len(records))
	for _, rec := range records {
		out = append(out, ec2instance.ENIInfo{
			NetworkInterfaceID:  rec.NetworkInterfaceId,
			SubnetID:            rec.SubnetId,
			VpcID:               rec.VpcId,
			PrivateIpAddress:    rec.PrivateIpAddress,
			MacAddress:          rec.MacAddress,
			Status:              rec.Status,
			SecurityGroupIDs:    rec.SecurityGroupIds,
			DeleteOnTermination: rec.DeletesOnTermination(),
			SourceDestCheck:     rec.SourceDestCheckEnabled(),
		})
	}
	return out, nil
}

func (a *daemonENICreator) SetENISecurityGroups(ctx context.Context, accountID, eniID string, groupIDs []string) ([]*ec2.GroupIdentifier, error) {
	if _, err := a.d.vpcService.ModifyNetworkInterfaceAttribute(ctx, &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniID),
		Groups:             aws.StringSlice(groupIDs),
	}, accountID); err != nil {
		return nil, err
	}
	out, err := a.d.vpcService.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
		NetworkInterfaceIds: []*string{aws.String(eniID)},
	}, accountID)
	if err != nil {
		return nil, err
	}
	if len(out.NetworkInterfaces) != 1 {
		return nil, errors.New(awserrors.ErrorInvalidNetworkInterfaceIDNotFound)
	}
	return out.NetworkInterfaces[0].Groups, nil
}

func (a *daemonENICreator) SetENISourceDestCheck(ctx context.Context, accountID, eniID string, enabled bool) error {
	_, err := a.d.vpcService.ModifyNetworkInterfaceAttribute(ctx, &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: aws.String(eniID),
		SourceDestCheck:    &ec2.AttributeBooleanValue{Value: aws.Bool(enabled)},
	}, accountID)
	return err
}
