package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/gpu"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gpuBackedCleaner is a minimal InstanceCleaner whose ReleaseGPU calls a real
// gpu.Manager (every other method is a no-op), mirroring the production
// instanceCleanerAdapter closely enough that crash-recovery GPU-release
// tests can assert against gpuManager.Available() directly instead of just
// recording that ReleaseGPU was called.
type gpuBackedCleaner struct {
	mgr *gpu.Manager
}

func (c *gpuBackedCleaner) DeleteVolumes(*VM) error                       { return nil }
func (c *gpuBackedCleaner) CleanupMgmtNetwork(*VM)                        {}
func (c *gpuBackedCleaner) ReleasePublicIP(*VM) error                     { return nil }
func (c *gpuBackedCleaner) ReleaseAutoAssignedPublicIP(*VM) (bool, error) { return false, nil }
func (c *gpuBackedCleaner) DetachAndDeleteENI(*VM) error                  { return nil }
func (c *gpuBackedCleaner) RemoveFromPlacementGroup(*VM) error            { return nil }
func (c *gpuBackedCleaner) RemoveFromSpotRequest(*VM) error               { return nil }

func (c *gpuBackedCleaner) ReleaseGPU(v *VM) error {
	if c.mgr == nil || len(v.GPUAttachments) == 0 {
		return nil
	}
	return c.mgr.Release(v.ID)
}

var _ InstanceCleaner = (*gpuBackedCleaner)(nil)

// claimMIGSliceForTest seeds a one-slice MIG pool and claims it for
// instanceID, returning the manager and the mdev path now attached. Uses the
// MIG path (not whole-GPU) so the test never touches real VFIO/sysfs state —
// MIG release is pure in-memory bookkeeping.
func claimMIGSliceForTest(t *testing.T, instanceID string) (*gpu.Manager, string) {
	t.Helper()
	mdevPath := filepath.Join(t.TempDir(), "mdev0")
	require.NoError(t, os.WriteFile(mdevPath, []byte("x"), 0o600))

	mgr := gpu.NewManager(nil)
	mgr.AddMIGInstances(gpu.GPUDevice{PCIAddress: "0000:03:00.0"}, []gpu.MIGInstance{
		{Profile: gpu.MIGProfile{Name: "1g.10gb"}, MdevPath: mdevPath},
	})
	_, _, err := mgr.Claim(instanceID, "1g.10gb")
	require.NoError(t, err)
	require.Equal(t, 0, mgr.Available(), "GPU slot must be claimed before the crash")
	return mgr, mdevPath
}

func TestClassifyCrashReason_CleanExit(t *testing.T) {
	assert.Equal(t, "clean-exit", ClassifyCrashReason(nil))
}

func TestClassifyCrashReason_OOMKill(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	require.NoError(t, cmd.Start())
	require.NoError(t, cmd.Process.Kill())
	waitErr := cmd.Wait()
	require.Error(t, waitErr)
	assert.Equal(t, "oom-killed", ClassifyCrashReason(waitErr))
}

func TestClassifyCrashReason_ExitCode(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 42")
	waitErr := cmd.Run()
	require.Error(t, waitErr)
	assert.Equal(t, "exit-42", ClassifyCrashReason(waitErr))
}

func TestClassifyCrashReason_Unknown(t *testing.T) {
	err := fmt.Errorf("some random error")
	assert.Equal(t, "unknown", ClassifyCrashReason(err))
}

func TestRestartBackoff_Exponential(t *testing.T) {
	tests := []struct {
		restartCount int
		want         time.Duration
	}{
		{0, 5 * time.Second},
		{1, 10 * time.Second},
		{2, 20 * time.Second},
		{3, 40 * time.Second},
		{4, 80 * time.Second},
		{5, 120 * time.Second},
		{6, 120 * time.Second},
		{100, 120 * time.Second},
	}

	for _, tc := range tests {
		got := RestartBackoff(tc.restartCount)
		assert.Equal(t, tc.want, got, "Backoff mismatch at restart count %d", tc.restartCount)
	}
}

// crashTestManager builds a Manager wired with the dependencies most crash
// and watchdog tests need: a recording resource controller, a static
// instance-type resolver, a recording transition state, and a controllable
// shutdown signal.
//
// Sets XDG_RUNTIME_DIR to a per-test tempdir so PID-file paths
// (hostprocess.WaitForPidFileRemoval, ReadPidFile) cannot collide between
// tests sharing the host's real runtime dir.
func crashTestManager(t *testing.T) (m *Manager, rc *fakeResourceController, rt *recordedTransitions, shuttingDown *atomic.Bool) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	prevAfter := restartAfterFunc
	t.Cleanup(func() { restartAfterFunc = prevAfter })
	restartAfterFunc = func(_ time.Duration, _ func()) *time.Timer {
		return time.NewTimer(time.Hour)
	}
	rc = newFakeResourceController()
	rt = &recordedTransitions{}
	shuttingDown = &atomic.Bool{}
	m = NewManager()
	rt.bind(m)
	m.SetDeps(Deps{
		NodeID:    "test-node",
		Resources: rc,
		InstanceTypes: fakeInstanceTypeResolver{
			"t3.micro": {VCPUs: 1, MemoryMiB: 1024, Architecture: "x86_64"},
		},
		TransitionState: rt.apply,
		ShutdownSignal:  shuttingDown.Load,
	})
	return m, rc, rt, shuttingDown
}

func TestHandleCrash_SkipsNonRunning(t *testing.T) {
	m, rc, _, _ := crashTestManager(t)

	instance := &VM{
		ID:           "i-stopped",
		Status:       StateStopped,
		InstanceType: "t3.micro",
	}
	m.Insert(instance)

	m.HandleCrash(instance, fmt.Errorf("test error"))

	assert.Equal(t, StateStopped, m.Status(instance), "non-running instance must not transition on crash")
	assert.Zero(t, rc.deallocateCount("t3.micro"), "non-running instance must not deallocate")
}

func TestHandleCrash_SkipsShuttingDown(t *testing.T) {
	m, rc, _, shuttingDown := crashTestManager(t)
	shuttingDown.Store(true)

	instance := &VM{
		ID:           "i-shutdown",
		Status:       StateRunning,
		InstanceType: "t3.micro",
	}
	m.Insert(instance)

	m.HandleCrash(instance, fmt.Errorf("test error"))

	assert.Equal(t, StateRunning, m.Status(instance), "shutdown skip must leave status untouched")
	assert.Zero(t, rc.deallocateCount("t3.micro"), "shutdown skip must not deallocate")
}

func TestHandleCrash_CoreFlow(t *testing.T) {
	m, rc, rt, _ := crashTestManager(t)
	require.NoError(t, rc.Allocate("t3.micro"))
	require.Equal(t, 1, rc.allocateCount("t3.micro"))

	tmpDir := t.TempDir()
	qmpPath := filepath.Join(tmpDir, "qmp.sock")
	require.NoError(t, os.WriteFile(qmpPath, []byte("dummy"), 0o600))

	instance := &VM{
		ID:           "i-core",
		Status:       StateRunning,
		InstanceType: "t3.micro",
		Config:       Config{QMPSocket: qmpPath},
	}
	m.Insert(instance)

	m.HandleCrash(instance, fmt.Errorf("test crash"))

	assert.Equal(t, StateError, m.Status(instance), "crash must transition to Error")
	targets := rt.targets("i-core")
	require.NotEmpty(t, targets, "TransitionState must be invoked")
	assert.Equal(t, StateError, targets[0])

	assert.Equal(t, 1, instance.Health.CrashCount)
	assert.False(t, instance.Health.LastCrashTime.IsZero())
	assert.Equal(t, "unknown", instance.Health.LastCrashReason)
	assert.False(t, instance.Health.FirstCrashTime.IsZero())

	assert.Equal(t, 1, rc.deallocateCount("t3.micro"), "crashed instance resources must be deallocated")

	_, err := os.Stat(qmpPath)
	assert.True(t, os.IsNotExist(err), "QMP socket must be removed")
}

// A reservation-bound instance returns its slot to the reservation through the
// deallocateResources chokepoint, never to the general pool (net-zero swap).
func TestHandleCrash_ReservationBoundReleasesToReservation(t *testing.T) {
	m, rc, _, _ := crashTestManager(t)

	tmpDir := t.TempDir()
	qmpPath := filepath.Join(tmpDir, "qmp.sock")
	require.NoError(t, os.WriteFile(qmpPath, []byte("dummy"), 0o600))

	instance := &VM{
		ID:                    "i-cr",
		Status:                StateRunning,
		InstanceType:          "t3.micro",
		CapacityReservationId: "cr-0123456789abcdef0",
		Config:                Config{QMPSocket: qmpPath},
	}
	m.Insert(instance)

	m.HandleCrash(instance, fmt.Errorf("test crash"))

	assert.Equal(t, 1, rc.releaseCount(), "slot must return to the reservation")
	assert.Zero(t, rc.deallocateCount("t3.micro"), "reservation-bound release must not hit the general pool")
}

// A crashed reservation-bound instance drops its binding: the slot went back to
// the reservation, and the restart runs on general capacity, so a later
// stop/terminate must not double-credit the reservation's shared counter.
func TestHandleCrash_ReservationBoundClearsBindingForRestart(t *testing.T) {
	m, rc, _, _ := crashTestManager(t)

	instance := &VM{
		ID:                    "i-cr-clear",
		Status:                StateRunning,
		InstanceType:          "t3.micro",
		CapacityReservationId: "cr-0123456789abcdef0",
	}
	m.Insert(instance)

	m.HandleCrash(instance, fmt.Errorf("test crash"))

	assert.Equal(t, 1, rc.releaseCount(), "slot must return to the reservation on crash")
	assert.Empty(t, instance.CapacityReservationId, "binding must be cleared so restart uses general capacity")
	stored, ok := m.Get(instance.ID)
	require.True(t, ok)
	assert.Empty(t, stored.CapacityReservationId, "cleared binding must be persisted on the stored VM")
}

func TestHandleCrash_FirstCrashSetsTime(t *testing.T) {
	m, _, _, _ := crashTestManager(t)

	instance := &VM{
		ID:           "i-firstcrash",
		Status:       StateRunning,
		InstanceType: "t3.micro",
	}
	m.Insert(instance)

	m.HandleCrash(instance, fmt.Errorf("crash 1"))
	firstTime := instance.Health.FirstCrashTime
	assert.False(t, firstTime.IsZero())
	assert.Equal(t, 1, instance.Health.CrashCount)

	m.UpdateState(instance.ID, func(v *VM) {
		v.Status = StateRunning
	})

	m.HandleCrash(instance, fmt.Errorf("crash 2"))

	assert.Equal(t, firstTime, instance.Health.FirstCrashTime,
		"FirstCrashTime must remain set to the first crash")
	assert.Equal(t, 2, instance.Health.CrashCount)
}

// TestHandleCrash_UnknownInstanceType verifies a crash on a VM with an
// instance type not in the resolver still completes the state transition
// and health bookkeeping — even though MaybeRestart will later refuse to
// restart it.
func TestHandleCrash_UnknownInstanceType(t *testing.T) {
	m, _, _, _ := crashTestManager(t)

	instance := &VM{
		ID:           "i-unknown",
		Status:       StateRunning,
		InstanceType: "z99.nonexistent",
	}
	m.Insert(instance)

	m.HandleCrash(instance, fmt.Errorf("crash"))

	assert.Equal(t, StateError, m.Status(instance))
	assert.Equal(t, 1, instance.Health.CrashCount)
}

func TestMaybeRestart_ExceedsMaxInWindow(t *testing.T) {
	m, _, _, _ := crashTestManager(t)

	instance := &VM{
		ID:           "i-maxcrash",
		Status:       StateError,
		InstanceType: "t3.micro",
		Health: InstanceHealthState{
			CrashCount:     MaxRestartsInWindow + 1,
			FirstCrashTime: time.Now(),
			RestartCount:   MaxRestartsInWindow,
		},
	}
	m.Insert(instance)

	m.MaybeRestart(instance)

	assert.Equal(t, StateError, m.Status(instance), "exhausted-window instance must remain in error")
	assert.Equal(t, MaxRestartsInWindow, instance.Health.RestartCount,
		"RestartCount must not increment when exceeded")
}

// TestMaybeRestart_ExceedsMaxInWindow_ReleasesGPU is the regression test for
// A GPU instance that crashes past restart-exhaustion must
// release its GPU pool slot instead of holding it forever in StateError,
// since no restart will ever be scheduled to reclaim it.
func TestMaybeRestart_ExceedsMaxInWindow_ReleasesGPU(t *testing.T) {
	m, _, _, _ := crashTestManager(t)
	mgr, mdevPath := claimMIGSliceForTest(t, "i-gpu-exhausted")
	m.SetDeps(Deps{
		NodeID:          "test-node",
		Resources:       newFakeResourceController(),
		InstanceTypes:   fakeInstanceTypeResolver{"t3.micro": {VCPUs: 1, MemoryMiB: 1024, Architecture: "x86_64"}},
		InstanceCleaner: &gpuBackedCleaner{mgr: mgr},
	})

	instance := &VM{
		ID:             "i-gpu-exhausted",
		Status:         StateError,
		InstanceType:   "t3.micro",
		GPUAttachments: []gpu.GPUAttachment{{MdevPath: mdevPath}},
		Health: InstanceHealthState{
			CrashCount:     MaxRestartsInWindow + 1,
			FirstCrashTime: time.Now(),
			RestartCount:   MaxRestartsInWindow,
		},
	}
	m.Insert(instance)

	m.MaybeRestart(instance)

	assert.Equal(t, 1, mgr.Available(),
		"GPU slot must return to the pool once restarts are exhausted")
	assert.Empty(t, instance.GPUAttachments,
		"GPUAttachments must be cleared once the slot is released")
}

func TestMaybeRestart_ResetsAfterWindow(t *testing.T) {
	m, _, _, _ := crashTestManager(t)

	instance := &VM{
		ID:           "i-windowreset",
		Status:       StateError,
		InstanceType: "t3.micro",
		Health: InstanceHealthState{
			CrashCount:     5,
			FirstCrashTime: time.Now().Add(-RestartWindow - time.Minute),
			RestartCount:   5,
		},
	}
	m.Insert(instance)

	m.MaybeRestart(instance)

	assert.Equal(t, 1, instance.Health.CrashCount,
		"crash count must reset to 1 once the window expires")
	assert.Equal(t, 0, instance.Health.RestartCount,
		"restart count must reset to 0 once the window expires")
}

// countScheduledRestarts replaces the restart seam with a counter. RestartCount
// only moves inside the scheduled callback, so a guard that refuses to restart
// is observable here and nowhere on the instance itself.
func countScheduledRestarts(t *testing.T) *atomic.Int32 {
	t.Helper()
	var scheduled atomic.Int32
	prev := restartAfterFunc
	t.Cleanup(func() { restartAfterFunc = prev })
	restartAfterFunc = func(_ time.Duration, _ func()) *time.Timer {
		scheduled.Add(1)
		return time.NewTimer(time.Hour)
	}
	return &scheduled
}

func TestMaybeRestart_SkipsShuttingDown(t *testing.T) {
	m, _, _, shuttingDown := crashTestManager(t)
	scheduled := countScheduledRestarts(t)
	shuttingDown.Store(true)

	instance := &VM{
		ID:           "i-restart-shutdown",
		Status:       StateError,
		InstanceType: "t3.micro",
		Health: InstanceHealthState{
			CrashCount:     1,
			FirstCrashTime: time.Now(),
		},
	}
	m.Insert(instance)

	m.MaybeRestart(instance)

	assert.Zero(t, scheduled.Load(), "shutdown skip must not schedule a restart")
}

func TestMaybeRestart_UnknownInstanceType(t *testing.T) {
	m, _, _, _ := crashTestManager(t)
	scheduled := countScheduledRestarts(t)

	instance := &VM{
		ID:           "i-restart-unknown",
		Status:       StateError,
		InstanceType: "z99.nonexistent",
		Health: InstanceHealthState{
			CrashCount:     1,
			FirstCrashTime: time.Now(),
		},
	}
	m.Insert(instance)

	m.MaybeRestart(instance)

	assert.Zero(t, scheduled.Load(),
		"unknown instance type must not schedule a restart")
}

func TestMaybeRestart_InsufficientResources(t *testing.T) {
	m, rc, _, _ := crashTestManager(t)
	scheduled := countScheduledRestarts(t)
	rc.canAllocateRet = 0

	instance := &VM{
		ID:           "i-restart-nores",
		Status:       StateError,
		InstanceType: "t3.micro",
		Health: InstanceHealthState{
			CrashCount:     1,
			FirstCrashTime: time.Now(),
		},
	}
	m.Insert(instance)

	m.MaybeRestart(instance)

	assert.Zero(t, scheduled.Load(),
		"insufficient resources must not schedule a restart")
}

// TestMaybeRestart_SchedulesRestart asserts the all-guards-pass branch
// reaches the scheduling path. The restartAfterFunc seam is overridden
// so the real 5s+ backoff timer never fires — that timer would otherwise
// fire post-test and panic on the manager's nil VolumeMounter.
func TestMaybeRestart_SchedulesRestart(t *testing.T) {
	m, _, _, _ := crashTestManager(t)

	var scheduledDelay time.Duration
	var scheduledCount atomic.Int32
	prev := restartAfterFunc
	t.Cleanup(func() { restartAfterFunc = prev })
	restartAfterFunc = func(d time.Duration, _ func()) *time.Timer {
		scheduledDelay = d
		scheduledCount.Add(1)
		return time.NewTimer(time.Hour)
	}

	instance := &VM{
		ID:           "i-restart-schedule",
		Status:       StateError,
		InstanceType: "t3.micro",
		Health: InstanceHealthState{
			CrashCount:     1,
			FirstCrashTime: time.Now(),
			RestartCount:   0,
		},
	}
	m.Insert(instance)

	m.MaybeRestart(instance)

	assert.Equal(t, int32(1), scheduledCount.Load(), "MaybeRestart must schedule exactly one restart")
	assert.Equal(t, RestartBackoff(0), scheduledDelay, "scheduled delay must match backoff for RestartCount=0")
	assert.Equal(t, 1, instance.Health.CrashCount,
		"counter reset path must not run when window is still open")
	assert.Equal(t, 0, instance.Health.RestartCount,
		"MaybeRestart must not increment RestartCount itself")
}

// TestRestartCrashedInstance_NotInError verifies the wrong-state guard
// short-circuits before touching the resource controller.
func TestRestartCrashedInstance_NotInError(t *testing.T) {
	m, rc, _, _ := crashTestManager(t)

	instance := &VM{
		ID:           "i-not-error",
		Status:       StateRunning,
		InstanceType: "t3.micro",
	}
	m.Insert(instance)

	instance.chargeReturned.Store(true) // a crash returned its charge
	m.RestartCrashedInstance(instance)

	assert.Equal(t, 0, rc.allocateCount("t3.micro"),
		"non-error instance must not be re-allocated")
	assert.Equal(t, StateRunning, m.Status(instance))
}

// TestRestartCrashedInstance_ShuttingDown verifies the shutdown guard
// inside RestartCrashedInstance — the late check between scheduling and
// relaunch — short-circuits before touching the resource controller.
func TestRestartCrashedInstance_ShuttingDown(t *testing.T) {
	m, rc, _, shuttingDown := crashTestManager(t)
	shuttingDown.Store(true)

	instance := &VM{
		ID:           "i-shutdown-restart",
		Status:       StateError,
		InstanceType: "t3.micro",
	}
	m.Insert(instance)

	instance.chargeReturned.Store(true) // a crash returned its charge
	m.RestartCrashedInstance(instance)

	assert.Equal(t, 0, rc.allocateCount("t3.micro"),
		"shutdown-guarded restart must not allocate resources")
	assert.Equal(t, StateError, m.Status(instance))
}

// reasonRecordingStore records the StateReason code of one instance at each
// SaveRunningState, so a test can tell what was persisted, not only what is in memory.
type reasonRecordingStore struct {
	*fakeStateStore

	id    string
	codes []string
}

func (s *reasonRecordingStore) SaveRunningState(nodeID string, view func(func(map[string]*VM))) error {
	view(func(snap map[string]*VM) {
		if v, ok := snap[s.id]; ok && v.Instance != nil && v.Instance.StateReason != nil {
			s.codes = append(s.codes, aws.StringValue(v.Instance.StateReason.Code))
		}
	})
	return s.fakeStateStore.SaveRunningState(nodeID, view)
}

func allocateFailureManager(t *testing.T, id string) (*Manager, *reasonRecordingStore) {
	t.Helper()
	m, rc, rt, _ := crashTestManager(t)
	rc.allocateErr = errors.New("no capacity")
	store := &reasonRecordingStore{fakeStateStore: newFakeStateStore(), id: id}
	m.SetDeps(Deps{
		NodeID:          "test-node",
		Resources:       rc,
		StateStore:      store,
		TransitionState: rt.apply,
	})
	return m, store
}

// TestRestartCrashedInstance_AllocateFailure verifies the allocator-error
// branch leaves the instance in StateError without invoking Run, and persists
// a reason that names the capacity refusal.
func TestRestartCrashedInstance_AllocateFailure(t *testing.T) {
	m, store := allocateFailureManager(t, "i-alloc-fail")

	instance := &VM{
		ID:           "i-alloc-fail",
		Status:       StateError,
		InstanceType: "t3.micro",
		Instance:     &ec2.Instance{},
	}
	m.Insert(instance)

	instance.chargeReturned.Store(true) // a crash returned its charge
	m.RestartCrashedInstance(instance)

	assert.Equal(t, StateError, m.Status(instance))
	assert.Equal(t, 1, instance.Health.RestartCount,
		"RestartCount is incremented before the allocate attempt")
	require.NotNil(t, instance.Instance.StateReason, "a refused restart must say why the instance is stopped")
	assert.Equal(t, "Server.InsufficientInstanceCapacity", aws.StringValue(instance.Instance.StateReason.Code))
	assert.Contains(t, aws.StringValue(instance.Instance.StateReason.Message), "no capacity")
	assert.Equal(t, []string{"Server.InsufficientInstanceCapacity"}, store.codes,
		"the refused restart must persist its reason, because no transition follows to persist it")
}

// A capacity refusal must not replace a fence reason, because the fence reason
// is what keeps every automatic relaunch away from the instance's volumes.
func TestRestartCrashedInstance_AllocateFailureKeepsFenceReason(t *testing.T) {
	for _, code := range []string{fenceStateReasonCode, isolationFenceStateReasonCode} {
		t.Run(code, func(t *testing.T) {
			m, _ := allocateFailureManager(t, "i-alloc-fenced")
			instance := &VM{
				ID:           "i-alloc-fenced",
				Status:       StateError,
				InstanceType: "t3.micro",
				Instance:     &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String(code)}},
			}
			m.Insert(instance)

			instance.chargeReturned.Store(true) // a crash returned its charge
			m.RestartCrashedInstance(instance)

			assert.Equal(t, code, aws.StringValue(instance.Instance.StateReason.Code))
		})
	}
}

// TestRestartCrashedInstance_RefreshesLaunchTime guards the pending-watchdog
// hazard: the crash-restart re-enters StatePending, so LaunchTime must be
// refreshed. A stale original time makes scanAndMarkStuckPending trip
// launch_timeout on its next tick and terminate the relaunch mid-flight.
func TestRestartCrashedInstance_RefreshesLaunchTime(t *testing.T) {
	m, rc, _, _ := crashTestManager(t)
	rc.allocateErr = errors.New("stop before Run") // isolate the state refresh

	stale := time.Now().Add(-24 * time.Hour)
	instance := &VM{
		ID:           "i-stale-launch",
		Status:       StateError,
		InstanceType: "t3.micro",
		Instance:     &ec2.Instance{LaunchTime: &stale},
	}
	m.Insert(instance)

	instance.chargeReturned.Store(true) // a crash returned its charge
	m.RestartCrashedInstance(instance)

	require.NotNil(t, instance.Instance.LaunchTime)
	assert.True(t, instance.Instance.LaunchTime.After(stale),
		"crash-restart must refresh LaunchTime so the pending watchdog gives a fresh window")
}

// TestRestartCrashedInstance_RunFailureRollback covers the post-Allocate
// Run-failure path: Allocate succeeds, transition to Pending succeeds,
// then m.Run fails (Mount error). The rollback must deallocate the
// reservation and transition the instance back to StateError. A
// regression that skipped the deallocate would leak one reservation
// per crash-then-restart-fail cycle until the daemon restarts.
func TestRestartCrashedInstance_RunFailureRollback(t *testing.T) {
	m, rc, rt, _ := crashTestManager(t)

	// Wire a VolumeMounter that fails so m.Run returns an error after the
	// successful Allocate + Pending transition. SetDeps replaces deps
	// entirely, so re-supply the existing wiring from crashTestManager.
	mounter := &fakeVolumeMounter{mountErr: errors.New("mount failed during restart")}
	var reasonAtError *ec2.StateReason
	m.SetDeps(Deps{
		NodeID:        "test-node",
		Resources:     rc,
		VolumeMounter: mounter,
		InstanceTypes: fakeInstanceTypeResolver{"t3.micro": {VCPUs: 1, MemoryMiB: 1024, Architecture: "x86_64"}},
		TransitionState: func(v *VM, target InstanceState) error {
			if target == StateError {
				reasonAtError = v.Instance.StateReason
			}
			return rt.apply(v, target)
		},
	})

	// Pre-allocate one reservation so the deallocate-on-rollback is
	// observable as a return-to-baseline rather than a negative count.
	require.NoError(t, rc.Allocate("t3.micro"))
	baseline := rc.allocateCount("t3.micro")

	instance := &VM{
		ID:           "i-rollback",
		Status:       StateError,
		InstanceType: "t3.micro",
		Instance:     &ec2.Instance{},
	}
	m.Insert(instance)

	instance.chargeReturned.Store(true) // a crash returned its charge
	m.RestartCrashedInstance(instance)

	assert.Equal(t, baseline, rc.allocateCount("t3.micro"),
		"Run-failure rollback must net allocations back to baseline")
	assert.Equal(t, 1, rc.deallocateCount("t3.micro"),
		"Deallocate must be invoked exactly once on Run-failure rollback")
	assert.Equal(t, []string{"i-rollback"}, mounter.mounted,
		"Mount must have been attempted (proves the launch progressed past the Pending transition)")

	targets := rt.targets("i-rollback")
	require.Len(t, targets, 2, "expected two transitions: Pending then back to Error")
	assert.Equal(t, StatePending, targets[0])
	assert.Equal(t, StateError, targets[1])
	assert.Equal(t, StateError, m.Status(instance),
		"instance must end in StateError after Run-failure rollback")
	require.NotNil(t, reasonAtError, "a failed relaunch must say why the instance is stopped before it settles in error")
	assert.Equal(t, "Server.InternalError", aws.StringValue(reasonAtError.Code))
	assert.Contains(t, aws.StringValue(reasonAtError.Message), "mount failed during restart")
}

// A fence that lands while the relaunch mounts keeps its reason, so no
// automatic path treats the instance as unfenced afterwards.
func TestRestartCrashedInstance_RunFailureKeepsFenceReason(t *testing.T) {
	m, rc, rt, _ := crashTestManager(t)
	mounter := &fakeVolumeMounter{mountErr: errors.New("volume lease held by node-b")}
	mounter.onMount = func(v *VM) { m.FenceVolume(context.Background(), "vol-1", "lease moved to node-b") }
	m.SetDeps(Deps{
		NodeID:          "test-node",
		Resources:       rc,
		VolumeMounter:   mounter,
		InstanceTypes:   fakeInstanceTypeResolver{"t3.micro": {VCPUs: 1, MemoryMiB: 1024, Architecture: "x86_64"}},
		TransitionState: rt.apply,
	})
	instance := &VM{ID: "i-fenced", Status: StateError, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
	instance.EBSRequests.Requests = []EBSRequest{{Name: "vol-1"}}
	m.Insert(instance)

	instance.chargeReturned.Store(true) // a crash returned its charge
	m.RestartCrashedInstance(instance)
	m.goroutineWg.Wait()

	m.Inspect(instance, func(v *VM) { assert.True(t, VolumeFenced(v.Instance)) })
}

// TestRestartCrashedInstance_RunFailureReleasesGPU is the regression test for
// When the relaunch attempt itself fails, the instance settles
// back in StateError for good — the GPU pool slot it still held from before
// the crash must be released, not left claimed forever.
func TestRestartCrashedInstance_RunFailureReleasesGPU(t *testing.T) {
	m, rc, rt, _ := crashTestManager(t)
	mgr, mdevPath := claimMIGSliceForTest(t, "i-rollback-gpu")

	mounter := &fakeVolumeMounter{mountErr: errors.New("mount failed during restart")}
	m.SetDeps(Deps{
		NodeID:          "test-node",
		Resources:       rc,
		VolumeMounter:   mounter,
		InstanceTypes:   fakeInstanceTypeResolver{"t3.micro": {VCPUs: 1, MemoryMiB: 1024, Architecture: "x86_64"}},
		TransitionState: rt.apply,
		InstanceCleaner: &gpuBackedCleaner{mgr: mgr},
	})

	instance := &VM{
		ID:             "i-rollback-gpu",
		Status:         StateError,
		InstanceType:   "t3.micro",
		GPUAttachments: []gpu.GPUAttachment{{MdevPath: mdevPath}},
	}
	m.Insert(instance)

	instance.chargeReturned.Store(true) // a crash returned its charge
	m.RestartCrashedInstance(instance)

	assert.Equal(t, StateError, m.Status(instance))
	assert.Equal(t, 1, mgr.Available(),
		"GPU slot must return to the pool when the relaunch attempt fails")
	assert.Empty(t, instance.GPUAttachments,
		"GPUAttachments must be cleared once the slot is released")
}

func TestRecordQMPFailure_StampsImpairedAtThreshold(t *testing.T) {
	m := NewManager()
	instance := &VM{ID: "i-qmp", Status: StateRunning}
	m.Insert(instance)

	for i := 1; i < QMPMaxConsecutiveFailures; i++ {
		count := m.recordQMPFailure(instance)
		assert.Equal(t, i, count)
		assert.True(t, instance.Health.ImpairedSince.IsZero(),
			"must not stamp ImpairedSince before threshold")
	}

	count := m.recordQMPFailure(instance)
	assert.Equal(t, QMPMaxConsecutiveFailures, count)
	assert.False(t, instance.Health.ImpairedSince.IsZero(),
		"must stamp ImpairedSince at threshold")
}

func TestRecordQMPSuccess_ClearsFailureState(t *testing.T) {
	m := NewManager()
	instance := &VM{ID: "i-qmp", Status: StateRunning}
	m.Insert(instance)

	for range QMPMaxConsecutiveFailures {
		m.recordQMPFailure(instance)
	}
	require.False(t, instance.Health.ImpairedSince.IsZero())

	m.recordQMPSuccess(instance)
	assert.Zero(t, instance.Health.QMPConsecutiveFailures)
	assert.True(t, instance.Health.ImpairedSince.IsZero(), "success must clear ImpairedSince")
	assert.False(t, instance.Health.LastQMPSuccess.IsZero(), "success must stamp LastQMPSuccess")
}

// A load balancer VM opens no volume and holds no charge, so its restart must not take
// the unbound charge of another launch. A guest with a volume still binds its own.
func TestChargeForRestart_BindsOnlyAGuestThatOpensAVolume(t *testing.T) {
	for typeName, want := range map[string][]string{"sys.micro": nil, "sys.medium": {"i-1"}, "t3.micro": {"i-1"}} {
		t.Run(typeName, func(t *testing.T) {
			rc := newFakeResourceController()
			m := NewManager()
			m.SetDeps(Deps{Resources: rc})
			crashed := &VM{ID: "i-1", InstanceType: typeName, Status: StatePending}
			crashed.chargeReturned.Store(true)
			assert.True(t, m.chargeForRestart(crashed))
			bound, _ := rc.exportCalls()
			assert.Equal(t, want, bound)
		})
	}
}
