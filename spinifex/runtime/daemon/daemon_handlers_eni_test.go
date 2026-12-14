package daemon

import (
	"sync/atomic"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/guestmetadata"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- eniHotplugErrorCode mapping ---

// TestENIHotplugErrorCode locks down the vm.Manager error → AWS API code
// mapping. Wrong mapping silently breaks AWS-SDK retry semantics: clients
// expect 4xx codes for caller-fixable problems and 5xx for server faults.
func TestENIHotplugErrorCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"ErrInstanceNotFound", vm.ErrInstanceNotFound, awserrors.ErrorInvalidInstanceIDNotFound},
		{"wrapped ErrInstanceNotFound", fmt.Errorf("ctx: %w", vm.ErrInstanceNotFound), awserrors.ErrorInvalidInstanceIDNotFound},
		{"ErrInvalidTransition", vm.ErrInvalidTransition, awserrors.ErrorIncorrectInstanceState},
		{"ErrAttachmentLimitExceeded", vm.ErrAttachmentLimitExceeded, awserrors.ErrorAttachmentLimitExceeded},
		{"ErrENINotAttached", vm.ErrENINotAttached, awserrors.ErrorInvalidAttachmentIDNotFound},
		{"wrapped ErrENINotAttached", fmt.Errorf("%w: eni-x", vm.ErrENINotAttached), awserrors.ErrorInvalidAttachmentIDNotFound},
		{"ErrQMPUnavailable", vm.ErrQMPUnavailable, awserrors.ErrorServerInternal},
		{"ErrENIPipelineTimeout", vm.ErrENIPipelineTimeout, awserrors.ErrorServerInternal},
		{"unknown error", errors.New("network unreachable"), awserrors.ErrorServerInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, eniHotplugErrorCode(tt.err))
		})
	}
}

// --- publishENIHotplugEvent ---

func TestPublishENIHotplugEvent_Publishes(t *testing.T) {
	t.Parallel()
	d := createVPCTestDaemon(t)

	got := make(chan *nats.Msg, 1)
	sub, err := d.natsConn.SubscribeSync("vpc.eni-hotplug.attached.i-evt")
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	go func() {
		msg, _ := sub.NextMsg(2 * time.Second)
		got <- msg
	}()

	publishENIHotplugEvent(d.natsConn, "vpc.eni-hotplug.attached", "i-evt", map[string]any{
		"eniId": "eni-evt",
		"slot":  1.0,
	})

	msg := <-got
	require.NotNil(t, msg)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(msg.Data, &payload))
	assert.Equal(t, "eni-evt", payload["eniId"])
	assert.Equal(t, 1.0, payload["slot"])
}

// --- shared fixture ---

// eniHotPlugFixture builds a daemon with vpcService + a running VM
// registered in vmMgr, plus a stub DeviceController bound via
// vm.SetHotPlugTestSeams. The returned ENI record is already in the KV
// in "available" state and the VM has 4 free hot-plug slots.
type eniHotPlugFixture struct {
	daemon   *Daemon
	vmInst   *vm.VM
	stub     *vm.StubDeviceController
	subnetID string
	vpcID    string
	eniID    string
	mac      string
	// bindReply is what this node's fake vpcd answers to a bind request.
	bindReply atomic.Value
}

func newENIHotPlugFixture(t *testing.T) *eniHotPlugFixture {
	t.Helper()
	d := createVPCTestDaemon(t)

	vpcOut, err := d.vpcService.CreateVpc(t.Context(), &ec2.CreateVpcInput{
		CidrBlock: aws.String("10.0.0.0/16"),
	}, testAccountID)
	require.NoError(t, err)
	subnetOut, err := d.vpcService.CreateSubnet(t.Context(), &ec2.CreateSubnetInput{
		VpcId:     vpcOut.Vpc.VpcId,
		CidrBlock: aws.String("10.0.1.0/24"),
	}, testAccountID)
	require.NoError(t, err)
	eniOut, err := d.vpcService.CreateNetworkInterface(t.Context(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: subnetOut.Subnet.SubnetId,
	}, testAccountID)
	require.NoError(t, err)

	rec, err := d.vpcService.GetENIRecord(testAccountID, *eniOut.NetworkInterface.NetworkInterfaceId)
	require.NoError(t, err)

	v := &vm.VM{
		ID:        "i-hp-test",
		Status:    vm.StateRunning,
		QMPClient: &qmp.QMPClient{},
		ENIRequests: vm.ENIRequests{
			AvailableSlots:  []int{1, 2, 3, 4},
			AttachedByENIID: map[string]int{},
		},
	}
	d.vmMgr.Insert(v)

	stub := vm.NewStubDeviceController()
	restore := vm.SetHotPlugTestSeams(
		func(*vm.VM) vm.DeviceController { return stub },
		func(time.Duration) {},
	)
	t.Cleanup(restore)

	f := &eniHotPlugFixture{
		daemon:   d,
		vmInst:   v,
		stub:     stub,
		subnetID: *subnetOut.Subnet.SubnetId,
		vpcID:    *vpcOut.Vpc.VpcId,
		eniID:    rec.NetworkInterfaceId,
		mac:      rec.MacAddress,
	}
	f.bindReply.Store([]byte(nil))
	bindSub, err := d.natsConn.Subscribe(guestmetadata.BindSubject(d.node), func(m *nats.Msg) {
		_ = m.Respond(f.bindReply.Load().([]byte))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bindSub.Unsubscribe() })
	require.NoError(t, d.natsConn.Flush())
	return f
}

// driveHandler subscribes to subject, dispatches the supplied handler
// from the subscriber, and returns the reply payload. Mirrors how the
// daemon dispatches AttachENI / DetachENI off the ec2.cmd channel in
// production.
func driveHandler(t *testing.T, nc *nats.Conn, subject string, handler func(*nats.Msg)) []byte {
	t.Helper()
	sub, err := nc.Subscribe(subject, handler)
	require.NoError(t, err)
	defer func() { _ = sub.Unsubscribe() }()

	reqMsg := nats.NewMsg(subject)
	reqMsg.Header.Set(natsmsg.AccountIDHeader, testAccountID)
	reply, err := nc.RequestMsg(reqMsg, 5*time.Second)
	require.NoError(t, err)
	return reply.Data
}

// assertErrorCode is shared with daemon_handlers_eks_test.go (same package).

// --- handleAttachNetworkInterface ---

func TestHandleAttachNetworkInterface_NilData(t *testing.T) {
	f := newENIHotPlugFixture(t)
	cmd := ec2v1.EC2InstanceCommand{ID: f.vmInst.ID}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.nildata", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorInvalidParameterValue)
}

func TestHandleAttachNetworkInterface_EmptyEniID(t *testing.T) {
	f := newENIHotPlugFixture(t)
	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: "", DeviceIndex: 0},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.emptyid", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorInvalidParameterValue)
}

func TestHandleAttachNetworkInterface_NotRunning(t *testing.T) {
	f := newENIHotPlugFixture(t)
	f.vmInst.Status = vm.StateStopped
	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 1},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.notrunning", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorIncorrectInstanceState)
}

func TestHandleAttachNetworkInterface_ENINotFound(t *testing.T) {
	f := newENIHotPlugFixture(t)
	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: "eni-missing", DeviceIndex: 1},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.eninotfound", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorInvalidNetworkInterfaceIDNotFound)
}

func TestHandleAttachNetworkInterface_WrongOwner(t *testing.T) {
	f := newENIHotPlugFixture(t)
	_, err := f.daemon.vpcService.AttachENI(testAccountID, f.eniID, "i-other-instance", 0)
	require.NoError(t, err)

	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 1},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.wrongowner", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorInvalidNetworkInterfaceInUse)
}

func TestHandleAttachNetworkInterface_Success(t *testing.T) {
	f := newENIHotPlugFixture(t)

	gotEvent := make(chan []byte, 1)
	evtSub, err := f.daemon.natsConn.Subscribe("vpc.eni-hotplug.attached."+f.vmInst.ID, func(msg *nats.Msg) {
		gotEvent <- msg.Data
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = evtSub.Unsubscribe() })

	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 1},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.success", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})

	var out ec2.AttachNetworkInterfaceOutput
	require.NoError(t, json.Unmarshal(payload, &out))
	require.NotNil(t, out.AttachmentId)
	assert.Contains(t, *out.AttachmentId, "eni-attach-")
	require.NotNil(t, out.NetworkCardIndex)
	assert.Equal(t, int64(0), *out.NetworkCardIndex)

	rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
	require.NoError(t, err)
	assert.Equal(t, "attached", rec.AttachmentStatus)
	assert.Equal(t, 1, rec.HotPlugSlot)
	assert.Equal(t, f.vmInst.ID, rec.InstanceId)

	assert.True(t, f.stub.HasDevice("net-eni-1"))
	assert.True(t, f.stub.HasNetdev("hostnet-eni-1"))

	// The slot map is on disk before the reply, so a crash cannot free the slot.
	data, err := os.ReadFile(LocalStatePath(f.daemon.config.DataDir))
	require.NoError(t, err)
	var saved LocalState
	require.NoError(t, json.Unmarshal(data, &saved))
	require.Contains(t, saved.VMS, f.vmInst.ID)
	assert.Equal(t, 1, saved.VMS[f.vmInst.ID].ENIRequests.AttachedByENIID[f.eniID])

	select {
	case evtData := <-gotEvent:
		var evt map[string]any
		require.NoError(t, json.Unmarshal(evtData, &evt))
		assert.Equal(t, f.eniID, evt["eniId"])
		assert.Equal(t, float64(1), evt["hotPlugSlot"])
	case <-time.After(1 * time.Second):
		t.Fatal("expected vpc.eni-hotplug.attached event, none received")
	}
}

// TestHandleAttachNetworkInterface_StateSaveFails_RollsBack proves an attach
// whose slot map cannot reach disk ends detached, with no device left behind.
func TestHandleAttachNetworkInterface_StateSaveFails_RollsBack(t *testing.T) {
	f := newENIHotPlugFixture(t)
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	f.daemon.config.DataDir = filepath.Join(blocker, "data")

	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 1},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.savefail", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assert.Contains(t, string(payload), awserrors.ErrorServerInternal)

	rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
	require.NoError(t, err)
	assert.Empty(t, rec.AttachmentStatus)
	assert.False(t, f.stub.HasDevice("net-eni-1"))
	assert.NotContains(t, f.vmInst.ENIRequests.AttachedByENIID, f.eniID)
}

// An attach whose ENI listeners vpcd cannot bind fails and rolls back, so no
// task is dispatched onto an ENI that cannot resolve names.
func TestHandleAttachNetworkInterface_BindFails_RollsBack(t *testing.T) {
	f := newENIHotPlugFixture(t)
	f.bindReply.Store([]byte("DNS listeners of ime-x not bound"))

	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 1},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.bindfails", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorServerInternal)

	rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
	require.NoError(t, err)
	assert.Equal(t, "available", rec.Status)
	assert.Contains(t, rec.LastAttachError, "not bound")
	assert.False(t, f.stub.HasDevice("net-eni-1"), "the device must be unplugged")
	assert.NotContains(t, f.vmInst.ENIRequests.AttachedByENIID, f.eniID)
}

func TestHandleAttachNetworkInterface_HotPlugFails_RollsBackKV(t *testing.T) {
	f := newENIHotPlugFixture(t)
	f.stub.SetFailNext("device_add", errors.New("simulated QMP failure"))

	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 1},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.hotplugfails", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorServerInternal)

	rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
	require.NoError(t, err)
	assert.Equal(t, "available", rec.Status, "KV should have rolled back to available")
	assert.Empty(t, rec.AttachmentStatus, "AttachmentStatus should be cleared on rollback")
	assert.Empty(t, rec.InstanceId)
	assert.NotEmpty(t, rec.LastAttachError, "LastAttachError should record the rollback reason")
}

// An index already taken on the instance is refused before the interface's own
// state, so re-attaching the attached interface answers AWS's device-index error.
func TestHandleAttachNetworkInterface_SameIndex(t *testing.T) {
	f, _ := attachedFixture(t)
	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 1},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.sameindex", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertDeviceIndexOccupied(t, payload, f.vmInst.ID)
}

// A different interface asking for an index already taken is refused and left
// available, so the customer API cannot double-book a device index.
func TestHandleAttachNetworkInterface_OtherENIOccupiedIndex(t *testing.T) {
	f, _ := attachedFixture(t)
	other, err := f.daemon.vpcService.CreateNetworkInterface(t.Context(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(f.subnetID),
	}, testAccountID)
	require.NoError(t, err)
	otherID := *other.NetworkInterface.NetworkInterfaceId

	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: otherID, DeviceIndex: 1},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.otheroccupied", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertDeviceIndexOccupied(t, payload, f.vmInst.ID)

	rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, otherID)
	require.NoError(t, err)
	assert.Equal(t, "available", rec.Status)
}

// Device index 0 is always the primary interface, so a hot-plug request for it
// is refused even though no hot-plug slot holds it.
func TestHandleAttachNetworkInterface_PrimaryIndex(t *testing.T) {
	f := newENIHotPlugFixture(t)
	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 0},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.primaryindex", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertDeviceIndexOccupiedAt(t, payload, f.vmInst.ID, 0)

	rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
	require.NoError(t, err)
	assert.Equal(t, "available", rec.Status)
}

func assertDeviceIndexOccupied(t *testing.T, payload []byte, instanceID string) {
	t.Helper()
	assertDeviceIndexOccupiedAt(t, payload, instanceID, 1)
}

func assertDeviceIndexOccupiedAt(t *testing.T, payload []byte, instanceID string, index int) {
	t.Helper()
	var env ec2.ResponseError
	require.NoError(t, json.Unmarshal(payload, &env))
	assert.Equal(t, awserrors.ErrorInvalidParameterValue, aws.StringValue(env.Code))
	assert.Equal(t, fmt.Sprintf("Instance '%s' already has an interface attached at device index '%d'.", instanceID, index), aws.StringValue(env.Message))
}

// --- handleDetachNetworkInterface ---

// attachedFixture extends the base fixture by pre-attaching the ENI to
// the running VM via the full handler, so detach tests start from the
// realistic post-attach state.
func attachedFixture(t *testing.T) (*eniHotPlugFixture, string) {
	t.Helper()
	f := newENIHotPlugFixture(t)
	attachID, err := f.daemon.vpcService.AttachENI(testAccountID, f.eniID, f.vmInst.ID, 1)
	require.NoError(t, err)
	require.NoError(t, f.daemon.vpcService.UpdateENI(testAccountID, f.eniID, func(r *ec2vpc.ENIRecord) {
		r.AttachmentStatus = "attached"
		r.HotPlugSlot = 1
	}))
	f.vmInst.ENIRequests.Lock()
	f.vmInst.ENIRequests.AvailableSlots = []int{2, 3, 4}
	f.vmInst.ENIRequests.AttachedByENIID[f.eniID] = 1
	f.vmInst.ENIRequests.Unlock()
	// Pre-seed the stub so HotUnplugENI's device_del + query-pci absence
	// poll has something to remove.
	require.NoError(t, f.stub.NetdevAdd(map[string]any{"id": "hostnet-eni-1"}))
	require.NoError(t, f.stub.DeviceAdd(map[string]any{"id": "net-eni-1", "bus": "hotplug-eni1"}))
	return f, attachID
}

func TestHandleDetachNetworkInterface_NilData(t *testing.T) {
	f, _ := attachedFixture(t)
	cmd := ec2v1.EC2InstanceCommand{ID: f.vmInst.ID}
	payload := driveHandler(t, f.daemon.natsConn, "test.detach.nildata", func(msg *nats.Msg) {
		f.daemon.handleDetachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorInvalidParameterValue)
}

func TestHandleDetachNetworkInterface_EmptyAttachID(t *testing.T) {
	f, _ := attachedFixture(t)
	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		DetachENIData: &ec2v1.DetachENIData{AttachmentID: ""},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.detach.emptyid", func(msg *nats.Msg) {
		f.daemon.handleDetachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorInvalidParameterValue)
}

func TestHandleDetachNetworkInterface_UnknownAttachment(t *testing.T) {
	f, _ := attachedFixture(t)
	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		DetachENIData: &ec2v1.DetachENIData{AttachmentID: "eni-attach-missing"},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.detach.unknown", func(msg *nats.Msg) {
		f.daemon.handleDetachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorInvalidAttachmentIDNotFound)
}

func TestHandleDetachNetworkInterface_WrongOwner(t *testing.T) {
	f, attachID := attachedFixture(t)
	otherVM := &vm.VM{
		ID:     "i-other",
		Status: vm.StateRunning,
		ENIRequests: vm.ENIRequests{
			AvailableSlots:  []int{1},
			AttachedByENIID: map[string]int{},
		},
	}
	f.daemon.vmMgr.Insert(otherVM)
	cmd := ec2v1.EC2InstanceCommand{
		ID:            otherVM.ID,
		DetachENIData: &ec2v1.DetachENIData{AttachmentID: attachID},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.detach.wrongowner", func(msg *nats.Msg) {
		f.daemon.handleDetachNetworkInterface(context.Background(), msg, cmd, otherVM)
	})
	assertErrorCode(t, payload, awserrors.ErrorInvalidAttachmentIDNotFound)
	responseError, _ := awserrors.ValidateErrorPayload(payload)
	assert.Equal(t, "The interface attachment '"+attachID+"' does not exist.", aws.StringValue(responseError.Message))
}

func TestHandleDetachNetworkInterface_NotRunning(t *testing.T) {
	f, attachID := attachedFixture(t)
	f.vmInst.Status = vm.StateStopped
	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		DetachENIData: &ec2v1.DetachENIData{AttachmentID: attachID},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.detach.notrunning", func(msg *nats.Msg) {
		f.daemon.handleDetachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorIncorrectInstanceState)
}

func TestHandleDetachNetworkInterface_Success(t *testing.T) {
	f, attachID := attachedFixture(t)

	gotEvent := make(chan []byte, 1)
	evtSub, err := f.daemon.natsConn.Subscribe("vpc.eni-hotplug.detached."+f.vmInst.ID, func(msg *nats.Msg) {
		gotEvent <- msg.Data
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = evtSub.Unsubscribe() })

	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		DetachENIData: &ec2v1.DetachENIData{AttachmentID: attachID, Force: false},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.detach.success", func(msg *nats.Msg) {
		f.daemon.handleDetachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	var out ec2.DetachNetworkInterfaceOutput
	require.NoError(t, json.Unmarshal(payload, &out))

	rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
	require.NoError(t, err)
	assert.Equal(t, "available", rec.Status)
	assert.Empty(t, rec.AttachmentStatus)
	assert.False(t, rec.DetachForce)
	assert.Equal(t, 0, rec.HotPlugSlot)

	assert.False(t, f.stub.HasDevice("net-eni-1"))

	select {
	case <-gotEvent:
	case <-time.After(1 * time.Second):
		t.Fatal("expected vpc.eni-hotplug.detached event, none received")
	}
}

func TestHandleDetachNetworkInterface_HotUnplugFails(t *testing.T) {
	f, attachID := attachedFixture(t)
	f.stub.SetFailNext("device_del", errors.New("simulated QMP failure"))

	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		DetachENIData: &ec2v1.DetachENIData{AttachmentID: attachID, Force: false},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.detach.hotunplugfails", func(msg *nats.Msg) {
		f.daemon.handleDetachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorServerInternal)

	rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
	require.NoError(t, err)
	assert.Equal(t, "in-use", rec.Status, "KV should remain in-use after detach failure")
	assert.Equal(t, "detaching", rec.AttachmentStatus, "AttachmentStatus stays detaching for reconciler pickup")
}

// Two ENIs on one instance must not report the same device index: on AWS a
// device index identifies the slot, so the caller's requested value is a request
// and the record has to report the slot the device actually landed on.
func TestHandleAttachNetworkInterface_DeviceIndexIsTheAllocatedSlot(t *testing.T) {
	f := newENIHotPlugFixture(t)

	second, err := f.daemon.vpcService.CreateNetworkInterface(t.Context(), &ec2.CreateNetworkInterfaceInput{
		SubnetId: aws.String(f.subnetID),
	}, testAccountID)
	require.NoError(t, err)
	secondID := *second.NetworkInterface.NetworkInterfaceId

	// Both attaches ask for device index 1 with AssignFreeIndex, which is what the
	// ECS task ENI path sends for every task.
	for _, eniID := range []string{f.eniID, secondID} {
		cmd := ec2v1.EC2InstanceCommand{
			ID:            f.vmInst.ID,
			AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: eniID, DeviceIndex: 1, AssignFreeIndex: true},
		}
		driveHandler(t, f.daemon.natsConn, "test.attach.slot."+eniID, func(msg *nats.Msg) {
			f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
		})
	}

	first, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
	require.NoError(t, err)
	other, err := f.daemon.vpcService.GetENIRecord(testAccountID, secondID)
	require.NoError(t, err)

	assert.Equal(t, int64(first.HotPlugSlot), first.DeviceIndex)
	assert.Equal(t, int64(other.HotPlugSlot), other.DeviceIndex)
	assert.Equal(t, "in-use", other.Status, "a second task ENI asking for index 1 must still attach")
	assert.NotEqual(t, first.DeviceIndex, other.DeviceIndex)
}

// TestS7_CustomerAttachedENISurvivesTerminateAndOrphanReaper pins that an
// interface the customer attached outlives its instance. Neither the terminate
// sweep nor the orphan reaper may delete it, however old the attachment.
func TestS7_CustomerAttachedENISurvivesTerminateAndOrphanReaper(t *testing.T) {
	attach := func(t *testing.T) *eniHotPlugFixture {
		t.Helper()
		f := newENIHotPlugFixture(t)
		f.vmInst.AccountID = testAccountID
		cmd := ec2v1.EC2InstanceCommand{
			ID:            f.vmInst.ID,
			AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 1},
		}
		payload := driveHandler(t, f.daemon.natsConn, "test.attach.s7", func(msg *nats.Msg) {
			f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
		})
		var out ec2.AttachNetworkInterfaceOutput
		require.NoError(t, json.Unmarshal(payload, &out))
		require.NotNil(t, out.AttachmentId)
		// Older than every timeout on the terminate and reaper paths.
		require.NoError(t, f.daemon.vpcService.UpdateENI(testAccountID, f.eniID, func(r *ec2vpc.ENIRecord) {
			r.CreatedAt = time.Now().Add(-30 * 24 * time.Hour)
			r.AttachmentStateAt = r.CreatedAt
		}))
		return f
	}
	assertKept := func(t *testing.T, f *eniHotPlugFixture) {
		t.Helper()
		rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
		require.NoError(t, err, "a customer-attached interface must outlive its instance")
		assert.Equal(t, "available", rec.Status)
		assert.Empty(t, rec.InstanceId)
	}

	t.Run("terminate", func(t *testing.T) {
		f := attach(t)
		(&instanceCleanerAdapter{d: f.daemon}).releaseAttachedENIs(f.vmInst)
		assertKept(t, f)
	})

	t.Run("orphan reaper", func(t *testing.T) {
		f := attach(t)
		r := &eniOrphanReaper{
			vpc:       f.daemon.vpcService,
			instances: &fakeInstanceIndex{live: []string{"i-somebody-else"}},
			eip:       &fakeEIPDisassociator{associated: map[string]bool{}},
			minAge:    15 * time.Minute,
		}
		require.NoError(t, sweepTwice(t, r))
		assertKept(t, f)
	})
}

// A gb10 instance is a container guest with no QMP and, as launched, no slot
// pool. AttachNetworkInterface must attach as for a VM, not fail internally.
func TestHandleAttachNetworkInterface_ContainerGuestAttaches(t *testing.T) {
	f := newENIHotPlugFixture(t)
	// The slot pool a container launch fills.
	guest := &vm.VM{ID: "i-gb10-test", InstanceType: "gb10.small", Status: vm.StateRunning,
		ENIRequests: vm.ENIRequests{AvailableSlots: []int{1, 2}, AttachedByENIID: map[string]int{}}}
	f.daemon.vmMgr.Insert(guest)

	cmd := ec2v1.EC2InstanceCommand{
		ID:            guest.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 2},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.container", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, guest)
	})

	var out ec2.AttachNetworkInterfaceOutput
	require.NoError(t, json.Unmarshal(payload, &out), "reply: %s", payload)
	require.NotNil(t, out.AttachmentId, "reply: %s", payload)

	rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
	require.NoError(t, err)
	assert.Equal(t, "attached", rec.AttachmentStatus)
	assert.Equal(t, guest.ID, rec.InstanceId)
	assert.Equal(t, 2, rec.HotPlugSlot, "a container guest takes the requested index")
	assert.Equal(t, int64(2), rec.DeviceIndex)
}
