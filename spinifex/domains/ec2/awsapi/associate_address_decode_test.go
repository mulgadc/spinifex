package awsapi

import (
	"testing"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/query"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A present, empty PrivateIpAddress reaches the EIP service as an empty value,
// not as an omitted one, so the service can refuse it.
func TestAssociateAddress_DecodesAnEmptyPrivateIpAddress(t *testing.T) {
	decode := func(body string) *ec2.AssociateAddressInput {
		args, err := query.ParseArgs(body)
		require.NoError(t, err)
		input, err := ec2Actions["AssociateAddress"].parse(args)
		require.NoError(t, err)
		return input.(*ec2.AssociateAddressInput)
	}

	present := decode("Action=AssociateAddress&AllocationId=eipalloc-1&NetworkInterfaceId=eni-1&PrivateIpAddress=")
	require.NotNil(t, present.PrivateIpAddress)
	assert.Empty(t, *present.PrivateIpAddress)

	assert.Nil(t, decode("Action=AssociateAddress&AllocationId=eipalloc-1&NetworkInterfaceId=eni-1").PrivateIpAddress)
}
