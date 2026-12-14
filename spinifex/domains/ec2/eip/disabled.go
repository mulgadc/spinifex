package eip

import (
	"context"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// DisabledEIPService serves EIP requests when the cluster has no external
// IPAM (external_mode "nat" or disabled): reads return AWS-faithful empty
// lists, mutations return UnsupportedOperation.
type DisabledEIPService struct {
	mode string
}

var _ EIPService = (*DisabledEIPService)(nil)

// NewDisabledEIPService returns the EIPService used when the cluster has no
// external IPAM; mode is the cluster's external_mode, "" when disabled.
func NewDisabledEIPService(mode string) *DisabledEIPService {
	return &DisabledEIPService{mode: mode}
}

// NoPublicIPError is the UnsupportedOperation returned for any request that
// needs a public IP on a cluster with no public pool.
func NoPublicIPError(mode string) error {
	if mode == "" {
		mode = "disabled"
	}
	return awserrors.Errorf(awserrors.ErrorUnsupportedOperation,
		"This cluster has no public IP pool (external mode %q), so it cannot allocate Elastic IP addresses or create public NAT gateways", mode)
}

func (s *DisabledEIPService) AllocateAddress(_ context.Context, _ *ec2.AllocateAddressInput, _ string) (*ec2.AllocateAddressOutput, error) {
	return nil, NoPublicIPError(s.mode)
}

func (s *DisabledEIPService) ReleaseAddress(_ context.Context, _ *ec2.ReleaseAddressInput, _ string) (*ec2.ReleaseAddressOutput, error) {
	return nil, NoPublicIPError(s.mode)
}

func (s *DisabledEIPService) AssociateAddress(_ context.Context, _ *ec2.AssociateAddressInput, _ string) (*ec2.AssociateAddressOutput, error) {
	return nil, NoPublicIPError(s.mode)
}

func (s *DisabledEIPService) DisassociateAddress(_ context.Context, _ *ec2.DisassociateAddressInput, _ string) (*ec2.DisassociateAddressOutput, error) {
	return nil, NoPublicIPError(s.mode)
}

func (s *DisabledEIPService) DescribeAddresses(_ context.Context, _ *ec2.DescribeAddressesInput, _ string) (*ec2.DescribeAddressesOutput, error) {
	return &ec2.DescribeAddressesOutput{Addresses: []*ec2.Address{}}, nil
}

func (s *DisabledEIPService) DescribeAddressesAttribute(_ context.Context, _ *ec2.DescribeAddressesAttributeInput, _ string) (*ec2.DescribeAddressesAttributeOutput, error) {
	return &ec2.DescribeAddressesAttributeOutput{Addresses: []*ec2.AddressAttribute{}}, nil
}
