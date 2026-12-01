package vm

//test:in-package — MarkFailed's fence handling, reconnect and the restore
// classifier are unexported manager behaviour with no exported surface.

import (
	"context"
	"os/exec"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/service/ec2"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Verifies: ADR-0003:S7. A fence means another node holds the volume, so a
// first launch that fails after it was fenced must not delete that volume.
func TestS7_MarkFailedKeepsTheVolumesOfAFencedFirstLaunch(t *testing.T) {
	m, instance, _, _, cleaner := fencedGuest(t, "vol-fencedfirst")
	m.Inspect(instance, func(v *VM) { v.FirstLaunch = true; v.Status = StatePending })

	m.FenceVolume(t.Context(), "vol-fencedfirst", "lease moved to node-b")
	waitFenceTeardown(t, m)
	require.True(t, VolumeFenced(instance.Instance))

	m.MarkFailed(context.Background(), instance, "launch failed: QMP handshake")
	m.goroutineWg.Wait()

	cleaner.mu.Lock()
	defer cleaner.mu.Unlock()
	assert.Emptyf(t, cleaner.deleteVolumes,
		"ADR-0003:S7: MarkFailed deleted the volumes of a fenced instance another node owns (shutdown.go MarkFailed: skips only shutting-down and terminated, so StateError with %s goes on to terminateCleanup)", fenceStateReasonCode)
	assert.Equal(t, StateError, m.Status(instance))
	assert.Truef(t, VolumeFenced(instance.Instance),
		"ADR-0003:S7: MarkFailed overwrote the fence reason (shutdown.go MarkFailed: replaces StateReason with Server.InternalError)")
}

// Verifies: ADR-0003:S7. A guest adopted on restore has run, so it must lose
// FirstLaunch, or a later failed relaunch terminates it and deletes its volumes.
func TestS7_ReconnectedGuestIsNoLongerAFirstLaunch(t *testing.T) {
	m := NewManager()
	m.SetDeps(Deps{NodeID: "test-node", StateStore: newFakeStateStore()})
	orig := attachQMPForReconnect
	t.Cleanup(func() { attachQMPForReconnect = orig })
	attachQMPForReconnect = func(_ *Manager, v *VM) error { fakeAttachQMP(t, v); return nil }

	instance := &VM{ID: "i-adoptedfirst", Status: StatePending, FirstLaunch: true, Instance: &ec2.Instance{}}
	m.Insert(instance)

	require.NoError(t, m.reconnectInstance(instance))
	assert.Equal(t, StateRunning, m.Status(instance))
	assert.Falsef(t, instance.FirstLaunch,
		"ADR-0003:S7: a reconnected running guest kept FirstLaunch, so the pending watchdog may later terminate it and delete its volumes (restore.go reconnectInstance: sets running without clearing FirstLaunch)")
}

// Verifies: ADR-0003:S7. Restore must never record a guest stopped while its
// QEMU still runs: a customer terminate of that "stopped" instance deletes the
// volumes under the live guest.
func TestS7_RestoreNeverRecordsAStoppedGuestWhoseQEMURuns(t *testing.T) {
	m, _, _ := classifyTestManager(t)
	orig := attachQMPForReconnect
	t.Cleanup(func() { attachQMPForReconnect = orig })
	attachQMPForReconnect = func(_ *Manager, v *VM) error { fakeAttachQMP(t, v); return nil }

	cmd := exec.Command("sleep", "300")
	require.NoError(t, cmd.Start())
	var reaped sync.WaitGroup
	reaped.Go(func() { _ = cmd.Wait() })
	t.Cleanup(func() { _ = cmd.Process.Kill(); reaped.Wait() })

	v := &VM{ID: "i-unknownalive", Status: StateRunning, InstanceType: "z99.nonexistent", Instance: &ec2.Instance{}}
	require.NoError(t, hostprocess.WritePidFile(v.ID, cmd.Process.Pid))
	m.Replace(map[string]*VM{v.ID: v})

	m.classifyRestoredInstances()

	if v.Status == StateStopped {
		assert.Falsef(t, isInstanceProcessRunning(v),
			"ADR-0003:S7: restore recorded %s stopped while its QEMU runs (restore.go classifyRestoredInstances: the unknown-type branch runs before the liveness probe)", v.ID)
	}
}
