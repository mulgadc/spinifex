package vm

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func guestPoweroffManager(t *testing.T) (*Manager, *fakeStateStore, *recordedTransitions, *[]string) {
	t.Helper()
	m, store, _, _, rt := shutdownTestManager(t)
	var (
		mu   sync.Mutex
		down []string
	)
	m.SetDeps(Deps{
		NodeID:          "test-node",
		StateStore:      store,
		VolumeMounter:   &fakeVolumeMounter{},
		InstanceCleaner: &recordingInstanceCleaner{},
		TransitionState: rt.apply,
		ShutdownSignal:  func() bool { return false },
		CrashHandler:    m.HandleCrash,
		Hooks: ManagerHooks{
			OnInstanceDown: func(id string) {
				mu.Lock()
				down = append(down, id)
				mu.Unlock()
			},
		},
	})
	return m, store, rt, &down
}

func TestQMPHeartbeatPoll_MarksGuestPoweroff(t *testing.T) {
	for name, tc := range map[string]struct {
		status  string
		running bool
		want    bool
	}{
		"guest shut down": {qmpStatusShutdown, false, true},
		"guest running":   {"running", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			qmpClient, cancel := newMockQMPClient(t, func(cmd qmp.QMPCommand) map[string]any {
				if cmd.Execute == "query-status" {
					return qmpStatusResponse(tc.status, tc.running)
				}
				return nil
			})
			defer cancel()

			m := NewManager()
			instance := &VM{ID: "i-1", Status: StateRunning, QMPClient: qmpClient}
			m.Insert(instance)

			require.True(t, m.qmpHeartbeatPoll(instance))
			assert.Equal(t, tc.want, instance.guestPoweroff.Load())
		})
	}
}

// A guest that powered itself off is a stop: stopping then stopped, released
// to the stopped bucket so StartInstances can bring it back, and never a crash.
func TestHandleQEMUExit_GuestPoweroffStopsInstance(t *testing.T) {
	m, store, rt, down := guestPoweroffManager(t)
	scheduled := countScheduledRestarts(t)

	instance := &VM{
		ID:           "i-poweroff",
		Status:       StateRunning,
		InstanceType: "t3.micro",
		Instance:     &ec2.Instance{},
	}
	instance.guestPoweroff.Store(true)
	instance.qemuPID.Store(100)
	m.Insert(instance)

	started := time.Now()
	m.HandleQEMUExit(instance, 100, nil)

	assert.Less(t, time.Since(started), qmpHeartbeatInterval,
		"the stop must not wait for the next heartbeat")
	assert.Equal(t, []InstanceState{StateStopping, StateStopped}, rt.targets(instance.ID),
		"a guest poweroff goes stopping then stopped and never through error")
	assert.Zero(t, scheduled.Load(), "a guest poweroff must not be restarted")
	assert.Equal(t, []string{instance.ID}, *down)
	stored, err := store.LoadStoppedInstance(instance.ID)
	require.NoError(t, err)
	require.NotNil(t, stored, "the instance must be startable from the stopped bucket")
	assert.Equal(t, StateStopped, stored.Status)
}

// The old process's waiter can pass its own pid check and then pause while a
// reboot starts a replacement. Its late clean exit, with the poweroff mark
// still set, must not stop or crash-handle the new launch.
func TestHandleQEMUExit_StaleExitLeavesReplacementLaunchAlone(t *testing.T) {
	for name, waitErr := range map[string]error{
		"clean exit after guest poweroff": nil,
		"crash":                           errors.New("signal: killed"),
	} {
		t.Run(name, func(t *testing.T) {
			m, _, rt, down := guestPoweroffManager(t)
			scheduled := countScheduledRestarts(t)

			instance := &VM{ID: "i-relaunched", Status: StateRunning, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
			instance.guestPoweroff.Store(true)
			instance.qemuPID.Store(200)
			m.Insert(instance)

			m.HandleQEMUExit(instance, 100, waitErr)

			assert.Empty(t, rt.targets(instance.ID), "the replacement launch must keep its state")
			assert.Equal(t, StateRunning, m.Status(instance))
			assert.Empty(t, *down)
			assert.Zero(t, scheduled.Load())
			got, ok := m.Get(instance.ID)
			require.True(t, ok)
			assert.Same(t, instance, got)
		})
	}
}

// Without the guest-poweroff mark a clean exit is not ours to call a stop.
func TestHandleQEMUExit_CleanExitWithoutMarkIsLeftToCrashRecovery(t *testing.T) {
	m, _, rt, _ := guestPoweroffManager(t)

	instance := &VM{ID: "i-clean", Status: StateRunning, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
	instance.qemuPID.Store(100)
	m.Insert(instance)

	m.HandleQEMUExit(instance, 100, nil)

	assert.Empty(t, rt.targets(instance.ID), "no stop without the mark")
	assert.Equal(t, StateRunning, m.Status(instance))
}

// A wait error is a crash even when the mark is set: the mark only vouches for
// the quit we sent, not for a process that died some other way.
func TestHandleQEMUExit_WaitErrorIsACrashEvenWithMark(t *testing.T) {
	m, _, rt, _ := guestPoweroffManager(t)
	countScheduledRestarts(t)

	instance := &VM{ID: "i-killed", Status: StateRunning, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
	instance.guestPoweroff.Store(true)
	instance.qemuPID.Store(100)
	m.Insert(instance)

	m.HandleQEMUExit(instance, 100, errors.New("signal: killed"))

	assert.Contains(t, rt.targets(instance.ID), StateError)
	assert.NotContains(t, rt.targets(instance.ID), StateStopped)
}

// One heartbeat poll is enough to see the poweroff and end QEMU, and the exit
// then stops the instance. It never goes through the failure count that
// precedes crash recovery, which takes three polls to reach. The interval is a
// constant, so "within one interval" is a single poll with no waiting.
func TestGuestPoweroff_ReachesStoppedFromOnePollWithoutCrashCounting(t *testing.T) {
	m, _, rt, _ := guestPoweroffManager(t)
	scheduled := countScheduledRestarts(t)

	qmpClient, cancel := newMockQMPClient(t, func(cmd qmp.QMPCommand) map[string]any {
		if cmd.Execute == "query-status" {
			return qmpStatusResponse(qmpStatusShutdown, false)
		}
		return nil
	})
	defer cancel()
	instance := &VM{
		ID: "i-one-poll", Status: StateRunning, InstanceType: "t3.micro",
		Instance: &ec2.Instance{}, QMPClient: qmpClient,
	}
	instance.qemuPID.Store(100)
	m.Insert(instance)

	require.True(t, m.qmpHeartbeatPoll(instance), "the poll keeps running until QEMU exits")
	m.HandleQEMUExit(instance, 100, nil)

	assert.Equal(t, []InstanceState{StateStopping, StateStopped}, rt.targets(instance.ID))
	assert.Zero(t, instance.Health.QMPConsecutiveFailures, "a powered-off guest is not a failed heartbeat")
	assert.Zero(t, scheduled.Load(), "no crash restart")
}
