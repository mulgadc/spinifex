package awsgw

import (
	"testing"

	ssmawsapi "github.com/mulgadc/spinifex/spinifex/domains/ssm/awsapi"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/accountadmission"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/credverify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The SSM registration composes into the production gateway and serves
// every Parameter Store action, sending its model's codes unsuffixed.
func TestSSMRegistration_ServesParameterStore(t *testing.T) {
	t.Parallel()
	gw, err := composeGateway(gatewayInputs{
		Credentials:  credverify.New(nil, nil),
		Admission:    accountadmission.New(nil),
		PublicRoutes: PublicRoutes(nil, nil, nil, nil),
	}, ssmawsapi.NewRegistration(ssmawsapi.Deps{}))
	require.NoError(t, err)
	inv := gw.Services.Inventory()
	require.Contains(t, inv, ssmawsapi.ServiceName)
	assert.ElementsMatch(t, []string{
		"AddTagsToResource", "DeleteParameter", "DeleteParameters", "DescribeParameters", "GetParameter",
		"GetParameterHistory", "GetParameters", "GetParametersByPath", "LabelParameterVersion",
		"ListTagsForResource", "PutParameter", "RemoveTagsFromResource", "UnlabelParameterVersion",
	}, inv[ssmawsapi.ServiceName].Registered)
	entry, ok := gw.Services.Lookup(ssmawsapi.ServiceName)
	require.True(t, ok)
	assert.True(t, entry.ModelErrorCode("ParameterNotFound"))
	assert.False(t, entry.ModelErrorCode("ValidationException"))
}
