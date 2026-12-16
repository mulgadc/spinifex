package daemon

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	ec2instanceapi "github.com/mulgadc/spinifex/spinifex/domains/ec2/awsapi/instance"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	vmmock "github.com/mulgadc/spinifex/spinifex/runtime/compute/vm/mock"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sourceDestOwner is a daemon that runs id with one interface, at the
// interface-routes level.
func sourceDestOwner(t *testing.T, id string) (*Daemon, string) {
	t.Helper()
	d := createVPCTestDaemon(t)
	d.instanceService = ec2instance.NewInstanceServiceImpl(
		d.config, d.resourceMgr.instanceTypes, d.natsConn,
		objectstore.NewMemoryObjectStore(), d.vmMgr, d.resourceMgr, vmmock.New())
	d.instanceService.SetRunInstancesDeps(nil, nil, &daemonENICreator{d: d}, nil)
	d.vpcService.SetInterfaceRouteAdmission(func(context.Context) (func(), bool, error) { return func() {}, true, nil })
	ctx := t.Context()

	vpcOut, err := d.vpcService.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")}, testAccountID)
	require.NoError(t, err)
	subnetOut, err := d.vpcService.CreateSubnet(ctx, &ec2.CreateSubnetInput{
		VpcId: vpcOut.Vpc.VpcId, CidrBlock: aws.String("10.0.1.0/24"),
	}, testAccountID)
	require.NoError(t, err)
	eniOut, err := d.vpcService.CreateNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{SubnetId: subnetOut.Subnet.SubnetId}, testAccountID)
	require.NoError(t, err)
	eniID := *eniOut.NetworkInterface.NetworkInterfaceId
	_, err = d.vpcService.AttachENI(testAccountID, eniID, id, 0)
	require.NoError(t, err)
	d.vmMgr.Insert(&vm.VM{
		ID: id, Status: vm.StateRunning, AccountID: testAccountID, ENIId: eniID,
		Instance: &ec2.Instance{
			InstanceId:        aws.String(id),
			NetworkInterfaces: []*ec2.InstanceNetworkInterface{{NetworkInterfaceId: aws.String(eniID)}},
		},
	})
	return d, eniID
}

func sourceDestState(t *testing.T, d *Daemon, id, eniID string) (eni, instance bool) {
	t.Helper()
	rec, err := d.vpcService.GetENIRecord(testAccountID, eniID)
	require.NoError(t, err)
	v, ok := d.vmMgr.Get(id)
	require.True(t, ok)
	stored := v.Instance.NetworkInterfaces[0].SourceDestCheck // absent is the default, true
	return rec.SourceDestCheckEnabled(), stored == nil || *stored
}

// The queue member does not run the instance and would refuse the write, so
// both the set and the reset must reach the owner.
func TestSourceDestCheck_NonOwnerReceivesQueueOwnerAnswers(t *testing.T) {
	t.Parallel()
	const id = "i-0a1b2c3d4e5f60718"
	b, eniID := sourceDestOwner(t, id)
	subscribeOwner(t, b, id)
	url := b.natsConn.ConnectedUrl()

	a := ownerRoutingDaemon(t, url, vmmock.New())
	for subject, handler := range map[string]nats.MsgHandler{
		"ec2.ModifyInstanceAttribute": asMsgHandler(handleNATSRequest(a.node, a.instanceService.ModifyInstanceAttribute)),
		"ec2.ResetInstanceAttribute":  asMsgHandler(handleNATSRequest(a.node, a.instanceService.ResetInstanceAttribute)),
	} {
		sub, err := a.natsConn.QueueSubscribe(subject, "spinifex-workers", handler)
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}
	require.NoError(t, a.natsConn.Flush())
	gateway, err := nats.Connect(url)
	require.NoError(t, err)
	t.Cleanup(gateway.Close)

	_, err = ec2instanceapi.ModifyInstanceAttribute(t.Context(), &ec2.ModifyInstanceAttributeInput{
		InstanceId:      aws.String(id),
		SourceDestCheck: &ec2.AttributeBooleanValue{Value: aws.Bool(false)},
	}, gateway, testAccountID)
	require.NoError(t, err)
	onENI, onInstance := sourceDestState(t, b, id, eniID)
	assert.False(t, onENI)
	assert.False(t, onInstance)

	_, err = ec2instanceapi.ResetInstanceAttribute(t.Context(), &ec2.ResetInstanceAttributeInput{
		InstanceId: aws.String(id),
		Attribute:  aws.String(ec2.InstanceAttributeNameSourceDestCheck),
	}, gateway, testAccountID)
	require.NoError(t, err)
	onENI, onInstance = sourceDestState(t, b, id, eniID)
	assert.True(t, onENI)
	assert.True(t, onInstance)
}

func TestOwnerDispatch_SetSourceDestCheckWithoutData(t *testing.T) {
	t.Parallel()
	const id = "i-or-sdc-nodata"
	d, _ := sourceDestOwner(t, id)
	reply := requestHandler(t, d.natsConn, "ec2.cmd."+id, d.handleEC2Events, testAccountID, mustMarshal(t, ec2v1.EC2InstanceCommand{
		ID: id, Attributes: ec2v1.EC2CommandAttributes{SetSourceDestCheck: true},
	}))
	assert.Equal(t, "1", reply.Header.Get(ec2v1.HandledHeader))
	assert.Equal(t, awserrors.ErrorMissingParameter, decodeError(t, reply.Data)["Code"])
}
