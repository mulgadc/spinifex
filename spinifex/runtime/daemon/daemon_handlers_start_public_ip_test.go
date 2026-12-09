package daemon

import (
	"context"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2instanceapi "github.com/mulgadc/spinifex/spinifex/domains/ec2/awsapi/instance"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	vmmock "github.com/mulgadc/spinifex/spinifex/runtime/compute/vm/mock"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingIPAllocator records the interfaces a start asked an address for.
type recordingIPAllocator struct {
	mu   sync.Mutex
	enis []string
}

func (a *recordingIPAllocator) AllocateIP(_ context.Context, _, _, _, _, eniID, _ string) (string, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.enis = append(a.enis, eniID)
	return "203.0.113.30", "wan", nil
}

func (a *recordingIPAllocator) asked() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.enis...)
}

var _ ec2instance.PublicIPAllocator = (*recordingIPAllocator)(nil)

// A StartInstances call that reaches the owner node before the stop has moved
// the record to the stopped store must still give the instance a new public
// address, as AWS does on every start. The stopped store is empty here, so the
// request can only be served by the owner.
func TestStartInstances_OwnerNodeStartAsksForANewPublicAddress(t *testing.T) {
	t.Parallel()
	const id = "i-0a1b2c3d4e5f60718"
	d := createVPCTestDaemon(t)
	wireChargeDeps(d, nil)
	ipam := &recordingIPAllocator{}
	d.instanceService = ec2instance.NewInstanceServiceImpl(
		d.config, d.resourceMgr.instanceTypes, d.natsConn,
		objectstore.NewMemoryObjectStore(), d.vmMgr, d.resourceMgr, vmmock.New())
	d.instanceService.SetRunInstancesDeps(nil, nil, &daemonENICreator{d: d}, ipam)
	ctx := t.Context()

	for _, topic := range []string{"vpc.add-nat", "vpc.delete-nat"} {
		sub, err := d.natsConn.Subscribe(topic, func(msg *nats.Msg) { _ = msg.Respond([]byte(`{"success":true}`)) })
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}

	vpcOut, err := d.vpcService.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")}, testAccountID)
	require.NoError(t, err)
	subnetOut, err := d.vpcService.CreateSubnet(ctx, &ec2.CreateSubnetInput{
		VpcId: vpcOut.Vpc.VpcId, CidrBlock: aws.String("10.0.1.0/24"),
	}, testAccountID)
	require.NoError(t, err)
	eniOut, err := d.vpcService.CreateNetworkInterface(ctx, &ec2.CreateNetworkInterfaceInput{
		SubnetId: subnetOut.Subnet.SubnetId,
	}, testAccountID)
	require.NoError(t, err)
	eniID := *eniOut.NetworkInterface.NetworkInterfaceId
	_, err = d.vpcService.AttachENI(testAccountID, eniID, id, 0)
	require.NoError(t, err)

	// The shape the stop leaves on the owner: stopped, the address released,
	// and the instance marked as owed a new one.
	stopped := &vm.VM{
		ID:                 id,
		Status:             vm.StateStopped,
		DesiredState:       vm.DesiredStopped,
		AccountID:          testAccountID,
		InstanceType:       firstMicroType(t, d),
		ENIId:              eniID,
		AutoAssignPublicIP: true,
		Instance: &ec2.Instance{
			InstanceId:       aws.String(id),
			VpcId:            vpcOut.Vpc.VpcId,
			PrivateIpAddress: eniOut.NetworkInterface.PrivateIpAddress,
		},
	}
	d.vmMgr.Insert(stopped)
	subscribeOwner(t, d, id)
	// A listener that never answers counts the commands sent to the owner.
	owned := make(chan *nats.Msg, 4)
	watch, err := d.natsConn.ChanSubscribe("ec2.cmd."+id, owned)
	require.NoError(t, err)
	t.Cleanup(func() { _ = watch.Unsubscribe() })
	require.NoError(t, d.natsConn.Flush())

	// The harness cannot run a guest, so the start itself fails at the mount.
	_, startErr := ec2instanceapi.StartInstances(ctx, &ec2.StartInstancesInput{InstanceIds: []*string{aws.String(id)}}, d.natsConn, testAccountID)

	require.Error(t, startErr, "the harness has no runnable guest")
	require.Len(t, owned, 1, "the start was not sent to the owner node")
	assert.Equal(t, []string{eniID}, ipam.asked(),
		"a start served by the owner node did not ask for a new public address")
}
