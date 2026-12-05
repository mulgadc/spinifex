package instance

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2v1 "github.com/mulgadc/spinifex/contracts/ec2/v1"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingStopIntent records each stop intent and answers with err.
type recordingStopIntent struct {
	mu       sync.Mutex
	recorded []string
	err      error
}

func (r *recordingStopIntent) RecordStopIntent(_ context.Context, instanceID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recorded = append(r.recorded, instanceID)
	return r.err
}

func (r *recordingStopIntent) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.recorded...)
}

var stopCommand = ec2v1.EC2InstanceCommand{Attributes: ec2v1.EC2CommandAttributes{StopInstance: true}}

// A stop of a fenced guest is answered stopped-to-stopped only once the record
// holds it; a record that cannot be written fails the request, and the local
// stop stays so nothing here restarts the guest meanwhile.
func TestStopOfAFencedInstanceIsDurableBeforeItIsAcknowledged(t *testing.T) {
	fenced := func() *vm.VM {
		return &vm.VM{ID: "i-fenced", Status: vm.StateError, DesiredState: vm.DesiredRunning,
			Instance: &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String("Server.VolumeFenced")}}}
	}

	t.Run("recorded", func(t *testing.T) {
		mgr := mgrWith(map[string]*vm.VM{"i-fenced": fenced()})
		v, _ := mgr.Get("i-fenced")
		rec := &recordingStopIntent{}
		svc := &InstanceServiceImpl{vmMgr: mgr, stopIntent: rec}

		err := svc.StopOrTerminateInstance(t.Context(), v, stopCommand)

		require.ErrorIs(t, err, ErrInstanceAlreadyStopped)
		assert.Equal(t, []string{"i-fenced"}, rec.calls())
	})
	t.Run("record refused", func(t *testing.T) {
		mgr := mgrWith(map[string]*vm.VM{"i-fenced": fenced()})
		v, _ := mgr.Get("i-fenced")
		svc := &InstanceServiceImpl{vmMgr: mgr, stopIntent: &recordingStopIntent{err: errors.New("kv unavailable")}}

		err := svc.StopOrTerminateInstance(t.Context(), v, stopCommand)

		require.Error(t, err)
		assert.Equal(t, awserrors.ErrorServerInternal, err.Error(), "the customer retries; a stop that was not recorded is not acknowledged")
		mgr.Inspect(v, func(v *vm.VM) {
			assert.Equal(t, vm.DesiredStopped, v.DesiredState, "the local stop holds while the record catches up")
		})
	})
}

// blockingMounter holds Mount until release is closed, then refuses it, so a
// test can act while a restart sits in pending.
type blockingMounter struct {
	raceVolumeMounter

	entered chan struct{}
	release chan struct{}
}

func (b *blockingMounter) Mount(context.Context, *vm.VM) error {
	close(b.entered)
	<-b.release
	return errors.New("lease held by node-2")
}

// A stop that arrives while a fenced guest restarts in place is accepted, and
// the guest stays down when that launch fails.
func TestAStopDuringAFencedRestartIsHonoured(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	mounter := &blockingMounter{entered: make(chan struct{}), release: make(chan struct{})}
	mgr := vm.NewManager()
	mgr.SetDeps(vm.Deps{NodeID: "node-1", VolumeMounter: mounter})
	instance := &vm.VM{ID: "i-fenced", Status: vm.StateRunning, DesiredState: vm.DesiredRunning,
		Instance:    &ec2.Instance{},
		EBSRequests: vm.EBSRequests{Requests: []vm.EBSRequest{{Name: "vol-root"}}}}
	mgr.Insert(instance)
	guest := exec.Command("sleep", "300")
	require.NoError(t, guest.Start())
	exited := make(chan struct{})
	go func() { _ = guest.Wait(); close(exited) }()
	t.Cleanup(func() { _ = guest.Process.Kill(); <-exited })
	require.NoError(t, hostprocess.WritePidFile(instance.ID, guest.Process.Pid))
	mgr.FenceVolume(t.Context(), "vol-root", "volume lease moved to unknown")
	mgr.WaitForBackgroundWork()

	require.True(t, mgr.RelaunchVolumeFenced(instance))
	<-mounter.entered
	rec := &recordingStopIntent{}
	svc := &InstanceServiceImpl{vmMgr: mgr, stopIntent: rec}

	err := svc.StopOrTerminateInstance(t.Context(), instance, stopCommand)
	close(mounter.release)
	mgr.WaitForBackgroundWork()

	require.NoError(t, err, "a stop during the restart is accepted, not refused as pending")
	assert.Equal(t, []string{"i-fenced"}, rec.calls())
	assert.Equal(t, vm.StateError, mgr.Status(instance))
	mgr.Inspect(instance, func(v *vm.VM) {
		assert.Equal(t, vm.DesiredStopped, v.DesiredState)
		assert.True(t, vm.VolumeFenced(v.Instance), "a failed restart keeps the fence reason, so it shows stopped")
	})
	assert.False(t, mgr.CanRelaunchVolumeFenced(instance), "a guest the customer stopped is not restarted")
}

// A stop that arrives after the restart claimed the guest but before it reached
// pending is deferred like one during pending, never answered as a no-op.
func TestAStopAsAFencedRestartStartsIsDeferred(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	mounter := &blockingMounter{entered: make(chan struct{}), release: make(chan struct{})}
	close(mounter.release)
	mgr := vm.NewManager()
	claimed, proceed := make(chan struct{}), make(chan struct{})
	transition := func(v *vm.VM, target vm.InstanceState) error {
		if target == vm.StatePending {
			close(claimed)
			<-proceed
		}
		mgr.Inspect(v, func(v *vm.VM) { v.Status = target })
		return nil
	}
	mgr.SetDeps(vm.Deps{NodeID: "node-1", VolumeMounter: mounter, TransitionState: transition})
	instance := &vm.VM{ID: "i-fenced", Status: vm.StateRunning, DesiredState: vm.DesiredRunning,
		Instance:    &ec2.Instance{},
		EBSRequests: vm.EBSRequests{Requests: []vm.EBSRequest{{Name: "vol-root"}}}}
	mgr.Insert(instance)
	guest := exec.Command("sleep", "300")
	require.NoError(t, guest.Start())
	exited := make(chan struct{})
	go func() { _ = guest.Wait(); close(exited) }()
	t.Cleanup(func() { _ = guest.Process.Kill(); <-exited })
	require.NoError(t, hostprocess.WritePidFile(instance.ID, guest.Process.Pid))
	mgr.FenceVolume(t.Context(), "vol-root", "volume lease moved to unknown")
	mgr.WaitForBackgroundWork()

	started := make(chan bool, 1)
	go func() { started <- mgr.RelaunchVolumeFenced(instance) }()
	<-claimed
	require.Equal(t, vm.StateError, mgr.Status(instance), "the restart has claimed the guest but not moved it yet")
	rec := &recordingStopIntent{}
	svc := &InstanceServiceImpl{vmMgr: mgr, stopIntent: rec}

	err := svc.StopOrTerminateInstance(t.Context(), instance, stopCommand)
	close(proceed)
	require.True(t, <-started)
	mgr.WaitForBackgroundWork()

	require.NoError(t, err, "the stop is accepted and carried out after the launch, not answered as already stopped")
	assert.Equal(t, []string{"i-fenced"}, rec.calls())
	mgr.Inspect(instance, func(v *vm.VM) { assert.Equal(t, vm.DesiredStopped, v.DesiredState) })
	assert.False(t, mgr.CanRelaunchVolumeFenced(instance))
}
