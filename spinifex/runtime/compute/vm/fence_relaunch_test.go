package vm

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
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
