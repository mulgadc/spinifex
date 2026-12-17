package daemon

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/release/featurelevel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// While an older member holds the level below interface-routes, the real gate
// refuses SourceDestCheck=false, so an older writer's description change has
// nothing to drop. The write is admitted once every member reports the level.
func TestInterfaceRouteLevel_OlderMemberKeepsTheCheck(t *testing.T) {
	t.Parallel()
	_, store := levelManager(t)
	d := createVPCTestDaemon(t)
	d.vpcService.SetInterfaceRouteAdmission(interfaceRouteAdmission(featurelevel.NewGate(store)))
	ctx := t.Context()
	vpcOut, err := d.vpcService.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")}, testAccountID)
	require.NoError(t, err)
	subnetOut, err := d.vpcService.CreateSubnet(ctx, &ec2.CreateSubnetInput{
		VpcId: vpcOut.Vpc.VpcId, CidrBlock: aws.String("10.0.1.0/24"),
	}, testAccountID)
	require.NoError(t, err)
	eniOut, err := d.vpcService.CreateNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{SubnetId: subnetOut.Subnet.SubnetId}, testAccountID)
	require.NoError(t, err)
	eniID := eniOut.NetworkInterface.NetworkInterfaceId

	members := []featurelevel.Member{
		{Node: "new", Level: featurelevel.InterfaceRoutes, Current: true},
		{Node: "older", Level: featurelevel.InterfaceRoutes - 1, Current: true},
	}
	rec, _, err := store.Advance(ctx, members)
	require.NoError(t, err)
	require.Less(t, rec.Level, featurelevel.InterfaceRoutes)

	disable := func() error {
		_, err := d.vpcService.ModifyNetworkInterfaceAttribute(ctx, &ec2.ModifyNetworkInterfaceAttributeInput{
			NetworkInterfaceId: eniID, SourceDestCheck: &ec2.AttributeBooleanValue{Value: aws.Bool(false)},
		}, testAccountID)
		return err
	}
	require.Error(t, disable())
	assert.Equal(t, awserrors.ErrorUnsupported, disable().Error())
	_, err = d.vpcService.ModifyNetworkInterfaceAttribute(ctx, &ec2.ModifyNetworkInterfaceAttributeInput{
		NetworkInterfaceId: eniID, Description: &ec2.AttributeValue{Value: aws.String("changed while an older member runs")},
	}, testAccountID)
	require.NoError(t, err)
	stored, err := d.vpcService.GetENIRecord(testAccountID, *eniID)
	require.NoError(t, err)
	assert.True(t, stored.SourceDestCheckEnabled())
	assert.Nil(t, stored.SourceDestCheck)

	members[1].Level = featurelevel.InterfaceRoutes
	rec, _, err = store.Advance(ctx, members)
	require.NoError(t, err)
	require.Equal(t, featurelevel.InterfaceRoutes, rec.Level)
	require.NoError(t, disable())
	stored, err = d.vpcService.GetENIRecord(testAccountID, *eniID)
	require.NoError(t, err)
	assert.False(t, stored.SourceDestCheckEnabled())
}
