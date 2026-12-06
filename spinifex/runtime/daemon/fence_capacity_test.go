package daemon

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2v1 "github.com/mulgadc/spinifex/contracts/ec2/v1"
	ec2instanceapi "github.com/mulgadc/spinifex/spinifex/domains/ec2/awsapi/instance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// roomForOneGuest sizes d's budget to exactly one guest of typeName and charges
// it, as the node holds for that guest while it runs.
func roomForOneGuest(t *testing.T, d *Daemon, typeName string) *ec2.InstanceTypeInfo {
	t.Helper()
	rm := d.resourceMgr
	it, ok := rm.instanceTypes[typeName]
	require.True(t, ok, "instance type %s", typeName)
	rm.mu.Lock()
	rm.readMemAvailableGB = nil
	rm.reservedCRVCPU, rm.reservedCRMem = 0, 0
	rm.allocatedVCPU, rm.allocatedMem = 0, 0
	rm.hostVCPU = rm.reservedVCPU + int(instanceTypeVCPUs(it))
	rm.hostMemGB = rm.reservedMem + 1.5*float64(rm.instanceMemChargeMiB(it))/1024.0
	rm.mu.Unlock()
	require.NoError(t, rm.allocate(it))
	require.Zero(t, rm.canAllocate(it, 1), "the node must be full while the guest runs")
	return it
}

// failingMounter refuses every mount, so a launch stops before QEMU, and runs
// onMount first so a test can read the node while the launch is under way.
type failingMounter struct{ onMount func() }

func (f failingMounter) Mount(context.Context, *vm.VM) error {
	if f.onMount != nil {
		f.onMount()
	}
	return errors.New("no volume service in this test")
}
func (failingMounter) Unmount(context.Context, *vm.VM) error         { return nil }
func (failingMounter) Abandon(context.Context, *vm.VM, string) error { return nil }
func (failingMounter) MountOne(context.Context, string, *vm.EBSRequest) error {
	return nil
}
func (failingMounter) UnmountOne(context.Context, string, vm.EBSRequest) error {
	return nil
}

var _ vm.VolumeMounter = failingMounter{}

// wireChargeDeps gives d's VM manager the node's own resource manager, as the
// running daemon does, and a launch that fails at the mount.
func wireChargeDeps(d *Daemon, onMount func()) {
	d.vmMgr.SetDeps(vm.Deps{
		NodeID:        d.node,
		Resources:     newResourceControllerAdapter(d.resourceMgr),
		InstanceTypes: newInstanceTypeResolverAdapter(d.resourceMgr),
		VolumeMounter: failingMounter{onMount: onMount},
		TransitionState: func(v *vm.VM, to vm.InstanceState) error {
			d.vmMgr.Inspect(v, func(v *vm.VM) { v.Status = to })
			return nil
		},
	})
}

// firstMicroType is the first general-purpose micro type this host offers.
func firstMicroType(t *testing.T, d *Daemon) string {
	t.Helper()
	names := make([]string, 0, len(d.resourceMgr.instanceTypes))
	for name := range d.resourceMgr.instanceTypes {
		if strings.HasSuffix(name, ".micro") && !strings.HasPrefix(name, "sys.") {
			names = append(names, name)
		}
	}
	require.NotEmpty(t, names)
	slices.Sort(names)
	return names[0]
}

// liveStandInQEMU starts a process that stands in for instanceID's QEMU, with
// the PID file the fence reads.
func liveStandInQEMU(t *testing.T, instanceID string) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	cmd := exec.Command("sleep", "300")
	require.NoError(t, cmd.Start())
	var reaped sync.WaitGroup
	reaped.Go(func() { _ = cmd.Wait() })
	t.Cleanup(func() { _ = cmd.Process.Kill(); reaped.Wait() })
	require.NoError(t, hostprocess.WritePidFile(instanceID, cmd.Process.Pid))
}

// TestStartInstances_AdmitsAVolumeFencedGuestOnAFullNode reproduces the refusal
// seen through StartInstances: a volume fence stops a guest on a node with room
// for that guest only, and its start is refused for capacity the fence freed.
func TestStartInstances_AdmitsAVolumeFencedGuestOnAFullNode(t *testing.T) {
	d := createTestDaemon(t, sharedNATSURL)
	mountedWithVCPU := -1
	wireChargeDeps(d, func() {
		d.resourceMgr.mu.RLock()
		mountedWithVCPU = d.resourceMgr.allocatedVCPU
		d.resourceMgr.mu.RUnlock()
	})
	const instanceID = "i-0fe0ced0f011ab0de"
	typeName := firstMicroType(t, d)
	it := roomForOneGuest(t, d, typeName)
	liveStandInQEMU(t, instanceID)

	d.vmMgr.Insert(&vm.VM{
		ID:           instanceID,
		InstanceType: typeName,
		Status:       vm.StateRunning,
		DesiredState: vm.DesiredRunning,
		Instance:     &ec2.Instance{InstanceId: aws.String(instanceID)},
		AccountID:    testAccountID,
		EBSRequests:  vm.EBSRequests{Requests: []vm.EBSRequest{{Name: "vol-fencedfullnode"}}},
	})
	require.Equal(t, instanceID, d.vmMgr.FenceVolume(context.Background(), "vol-fencedfullnode", "lease moved to node-b"))
	d.vmMgr.WaitForBackgroundWork()

	d.resourceMgr.mu.RLock()
	allocatedVCPU := d.resourceMgr.allocatedVCPU
	d.resourceMgr.mu.RUnlock()
	assert.Zero(t, allocatedVCPU, "a guest the fence showed gone must not keep its vCPU charge")

	sub, err := d.natsConn.Subscribe(ec2v1.InstanceCommandSubject(instanceID), d.handleEC2Events)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, err = ec2instanceapi.StartInstances(context.Background(),
		&ec2.StartInstancesInput{InstanceIds: []*string{aws.String(instanceID)}}, d.natsConn, testAccountID)
	assert.Falsef(t, awserrors.IsErrorCode(err, awserrors.ErrorInsufficientInstanceCapacity),
		"StartInstances of the fenced guest was refused for capacity its own fence freed: %v", err)
	require.Error(t, err, "the launch cannot mount a volume in this test")
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorServerInternal), "the start reached the mount: %v", err)
	assert.Equal(t, int(instanceTypeVCPUs(it)), mountedWithVCPU, "the launch runs with one charge for the guest")
	assert.Equal(t, 1, d.resourceMgr.canAllocate(it, 1),
		"the failed launch returns the start's charge, so the guest can still start here")
}
