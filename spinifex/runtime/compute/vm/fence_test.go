package vm

//test:in-package — FenceVolume's decision is about unexported manager state
//(instance status, StateReason, the local VM map) with no exported surface.

import (
	"errors"
	"os/exec"
	"testing"
	"time"

	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vmUsingVolume builds a running instance with volumeID attached, as a guest
// that viperblockd has an export open for would look.
func vmUsingVolume(id, volumeID string) *VM {
	return &VM{
		ID:          id,
		Status:      StateRunning,
		Instance:    &ec2.Instance{},
		EBSRequests: EBSRequests{Requests: []EBSRequest{{Name: volumeID}}},
	}
}

// TestFenceVolume_StopsTheGuestUsingTheVolume is the property the fence exists
// for on this side. viperblockd has already torn the export down, so the guest
// is running against a disk that is gone and its writes can never land.
func TestFenceVolume_StopsTheGuestUsingTheVolume(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	instance := vmUsingVolume("i-fenced", "vol-fenced")
	m.Insert(instance)

	got := m.FenceVolume(t.Context(), "vol-fenced", "lease moved to node-b")
	m.goroutineWg.Wait()

	assert.Equal(t, "i-fenced", got)
	assert.Equal(t, StateError, m.Status(instance),
		"a guest whose disk was taken away is not running, whatever the record says")
}

// TestFenceVolume_RecordsWhyItStopped covers what an operator sees afterwards.
// A guest in error with no reason is indistinguishable from a crash, and the
// distinction is the whole point: another node owns this volume now.
func TestFenceVolume_RecordsWhyItStopped(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	instance := vmUsingVolume("i-fencedreason", "vol-fencedreason")
	m.Insert(instance)

	m.FenceVolume(t.Context(), "vol-fencedreason", "lease moved to node-b")
	m.goroutineWg.Wait()

	require.NotNil(t, instance.Instance.StateReason)
	assert.Equal(t, fenceStateReasonCode, *instance.Instance.StateReason.Code)
	assert.Equal(t, "lease moved to node-b", *instance.Instance.StateReason.Message)
}

// TestFenceVolume_RecordsTheNodeItRanOn keeps placement working after a fence.
// Start prefers the node that last ran the instance, so a fence that did not
// stamp LastNode would lose the only hint about where its state is.
func TestFenceVolume_RecordsTheNodeItRanOn(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	instance := vmUsingVolume("i-fencedlastnode", "vol-fencedlastnode")
	m.Insert(instance)

	m.FenceVolume(t.Context(), "vol-fencedlastnode", "lease moved")
	m.goroutineWg.Wait()

	assert.Equal(t, "node-a", instance.LastNode)
}

// TestFenceVolume_NoLocalGuestIsNotAnError covers the ordinary case. A volume
// is usually fenced after the instance using it has already gone, and there is
// nothing left here to stop.
func TestFenceVolume_NoLocalGuestIsNotAnError(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	m.Insert(vmUsingVolume("i-other", "vol-somethingelse"))

	assert.Empty(t, m.FenceVolume(t.Context(), "vol-nobodyhas", "lease moved"))
}

// TestFenceVolume_LeavesATerminalInstanceAlone stops the fence undoing a
// teardown already in flight. Driving a shutting-down instance to error would
// strand its volumes and ENIs, which is worse than the state it came from.
func TestFenceVolume_LeavesATerminalInstanceAlone(t *testing.T) {
	for _, state := range []InstanceState{StateError, StateShuttingDown, StateTerminated} {
		t.Run(string(state), func(t *testing.T) {
			m := NewManagerWithDeps(Deps{NodeID: "node-a"})
			instance := vmUsingVolume("i-fencedterminal", "vol-fencedterminal")
			instance.Status = state
			m.Insert(instance)

			got := m.FenceVolume(t.Context(), "vol-fencedterminal", "lease moved")
			m.goroutineWg.Wait()

			assert.Equal(t, "i-fencedterminal", got)
			assert.Equal(t, state, m.Status(instance), "a terminal instance must not be re-driven")
			assert.Nil(t, instance.Instance.StateReason,
				"the reason belongs to the teardown already under way, not to this fence")
		})
	}
}

// TestResumeRecoveryFailed_RefusesAFencedInstance is the relaunch a daemon
// start would otherwise perform. The fence does not seal, so the volumes are a
// state nothing has shown is mountable, and relaunching makes that permanent.
func TestResumeRecoveryFailed_RefusesAFencedInstance(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	instance := vmUsingVolume("i-fenced", "vol-fenced")
	m.Insert(instance)

	m.FenceVolume(t.Context(), "vol-fenced", "lease moved to node-b")
	m.goroutineWg.Wait()

	// Older than RestartWindow with the budget already spent, which is the state
	// a fence days in the past leaves: the window resets and reports a budget,
	// so nothing else in this path would refuse the relaunch.
	m.Inspect(instance, func(v *VM) {
		v.Health.FirstCrashTime = time.Now().Add(-10 * RestartWindow)
		v.Health.CrashCount = MaxRestartsInWindow + 1
	})

	assert.False(t, m.resumeRecoveryFailed(instance))
	assert.Equal(t, StateError, m.Status(instance),
		"a refused resume has to leave the instance where the fence left it")
}

// The refusal has to be narrower than StateError. A recovery that failed for its
// own reasons is what the restart budget exists for, and reading every error as
// a fence would make StateError permanent for all of them.
func TestResumeRecoveryFailed_StillRetriesAnErrorThatIsNotAFence(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	instance := vmUsingVolume("i-failed", "vol-failed")
	instance.Status = StateError
	instance.Instance.StateReason = &ec2.StateReason{Code: aws.String("Server.RecoveryFailed")}
	m.Insert(instance)

	assert.True(t, m.resumeRecoveryFailed(instance))
	assert.Equal(t, StatePending, m.Status(instance))
}

// TestInstanceUsingVolume_MatchesOnAnyAttachedVolume covers the lookup. A guest
// is fenced for its data disk as readily as its root, so a match on any
// attached volume has to count.
func TestInstanceUsingVolume_MatchesOnAnyAttachedVolume(t *testing.T) {
	m := NewManagerWithDeps(Deps{})
	instance := &VM{
		ID:     "i-multi",
		Status: StateRunning,
		EBSRequests: EBSRequests{Requests: []EBSRequest{
			{Name: "vol-root"}, {Name: "vol-data"},
		}},
	}
	m.Insert(instance)

	assert.Equal(t, instance, m.instanceUsingVolume("vol-data"))
	assert.Equal(t, instance, m.instanceUsingVolume("vol-root"))
	assert.Nil(t, m.instanceUsingVolume("vol-absent"))
}

// A guest the isolation fence stopped is left for the rejoin reconcile: a
// restore that relaunched it could run it beside the survivor that now holds it.
func TestRestore_HoldsAnIsolationFencedInstance(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	instance := vmUsingVolume("i-lb", "vol-unused")
	instance.EBSRequests.Requests = nil
	instance.Status = StateRunning
	m.Insert(instance)
	guest := stubGuest(t, "i-lb")

	require.Equal(t, "i-lb", m.FenceIsolated(t.Context(), instance, "cut off"))
	require.True(t, hostprocess.ProcessExited(guest.Process.Pid), "the fence kills before it returns")
	m.goroutineWg.Wait()
	require.Equal(t, StateError, m.Status(instance))
	require.True(t, IsolationFenced(instance.Instance))

	assert.Empty(t, m.classifyRestoredInstances())
	assert.Equal(t, StateError, m.Status(instance))
}

// A state write between the fence's mark and its transition saves the marker
// beside StateRunning. A restart must still leave the guest for the reconcile.
func TestRestore_HoldsAnIsolationFencedInstanceSavedAsRunning(t *testing.T) {
	m, _, rc := classifyTestManager(t)
	instance := &VM{ID: "i-lb", Status: StateRunning, InstanceType: "t3.micro", Instance: &ec2.Instance{
		StateReason: &ec2.StateReason{Code: aws.String(isolationFenceStateReasonCode)},
	}}
	m.Replace(map[string]*VM{instance.ID: instance})

	assert.Empty(t, m.classifyRestoredInstances(), "a relaunch could run it beside the survivor that holds it")
	assert.Equal(t, StateError, m.Status(instance), "the rejoin reconcile restarts only a guest in error")
	assert.Equal(t, 1, rc.adopted["t3.micro"], "the restart or teardown that follows releases its slot")
}

// A restart after the marker was saved but before the fence removed the taps
// must remove them, or the old binding blocks the replacement on a survivor.
func TestRestore_RemovesTheVPCTapsOfAnIsolationFencedInstance(t *testing.T) {
	m, _, _ := classifyTestManager(t)
	plumber := &fakeNetworkPlumber{}
	m.deps.NetworkPlumber = plumber
	instance := &VM{ID: "i-lb", Status: StateRunning, InstanceType: "t3.micro", ENIId: "eni-lb",
		ExtraENIs: []ExtraENI{{ENIID: "eni-lb-2"}},
		Instance:  &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String(isolationFenceStateReasonCode)}}}
	m.Replace(map[string]*VM{instance.ID: instance})

	assert.Empty(t, m.classifyRestoredInstances())
	assert.ElementsMatch(t, []string{TapDeviceName("eni-lb"), TapDeviceName("eni-lb-2")}, plumber.cleanupCalls)
	assert.Equal(t, []string{"eni-lb"}, plumber.imdsDetachCalls)
}

// The rejoin restart clears the reason only for a guest the isolation fence
// stopped, so it cannot restart a volume fence or an ordinary failure.
func TestRelaunchIsolationFenced_OnlyForAnIsolationFence(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	volumeFenced := vmUsingVolume("i-vol", "vol-1")
	m.Insert(volumeFenced)
	m.FenceVolume(t.Context(), "vol-1", "lease moved")
	m.goroutineWg.Wait()

	assert.False(t, m.RelaunchIsolationFenced(volumeFenced))
	assert.True(t, VolumeFenced(volumeFenced.Instance), "a volume fence stays for the operator")
}

// The teardown claim takes only a settled copy that is still the manager's
// entry, and it changes no state the journal records.
func TestClaimSuperseded(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	running := &VM{ID: "i-run", Status: StateRunning}
	booting := &VM{ID: "i-boot", Status: StatePending}
	replaced := &VM{ID: "i-new", Status: StateRunning}
	for _, v := range []*VM{running, booting, replaced} {
		m.Insert(v)
	}

	assert.True(t, m.ClaimSuperseded(running))
	assert.Equal(t, StateRunning, m.Status(running), "the claim is not a persisted state")
	assert.False(t, m.ClaimSuperseded(running), "a claimed copy is not claimed twice")
	assert.False(t, m.ClaimSuperseded(booting), "a launch in flight is left alone")
	assert.False(t, m.ClaimSuperseded(&VM{ID: "i-new", Status: StateRunning}),
		"a stale pointer must not claim the replacement")
	assert.Equal(t, StateRunning, m.Status(replaced))
}

// Restore folds the cluster's copy over the journal, but the cluster could not
// hear about an isolation fence, so the local marker wins.
func TestAdoptClusterState_KeepsAnIsolationFence(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	fenced := &VM{ID: "i-lb", Status: StateError, Instance: &ec2.Instance{
		StateReason: &ec2.StateReason{Code: aws.String(isolationFenceStateReasonCode)}}}
	plain := &VM{ID: "i-web", Status: StateError}
	m.Insert(fenced)
	m.Insert(plain)

	m.AdoptClusterState(map[string]*VM{
		"i-lb":  {ID: "i-lb", Status: StateRunning},
		"i-web": {ID: "i-web", Status: StateRunning},
	})

	got, _ := m.Get("i-lb")
	assert.Same(t, fenced, got)
	web, _ := m.Get("i-web")
	assert.Equal(t, StateRunning, web.Status, "an entry without the fence still takes the cluster's copy")
}

// A crash restart refuses a copy the rejoin teardown has claimed.
func TestRestartCrashedInstance_RefusesAClaimedCopy(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	failed := &VM{ID: "i-err", Status: StateError}
	m.Insert(failed)
	require.True(t, m.ClaimSuperseded(failed))

	failed.chargeReturned.Store(true) // a crash returned its charge
	m.RestartCrashedInstance(failed)

	assert.Equal(t, StateError, m.Status(failed))
	assert.Zero(t, failed.Health.RestartCount, "a refused restart spends nothing")
}

// A guest the fence cannot show stopped keeps running state and no reason, so
// the next check tries again rather than treating it as fenced.
func TestFenceIsolated_UnprovableStopIsRetried(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	instance := vmUsingVolume("i-lb", "vol-unused")
	instance.EBSRequests.Requests = nil
	instance.Status = StateRunning
	m.Insert(instance)

	assert.Empty(t, m.FenceIsolated(t.Context(), instance, "cut off"))
	assert.Equal(t, StateRunning, m.Status(instance))
	assert.False(t, IsolationFenced(instance.Instance))
}

// A copy given up because another node holds the instance must stop answering
// its per-instance command topic, or lifecycle calls keep reaching this node.
func TestForgetSuperseded_ReleasesTheInstanceTopics(t *testing.T) {
	var down []string
	m := NewManagerWithDeps(Deps{NodeID: "node-a", Hooks: ManagerHooks{
		OnInstanceDown: func(id string) { down = append(down, id) },
	}})
	instance := &VM{ID: "i-moved", Status: StateError}
	m.Insert(instance)

	m.ForgetSuperseded(instance)

	assert.Equal(t, []string{"i-moved"}, down)
}

// A restart that fails keeps the isolation reason, so the next reconcile pass
// finds the guest and tries again.
func TestRelaunchIsolationFenced_FailedLaunchKeepsTheReason(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	instance := vmUsingVolume("i-lb", "vol-unused")
	instance.EBSRequests.Requests = nil
	instance.Status = StateRunning
	m.Insert(instance)
	stubGuest(t, "i-lb")
	require.Equal(t, "i-lb", m.FenceIsolated(t.Context(), instance, "cut off"))
	m.goroutineWg.Wait()
	require.True(t, IsolationFenced(instance.Instance))

	live := exec.Command("sleep", "300")
	require.NoError(t, live.Start())
	t.Cleanup(func() { _ = live.Process.Kill(); _ = live.Wait() })
	require.NoError(t, hostprocess.WritePidFile("i-lb", live.Process.Pid))

	require.True(t, m.RelaunchIsolationFenced(instance))
	m.goroutineWg.Wait()

	assert.Equal(t, StateError, m.Status(instance))
	assert.True(t, IsolationFenced(instance.Instance), "the next pass needs the reason")
}

// The VPC taps go before the state write, which can wait on a cluster this
// node cannot reach, so the old host stops claiming the OVN port first.
func TestFenceIsolated_RemovesVPCTapsBeforeTheStateWrite(t *testing.T) {
	plumber := &fakeNetworkPlumber{}
	tapsAtWrite := -1
	m := NewManagerWithDeps(Deps{NodeID: "node-a", NetworkPlumber: plumber,
		TransitionState: func(v *VM, s InstanceState) error {
			if s == StateError {
				plumber.mu.Lock()
				tapsAtWrite = len(plumber.cleanupCalls)
				plumber.mu.Unlock()
			}
			v.Status = s
			return nil
		}})
	instance := vmUsingVolume("i-lb", "vol-unused")
	instance.EBSRequests.Requests = nil
	instance.Status = StateRunning
	instance.ENIId = "eni-lb"
	m.Insert(instance)
	stubGuest(t, "i-lb")

	require.Equal(t, "i-lb", m.FenceIsolated(t.Context(), instance, "cut off"))
	m.goroutineWg.Wait()

	assert.Equal(t, 1, tapsAtWrite, "the tap must be gone when the state write starts")
	assert.Equal(t, StateError, m.Status(instance))
}

// An ordinary start must not relaunch a guest the isolation fence stopped:
// only the rejoin reconcile knows whether the record still assigns it here.
func TestStart_RefusesAnIsolationFencedInstance(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	instance := vmUsingVolume("i-lb", "vol-unused")
	instance.EBSRequests.Requests = nil
	instance.Status = StateRunning
	m.Insert(instance)
	stubGuest(t, "i-lb")
	require.Equal(t, "i-lb", m.FenceIsolated(t.Context(), instance, "cut off"))
	m.goroutineWg.Wait()

	err := m.Start(t.Context(), "i-lb")

	require.ErrorIs(t, err, ErrInvalidTransition)
	assert.Equal(t, StateError, m.Status(instance))
	assert.True(t, IsolationFenced(instance.Instance))
}

// A pending transition whose journal write fails leaves the guest in error
// with its reason, so the next reconcile pass still finds it.
func TestRelaunchIsolationFenced_FailedPendingWriteKeepsTheGuestEligible(t *testing.T) {
	failPending := false
	m := NewManagerWithDeps(Deps{NodeID: "node-a",
		TransitionState: func(v *VM, s InstanceState) error {
			v.Status = s
			if s == StatePending && failPending {
				return errors.New("journal write failed")
			}
			return nil
		}})
	instance := vmUsingVolume("i-lb", "vol-unused")
	instance.EBSRequests.Requests = nil
	instance.Status = StateRunning
	m.Insert(instance)
	stubGuest(t, "i-lb")
	require.Equal(t, "i-lb", m.FenceIsolated(t.Context(), instance, "cut off"))
	m.goroutineWg.Wait()
	failPending = true

	assert.False(t, m.RelaunchIsolationFenced(instance))

	assert.Equal(t, StateError, m.Status(instance))
	assert.True(t, IsolationFenced(instance.Instance))
}
