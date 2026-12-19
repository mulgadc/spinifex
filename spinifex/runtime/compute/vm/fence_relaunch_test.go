package vm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fencedHere is a guest on vol-1 that m stopped with a volume fence, its
// teardown finished, as a stalled lease leaves it.
func fencedHere(t *testing.T, m *Manager, id string) *VM {
	t.Helper()
	instance := vmUsingVolume(id, "vol-1")
	instance.InstanceType = "t3.micro"
	m.Insert(instance)
	stubGuest(t, id)
	require.Equal(t, id, m.FenceVolume(t.Context(), "vol-1", "volume lease moved to unknown"))
	m.goroutineWg.Wait()
	return instance
}

// Only a guest this process stopped with a volume fence, still wanted running
// here and not under another restart or teardown, may restart in place.
func TestRelaunchVolumeFenced_OnlyForAVolumeFence(t *testing.T) {
	reason := func(code string) *ec2.Instance {
		return &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String(code)}}
	}
	refused := map[string]func(t *testing.T, m *Manager) *VM{
		"isolation fence": func(_ *testing.T, m *Manager) *VM {
			v := &VM{ID: "i-iso", Status: StateError, Instance: reason(isolationFenceStateReasonCode)}
			m.Insert(v)
			return v
		},
		"ordinary error": func(_ *testing.T, m *Manager) *VM {
			v := &VM{ID: "i-failed", Status: StateError, Instance: reason("Server.RecoveryFailed")}
			m.Insert(v)
			return v
		},
		"fenced before this process started": func(_ *testing.T, m *Manager) *VM {
			v := &VM{ID: "i-restored", Status: StateError, Instance: reason(fenceStateReasonCode)}
			m.Insert(v)
			return v
		},
		"stopped by the customer": func(t *testing.T, m *Manager) *VM {
			v := fencedHere(t, m, "i-stopped")
			m.Inspect(v, func(v *VM) { v.DesiredState = DesiredStopped })
			return v
		},
		"claimed by the rejoin teardown": func(t *testing.T, m *Manager) *VM {
			v := fencedHere(t, m, "i-moved")
			require.True(t, m.ClaimSuperseded(v))
			return v
		},
		"a guest the fence could not show stopped": func(t *testing.T, m *Manager) *VM {
			t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
			v := vmUsingVolume("i-unkillable", "vol-1")
			m.Insert(v)
			m.FenceVolume(t.Context(), "vol-1", "volume lease moved to unknown")
			m.goroutineWg.Wait()
			return v
		},
	}
	for name, build := range refused {
		t.Run(name, func(t *testing.T) {
			m, _, _, _, _ := shutdownTestManager(t)
			v := build(t, m)
			assert.False(t, m.CanRelaunchVolumeFenced(v))
			assert.False(t, m.RelaunchVolumeFenced(v))
			assert.Equal(t, StateError, m.Status(v))
		})
	}

	t.Run("a guest this process fenced", func(t *testing.T) {
		m, _, mounter, _, _ := shutdownTestManager(t)
		mounter.mountErr = errors.New("lease held by node-2")
		v := fencedHere(t, m, "i-fenced")
		assert.True(t, m.CanRelaunchVolumeFenced(v))
		assert.True(t, m.RelaunchVolumeFenced(v))
		m.goroutineWg.Wait()
		assert.False(t, m.RelaunchIsolationFenced(v), "the isolation restart still refuses a volume fence")
	})
}

// TestS7_AFailedFencedRestartKeepsTheInstanceAndItsVolumes enforces
// ADR-0003:S7 on the restart in place: a mount refused because another node
// holds the lease leaves the instance fenced, never terminated, volumes kept.
func TestS7_AFailedFencedRestartKeepsTheInstanceAndItsVolumes(t *testing.T) {
	m, _, mounter, cleaner, rt := shutdownTestManager(t)
	mounter.mountErr = errors.New("volume is held by node-2")
	instance := fencedHere(t, m, "i-fenced")

	require.True(t, m.RelaunchVolumeFenced(instance))
	m.goroutineWg.Wait()

	assert.Equal(t, StateError, m.Status(instance))
	m.Inspect(instance, func(v *VM) {
		assert.True(t, VolumeFenced(v.Instance), "ADR-0003:S7: the fence reason stays, so no other path relaunches it")
	})
	assert.NotContains(t, rt.targets(instance.ID), StateShuttingDown, "ADR-0003:S7: a failed restart must not start a terminate")
	assert.NotContains(t, rt.targets(instance.ID), StateTerminated, "ADR-0003:S7: a failed restart must not terminate the instance")
	assert.Zero(t, cleaner.deleteVolumesCount(), "ADR-0003:S7: a failed restart must not delete a volume")
}

// A stop that arrived while the restart launched is carried out once the
// launch has run; without one the restarted guest is left running.
func TestFinishVolumeFencedRelaunch_StopsTheGuestOnlyWhenAStopArrived(t *testing.T) {
	for _, stopArrived := range []bool{true, false} {
		m, _, _, _, rt := shutdownTestManager(t)
		instance := &VM{ID: "i-restarted", Status: StateRunning, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
		m.Insert(instance)
		instance.fenceRelaunching.Store(true)
		instance.fenceSettled.Store(true)
		instance.stopAfterRelaunch.Store(stopArrived)

		m.finishVolumeFencedRelaunch(instance, nil, nil)

		assert.False(t, instance.FenceRelaunching())
		assert.False(t, instance.fenceSettled.Load(), "a guest that runs again is no longer one the fence stopped")
		if stopArrived {
			assert.Contains(t, rt.targets(instance.ID), StateStopped)
		} else {
			assert.NotContains(t, rt.targets(instance.ID), StateStopping)
		}
	}
}

// A restart that the daemon stopped before its guest ran keeps the fence
// reason, so restore holds it in error rather than relaunching it unchecked.
func TestRestore_HoldsAnUnfinishedFencedRestart(t *testing.T) {
	for _, status := range []InstanceState{StatePending, StateRunning} {
		m, _, rc := classifyTestManager(t)
		instance := &VM{ID: "i-restarting", Status: status, InstanceType: "t3.micro",
			Instance: &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String(fenceStateReasonCode)}}}
		m.Replace(map[string]*VM{instance.ID: instance})

		assert.Empty(t, m.classifyRestoredInstances(), "a relaunch here would skip the dirty-marker check")
		assert.Equal(t, StateError, m.Status(instance))
		assert.True(t, VolumeFenced(instance.Instance))
		assert.Zero(t, rc.adopted["t3.micro"])
	}
}

// The launch of a fenced restart keeps the fence reason, so a state write
// during it cannot publish the guest as an ordinary one.
func TestRelaunchVolumeFenced_KeepsTheReasonWhileTheLaunchRuns(t *testing.T) {
	m, _, mounter, _, _ := shutdownTestManager(t)
	instance := fencedHere(t, m, "i-fenced")
	var during *ec2.StateReason
	mounter.onMount = func(v *VM) { during = v.Instance.StateReason }
	mounter.mountErr = errors.New("lease held by node-2")

	require.True(t, m.RelaunchVolumeFenced(instance))
	m.goroutineWg.Wait()

	require.NotNil(t, during)
	assert.Equal(t, fenceStateReasonCode, aws.StringValue(during.Code))
}

// A failed restart kills a QEMU it may have started and gives the exports up
// unsealed, so the next pass does not find the guest still running.
func TestRelaunchVolumeFenced_FailedRestartReleasesWhatItStarted(t *testing.T) {
	m, _, mounter, _, _ := shutdownTestManager(t)
	instance := fencedHere(t, m, "i-fenced")
	leftover := stubGuest(t, instance.ID)

	require.True(t, m.RelaunchVolumeFenced(instance))
	m.goroutineWg.Wait()

	assert.Eventually(t, func() bool { return hostprocess.ProcessExited(leftover.Process.Pid) }, time.Second, 10*time.Millisecond,
		"a QEMU left by the failed launch is stopped")
	mounter.mu.Lock()
	assert.Contains(t, mounter.abandoned, instance.ID, "the exports are given up without a seal")
	mounter.mu.Unlock()
	assert.True(t, m.CanRelaunchVolumeFenced(instance), "with the guest shown gone, the next pass may try again")
}

// Once a restart has claimed the guest, a detach can no longer treat it as a
// stopped, fenced guest whose disks it may pull without an unplug.
func TestDetachVolume_RefusesAGuestAFencedRestartClaimed(t *testing.T) {
	m, _, mounter, _, _ := shutdownTestManager(t)
	instance := fencedHere(t, m, "i-fenced")
	release := make(chan struct{})
	mounter.onMount = func(*VM) { <-release }

	require.True(t, m.RelaunchVolumeFenced(instance))
	_, err := m.DetachVolume(t.Context(), instance.ID, "vol-1", "/dev/sdf", false)
	close(release)
	m.goroutineWg.Wait()

	assert.ErrorIs(t, err, ErrInvalidTransition)
}

// A fenced restart whose QEMU outlived the daemon but whose exports are gone
// is reaped and held, never relaunched by restore without the marker check.
func TestRestore_ReapsAndHoldsAFencedRestartWithStaleExports(t *testing.T) {
	m, _, _ := classifyTestManager(t)
	m.deps.BackingStoreReady = func() bool { return true }
	instance := &VM{ID: "i-restarting", Status: StatePending, InstanceType: "t3.micro",
		Instance:    &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String(fenceStateReasonCode)}},
		EBSRequests: EBSRequests{Requests: []EBSRequest{{Name: "vol-1", NBDURI: "nbd+unix:///?socket=" + t.TempDir() + "/gone.sock"}}}}
	guest := stubGuest(t, instance.ID)
	m.Replace(map[string]*VM{instance.ID: instance})

	assert.Empty(t, m.classifyRestoredInstances())
	assert.Equal(t, StateError, m.Status(instance))
	assert.Eventually(t, func() bool { return hostprocess.ProcessExited(guest.Process.Pid) }, 5*time.Second, 10*time.Millisecond)
}

// A detach that comes after a restart has claimed the guest, before it moves to
// pending, refuses rather than pulling a disk the restart is about to mount.
func TestDetachVolume_RefusesWhileAFencedRestartHoldsItsClaim(t *testing.T) {
	m, _, _, _, _ := shutdownTestManager(t)
	instance := fencedHere(t, m, "i-fenced")
	instance.fenceRelaunching.Store(true)

	_, err := m.DetachVolume(t.Context(), instance.ID, "vol-1", "/dev/sdf", false)

	assert.ErrorIs(t, err, ErrInvalidTransition)
}

// startWinsAllocate is a resource controller whose charge for a fenced restart
// lands just after StartInstances moved the guest to pending.
type startWinsAllocate struct {
	*fakeResourceController

	onAllocate func()
}

func (s *startWinsAllocate) Allocate(typeName string) error {
	if s.onAllocate != nil {
		s.onAllocate()
	}
	return s.fakeResourceController.Allocate(typeName)
}

// The fence returned the guest's charge, so the restart takes it again; a
// failed launch returns it, leaving the node's count where the fence left it.
func TestRelaunchVolumeFenced_TakesTheChargeTheFenceReturned(t *testing.T) {
	m, _, mounter, _, _ := shutdownTestManager(t)
	rc := newFakeResourceController()
	m.deps.Resources = rc
	instance := fencedHere(t, m, "i-fenced")
	require.True(t, instance.chargeReturned.Load(), "a fence that proved the exit returns the charge")
	mounter.mountErr = errors.New("lease held by node-2")

	require.True(t, m.RelaunchVolumeFenced(instance))
	m.goroutineWg.Wait()

	assert.Equal(t, 1, rc.takeCount(), "the restart is counted like a start")
	assert.True(t, instance.chargeReturned.Load(), "the failed launch gives the charge back")
}

// A StartInstances that moved the guest to pending first owns it: the restart
// gives up its claim and leaves the guest pending, not back in error.
func TestRelaunchVolumeFenced_DoesNotUndoAStartThatMovedFirst(t *testing.T) {
	m, _, _, _, _ := shutdownTestManager(t)
	rc := &startWinsAllocate{fakeResourceController: newFakeResourceController()}
	m.deps.Resources = rc
	instance := fencedHere(t, m, "i-fenced")
	rc.onAllocate = func() { m.Inspect(instance, func(v *VM) { v.Status = StatePending }) }

	assert.False(t, m.RelaunchVolumeFenced(instance))

	assert.Equal(t, StatePending, m.Status(instance), "the manual start keeps the state it set")
	assert.False(t, instance.FenceRelaunching())
}

// A start refuses while a restart in place holds the guest, so the two never
// both launch it.
func TestStartCharge_RefusesWhileAFencedRestartHoldsTheGuest(t *testing.T) {
	m, _, _, _, _ := shutdownTestManager(t)
	instance := fencedHere(t, m, "i-fenced")
	instance.fenceRelaunching.Store(true)

	_, err := m.StartCharge(instance)

	assert.ErrorIs(t, err, ErrInvalidTransition)
}

// The guard decides on one reading. A guest it keeps for reconnect is never
// reaped and cold-booted when the store turns ready before restore looks again.
func TestRestore_AFencedRestartKeptByTheGuardIsNotColdBooted(t *testing.T) {
	orig := qmpSocketWaitTimeout
	qmpSocketWaitTimeout = 50 * time.Millisecond
	t.Cleanup(func() { qmpSocketWaitTimeout = orig })
	m, _, _ := classifyTestManager(t)
	readings := 0
	m.deps.BackingStoreReady = func() bool { readings++; return readings > 1 }
	instance := &VM{ID: "i-restarting", Status: StateRunning, InstanceType: "t3.micro",
		Instance:    &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String(fenceStateReasonCode)}},
		EBSRequests: EBSRequests{Requests: []EBSRequest{{Name: "vol-1", NBDURI: "nbd+unix:///?socket=" + t.TempDir() + "/gone.sock"}}}}
	guest := stubGuest(t, instance.ID)
	m.Replace(map[string]*VM{instance.ID: instance})

	assert.Empty(t, m.classifyRestoredInstances(), "a cold boot here would skip the dirty-marker check")
	assert.False(t, hostprocess.ProcessExited(guest.Process.Pid), "the guest the guard kept is not reaped")
	assert.True(t, VolumeFenced(instance.Instance), "a failed reconnect keeps the fence, so no later restore cold-boots it")
	assert.Equal(t, StateError, m.Status(instance))
}

// stubGuestInRuntimeDir is stubGuest with the PID file where QEMU writes it,
// in the guest's runtime directory.
func stubGuestInRuntimeDir(t *testing.T, id string) *exec.Cmd {
	t.Helper()
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	cmd := exec.Command("sleep", "300")
	require.NoError(t, cmd.Start())
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	dir, err := hostprocess.GuestDir(id)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, hostprocess.WritePidFileTo(dir, id, cmd.Process.Pid))
	return cmd
}

// A failed restart finds the QEMU it started through the guest's own PID file
// and stops it before it gives the exports up.
func TestRelaunchVolumeFenced_FailedRestartStopsTheQEMUInTheGuestDir(t *testing.T) {
	m, _, mounter, _, _ := shutdownTestManager(t)
	instance := fencedHere(t, m, "i-fenced")
	leftover := stubGuestInRuntimeDir(t, instance.ID)
	mounter.mountErr = errors.New("lease held by node-2")

	require.True(t, m.RelaunchVolumeFenced(instance))
	m.goroutineWg.Wait()

	assert.Eventually(t, func() bool { return hostprocess.ProcessExited(leftover.Process.Pid) }, time.Second, 10*time.Millisecond,
		"the QEMU in the guest directory is stopped")
	mounter.mu.Lock()
	assert.Contains(t, mounter.abandoned, instance.ID)
	mounter.mu.Unlock()
}

// A manual start and the restart in place take one claim: while one holds a
// volume-fenced guest, the other refuses it.
func TestStart_AndTheFencedRestartTakeOneClaim(t *testing.T) {
	t.Run("the restart holds it", func(t *testing.T) {
		m, _, _, _, _ := shutdownTestManager(t)
		instance := fencedHere(t, m, "i-fenced")
		instance.fenceRelaunching.Store(true)

		assert.ErrorIs(t, m.Start(t.Context(), instance.ID), ErrInvalidTransition)
	})
	t.Run("a manual start holds it", func(t *testing.T) {
		m, _, mounter, _, _ := shutdownTestManager(t)
		instance := fencedHere(t, m, "i-fenced")
		mounting := make(chan struct{})
		release := make(chan struct{})
		mounter.onMount = func(*VM) { close(mounting); <-release }
		mounter.mountErr = errors.New("stop here")
		done := make(chan error, 1)
		go func() { done <- m.Start(context.Background(), instance.ID) }()
		<-mounting

		assert.False(t, m.RelaunchVolumeFenced(instance), "the restart refuses a guest a manual start is launching")
		close(release)
		<-done
	})
}

// A terminate accepted while the restart mounts owns the guest: the failed
// launch neither moves it back to error nor gives its exports up.
func TestRelaunchVolumeFenced_AFailedLaunchLeavesAnAcceptedTerminate(t *testing.T) {
	m, _, mounter, _, _ := shutdownTestManager(t)
	instance := fencedHere(t, m, "i-fenced")
	mounter.onMount = func(*VM) { m.Inspect(instance, func(v *VM) { v.Status = StateShuttingDown }) }
	mounter.mountErr = errors.New("lease held by node-2")

	require.True(t, m.RelaunchVolumeFenced(instance))
	m.goroutineWg.Wait()

	assert.Equal(t, StateShuttingDown, m.Status(instance))
	assert.False(t, instance.FenceRelaunching())
	mounter.mu.Lock()
	assert.NotContains(t, mounter.abandoned, instance.ID, "the terminate does the teardown")
	mounter.mu.Unlock()
}

// A manual start of a volume-fenced guest is an ordinary launch: the fence
// reason goes before the mount, and a stop is never deferred to it as if the
// restart in place ran.
func TestStart_AManualStartOfAFencedGuestIsAnOrdinaryLaunch(t *testing.T) {
	m, _, mounter, _, _ := shutdownTestManager(t)
	instance := fencedHere(t, m, "i-fenced")
	var reason *ec2.StateReason
	relaunching := true
	mounter.onMount = func(v *VM) {
		reason = v.Instance.StateReason
		relaunching = v.FenceRelaunching()
	}
	mounter.mountErr = errors.New("stop here")

	_ = m.Start(t.Context(), instance.ID)

	assert.Nil(t, reason, "a started guest is no longer fenced, so survivor recovery covers it")
	assert.False(t, relaunching, "only the restart in place may take a deferred stop")
}
