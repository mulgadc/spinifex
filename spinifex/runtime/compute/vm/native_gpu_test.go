package vm

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const labType = "incus-a1000.lab"

// fakeNativeExecutor records calls in order. gate, when set, blocks Launch
// until it is closed, after entered is closed.
type fakeNativeExecutor struct {
	mu        sync.Mutex
	calls     []string
	launchErr error
	removeErr error
	entered   chan struct{}
	gate      chan struct{}
}

func (f *fakeNativeExecutor) Launch(_ context.Context, id string) error {
	f.mu.Lock()
	f.calls = append(f.calls, "launch "+id)
	err, entered, gate := f.launchErr, f.entered, f.gate
	f.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if gate != nil {
		<-gate
	}
	return err
}

func (f *fakeNativeExecutor) Remove(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "remove "+id)
	return f.removeErr
}

func (f *fakeNativeExecutor) setRemoveErr(err error) {
	f.mu.Lock()
	f.removeErr = err
	f.mu.Unlock()
}

func (f *fakeNativeExecutor) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

var _ NativeGPUExecutor = (*fakeNativeExecutor)(nil)

type nativeHarness struct {
	m       *Manager
	store   *fakeStateStore
	mounter *fakeVolumeMounter
	res     *fakeResourceController
	rt      *recordedTransitions
	exec    *fakeNativeExecutor
	up      []string
}

func newNativeHarness(t *testing.T, withExecutor bool) *nativeHarness {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	h := &nativeHarness{
		store:   newFakeStateStore(),
		mounter: &fakeVolumeMounter{},
		res:     newFakeResourceController(),
		rt:      &recordedTransitions{},
		exec:    &fakeNativeExecutor{},
	}
	h.m = NewManager()
	h.rt.bind(h.m)
	deps := Deps{
		NodeID:                     "lab-node",
		StateStore:                 h.store,
		VolumeMounter:              h.mounter,
		InstanceCleaner:            &recordingInstanceCleaner{},
		Resources:                  h.res,
		InstanceTypes:              fakeInstanceTypeResolver{labType: {}},
		TransitionState:            h.rt.apply,
		ShutdownSignal:             func() bool { return false },
		ConsumeCleanShutdownMarker: func() bool { return true },
		Hooks: ManagerHooks{OnInstanceUp: func(v *VM) error {
			h.up = append(h.up, v.ID)
			return nil
		}},
	}
	if withExecutor {
		deps.NativeGPU = h.exec
	}
	h.m.SetDeps(deps)
	return h
}

func labVM(id string, status InstanceState) *VM {
	return &VM{
		ID:           id,
		Status:       status,
		InstanceType: labType,
		AccountID:    "111122223333",
		FirstLaunch:  status == StatePending,
		Instance:     &ec2.Instance{},
		NativeGPU:    &NativeGPURuntime{Executor: "incus", ImageFingerprint: "fp", Name: id},
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(markFailedDeadline):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestNativeGPU_LaunchReachesRunningWithoutQEMUOrVolumes(t *testing.T) {
	h := newNativeHarness(t, true)
	v := labVM("i-0123456789abcdef0", StatePending)
	h.m.Insert(v)

	require.NoError(t, h.m.Run(context.Background(), v))

	assert.Equal(t, StateRunning, h.m.Status(v))
	assert.Equal(t, []string{"launch " + v.ID}, h.exec.callList())
	assert.Equal(t, []InstanceState{StateRunning}, h.rt.targets(v.ID))
	assert.Empty(t, h.mounter.mounted, "a lab launch never mounts volumes")
	assert.Nil(t, v.QMPClient, "a lab launch never connects QMP")
	assert.False(t, v.FirstLaunch)
	assert.Equal(t, []string{v.ID}, h.up)
}

func TestNativeGPU_LaunchWithoutExecutorIsRefused(t *testing.T) {
	h := newNativeHarness(t, false)
	v := labVM("i-0123456789abcdef1", StatePending)
	h.m.Insert(v)

	err := h.m.Run(context.Background(), v)
	require.ErrorIs(t, err, ErrNativeGPUUnavailable)
	assert.Empty(t, h.rt.targets(v.ID))
	assert.Empty(t, h.mounter.mounted)
}

// The executor reports running only after it saw it; a failed launch never
// writes Running, and the failed first launch is removed before the slot is freed.
func TestNativeGPU_FailedLaunchRemovesThenFreesSlot(t *testing.T) {
	h := newNativeHarness(t, true)
	h.exec.launchErr = errors.New("start failed")
	v := labVM("i-0123456789abcdef2", StatePending)
	h.m.Insert(v)

	require.Error(t, h.m.Run(context.Background(), v))
	assert.NotContains(t, h.rt.targets(v.ID), StateRunning)

	terminated := h.rt.waitFor(v.ID, StateTerminated)
	h.m.MarkFailed(context.Background(), v, "launch_failed")
	waitClosed(t, terminated, "terminated")
	h.m.WaitForBackgroundWork()

	assert.Equal(t, []string{"launch " + v.ID, "remove " + v.ID}, h.exec.callList())
	assert.Equal(t, 1, h.res.deallocateCount(labType))
	_, inMap := h.m.Get(v.ID)
	assert.False(t, inMap)
}

// An uncertain launch is persisted and holds the slot: nothing removes or
// relaunches it, and no later observation frees it.
func TestNativeGPU_UncertainLaunchHoldsSlot(t *testing.T) {
	h := newNativeHarness(t, true)
	h.exec.launchErr = fmt.Errorf("%w: init timed out", ErrNativeGPUUncertain)
	v := labVM("i-0123456789abcdef3", StatePending)
	h.m.Insert(v)

	require.ErrorIs(t, h.m.Run(context.Background(), v), ErrNativeGPUUncertain)
	assert.Equal(t, "launch", v.NativeGPU.Unresolved)
	saved, _, err := h.store.LoadRunningState("lab-node")
	require.NoError(t, err)
	require.Contains(t, saved, v.ID)
	assert.Equal(t, "launch", saved[v.ID].NativeGPU.Unresolved)

	h.m.MarkFailed(context.Background(), v, "launch_failed")
	h.m.WaitForBackgroundWork()

	assert.Equal(t, []string{"launch " + v.ID}, h.exec.callList(), "no remove after an uncertain launch")
	assert.Zero(t, h.res.deallocateCount(labType))
	assert.Equal(t, StateShuttingDown, h.m.Status(v))
	_, inMap := h.m.Get(v.ID)
	assert.True(t, inMap)

	h.exec.launchErr = nil
	h.m.Inspect(v, func(v *VM) { v.Status = StatePending })
	require.ErrorIs(t, h.m.Run(context.Background(), v), ErrNativeGPUUnresolved)
	assert.Len(t, h.exec.callList(), 1, "an unresolved instance is never launched again")
}

func TestNativeGPU_TerminateHoldsSlotUntilRemovalConfirmed(t *testing.T) {
	h := newNativeHarness(t, true)
	v := labVM("i-0123456789abcdef4", StatePending)
	h.m.Insert(v)
	require.NoError(t, h.m.Run(context.Background(), v))

	h.exec.setRemoveErr(errors.New("absence not confirmed"))
	require.Error(t, h.m.Terminate(v.ID))
	assert.Equal(t, StateShuttingDown, h.m.Status(v))
	assert.Zero(t, h.res.deallocateCount(labType))

	// Past both reaper thresholds, and with no PID file, the QEMU reapers
	// would finalize a QEMU instance. A lab instance is left alone.
	h.m.Inspect(v, func(v *VM) { v.ShuttingDownAt = time.Now().Add(-24 * time.Hour) })
	n, err := h.m.NewStuckTerminateReaper().Sweep(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
	n, err = h.m.NewOrphanQEMUReaper().Sweep(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, StateShuttingDown, h.m.Status(v))
	assert.Zero(t, h.res.deallocateCount(labType))

	h.exec.setRemoveErr(nil)
	require.NoError(t, h.m.terminateNativeGPU(v))
	assert.Equal(t, StateTerminated, h.m.Status(v))
	assert.Equal(t, 1, h.res.deallocateCount(labType))

	require.NoError(t, h.m.Terminate(v.ID), "a repeated terminate is a no-op")
	assert.Equal(t, 1, h.res.deallocateCount(labType))
}

func TestNativeGPU_UncertainRemovalIsNeverRetried(t *testing.T) {
	h := newNativeHarness(t, true)
	v := labVM("i-0123456789abcdef5", StatePending)
	h.m.Insert(v)
	require.NoError(t, h.m.Run(context.Background(), v))

	h.exec.setRemoveErr(fmt.Errorf("%w: delete timed out", ErrNativeGPUUncertain))
	require.Error(t, h.m.Terminate(v.ID))
	assert.Equal(t, "remove", v.NativeGPU.Unresolved)

	h.exec.setRemoveErr(nil)
	require.ErrorIs(t, h.m.terminateNativeGPU(v), ErrNativeGPUUnresolved)
	assert.Equal(t, []string{"launch " + v.ID, "remove " + v.ID}, h.exec.callList())
	assert.Zero(t, h.res.deallocateCount(labType))
}

// A terminate that lands while the executor is still creating waits for the
// launch, then removes the instance; Running is never written.
func TestNativeGPU_TerminateDuringLaunchRemovesAfterLaunch(t *testing.T) {
	h := newNativeHarness(t, true)
	h.exec.entered = make(chan struct{})
	h.exec.gate = make(chan struct{})
	v := labVM("i-0123456789abcdef6", StatePending)
	h.m.Insert(v)

	launched := make(chan error, 1)
	go func() { launched <- h.m.Run(context.Background(), v) }()
	waitClosed(t, h.exec.entered, "launch to start")

	terminated := make(chan error, 1)
	shuttingDown := h.rt.waitFor(v.ID, StateShuttingDown)
	go func() { terminated <- h.m.Terminate(v.ID) }()
	waitClosed(t, shuttingDown, "shutting-down")
	close(h.exec.gate)

	require.NoError(t, <-launched)
	require.NoError(t, <-terminated)
	assert.Equal(t, []string{"launch " + v.ID, "remove " + v.ID}, h.exec.callList())
	assert.NotContains(t, h.rt.targets(v.ID), StateRunning)
	assert.Equal(t, StateTerminated, h.m.Status(v))
	assert.Equal(t, 1, h.res.deallocateCount(labType))
}

func TestNativeGPU_StopAllLeavesLabInstanceRunning(t *testing.T) {
	h := newNativeHarness(t, true)
	v := labVM("i-0123456789abcdef7", StatePending)
	h.m.Insert(v)
	require.NoError(t, h.m.Run(context.Background(), v))

	require.NoError(t, h.m.StopAll())
	assert.Equal(t, StateRunning, h.m.Status(v))
	assert.Equal(t, []string{"launch " + v.ID}, h.exec.callList())
	assert.Zero(t, h.res.deallocateCount(labType))
}

// Restore holds a slot for every lab record and never relaunches one. A
// record cut off mid-transition may hide a create the executor still runs, so
// it stays unresolved: a later terminate neither removes it nor frees the slot.
func TestNativeGPU_RestoreHoldsSlotsAndNeverRelaunches(t *testing.T) {
	h := newNativeHarness(t, true)
	running := labVM("i-0000000000000000a", StateRunning)
	pending := labVM("i-0000000000000000b", StatePending)
	closing := labVM("i-0000000000000000c", StateShuttingDown)
	for _, v := range []*VM{running, pending, closing} {
		h.m.Insert(v)
	}

	h.m.Restore()
	h.m.WaitForBackgroundWork()

	assert.Equal(t, StateRunning, h.m.Status(running))
	assert.Empty(t, running.NativeGPU.Unresolved)
	assert.Equal(t, []string{running.ID}, h.up)

	assert.Equal(t, StateError, h.m.Status(pending))
	require.NotNil(t, pending.Instance.StateReason)
	assert.Equal(t, "native_gpu_launch_interrupted", *pending.Instance.StateReason.Message)
	assert.Equal(t, "restart:pending", pending.NativeGPU.Unresolved)
	assert.Equal(t, StateShuttingDown, h.m.Status(closing))
	assert.Equal(t, "restart:shutting-down", closing.NativeGPU.Unresolved)

	saved, _, err := h.store.LoadRunningState("lab-node")
	require.NoError(t, err)
	assert.Equal(t, "restart:pending", saved[pending.ID].NativeGPU.Unresolved)

	assert.Empty(t, h.exec.callList(), "restore neither launches nor removes")
	assert.Empty(t, h.mounter.mounted)
	assert.Equal(t, 3, h.res.allocateCount(labType), "every lab record keeps its slot")

	// The executor would now report both absent; terminate must still hold.
	require.Error(t, h.m.Terminate(pending.ID))
	require.ErrorIs(t, h.m.terminateNativeGPU(closing), ErrNativeGPUUnresolved)
	assert.Empty(t, h.exec.callList())
	assert.Zero(t, h.res.deallocateCount(labType))
	assert.Equal(t, 3, h.res.allocateCount(labType))
}
