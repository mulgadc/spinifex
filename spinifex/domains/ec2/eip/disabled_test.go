package eip

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDisabledEIPService_DescribeReturnsEmpty(t *testing.T) {
	t.Parallel()
	s := NewDisabledEIPService("")

	out, err := s.DescribeAddresses(context.Background(), &ec2.DescribeAddressesInput{}, "123456789012")
	require.NoError(t, err)
	require.NotNil(t, out.Addresses)
	assert.Empty(t, out.Addresses)

	attrOut, err := s.DescribeAddressesAttribute(context.Background(), &ec2.DescribeAddressesAttributeInput{}, "123456789012")
	require.NoError(t, err)
	require.NotNil(t, attrOut.Addresses)
	assert.Empty(t, attrOut.Addresses)
}

func TestDisabledEIPService_MutationsUnsupported(t *testing.T) {
	t.Parallel()
	s := NewDisabledEIPService("")
	ctx, acct := context.Background(), "123456789012"

	errs := map[string]error{}
	_, errs["AllocateAddress"] = s.AllocateAddress(ctx, &ec2.AllocateAddressInput{}, acct)
	_, errs["ReleaseAddress"] = s.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{}, acct)
	_, errs["AssociateAddress"] = s.AssociateAddress(ctx, &ec2.AssociateAddressInput{}, acct)
	_, errs["DisassociateAddress"] = s.DisassociateAddress(ctx, &ec2.DisassociateAddressInput{}, acct)
	for name, err := range errs {
		code, msg, ok := awserrors.ResolveErrorDetail(err)
		require.True(t, ok, "%s: unresolvable error: %v", name, err)
		assert.Equal(t, awserrors.ErrorUnsupportedOperation, code, name)
		assert.Contains(t, msg, `external mode "disabled"`, name)
	}
}

func TestNoPublicIPError_NamesMode(t *testing.T) {
	t.Parallel()
	_, msg, ok := awserrors.ResolveErrorDetail(NoPublicIPError("nat"))
	require.True(t, ok)
	assert.Contains(t, msg, `external mode "nat"`)
}
