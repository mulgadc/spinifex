package vm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withNBDRequests returns a VM whose EBSRequests slice carries the given
// URIs in the order supplied. Each request is named "vol-<i>" so test
// failures can identify which entry tripped a probe.
func withNBDRequests(id string, status InstanceState, uris ...string) *VM {
	v := &VM{ID: id, Status: status}
	v.EBSRequests.Requests = make([]EBSRequest, len(uris))
	for i, uri := range uris {
		v.EBSRequests.Requests[i].Name = "vol-" + string(rune('a'+i))
		v.EBSRequests.Requests[i].NBDURI = uri
	}
	return v
}

func TestAreVolumeSocketsValid(t *testing.T) {
	live := filepath.Join(t.TempDir(), "live.sock")
	ln, err := net.Listen("unix", live)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	missing := filepath.Join(t.TempDir(), "missing.sock")

	tests := []struct {
		name string
		vm   *VM
		want bool
		why  string
	}{
		{"NoRequests", &VM{ID: "i-empty"}, true,
			"a VM with zero NBD requests has nothing to probe and must report valid"},
		{"EmptyURI", withNBDRequests("i-empty-uri", StateRunning, ""), true,
			"empty NBDURI is skipped (volume not yet mounted), not probed"},
		{"TCPURI", withNBDRequests("i-tcp", StateRunning, "nbd://10.0.0.1:10809"), true,
			"TCP NBD URI is treated as valid — recovery path can't probe a remote viperblockd"},
		{"UnparseableURI", withNBDRequests("i-junk", StateRunning, "not-an-nbd-uri"), true,
			"unparseable URI must not block reconnect — fall through to the launch path's stricter check"},
		{"UnixSocketMissing", withNBDRequests("i-no-sock", StateRunning, "nbd:unix:"+missing), false,
			"a unix NBD socket that does not accept connections is the orphan-QEMU signal"},
		{"UnixSocketLive", withNBDRequests("i-live", StateRunning, "nbd:unix:"+live), true,
			"a live unix listener at the configured path means viperblock survived the daemon restart"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, AreVolumeSocketsValid(tt.vm), tt.why)
		})
	}
}

func TestAreVolumeSocketsValid_OneOfManyMissing(t *testing.T) {
	live := filepath.Join(t.TempDir(), "live.sock")
	dead := filepath.Join(t.TempDir(), "dead.sock")
	ln, err := net.Listen("unix", live)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	v := withNBDRequests("i-mixed", StateRunning, "nbd:unix:"+live, "nbd:unix:"+dead)
	assert.False(t, AreVolumeSocketsValid(v),
		"a single dead socket is enough to invalidate the whole instance")
}

// TestAreVolumeSocketsValid_BlockDevice checks a block export is judged by its
// device node's presence, with no NBD probe.
func TestAreVolumeSocketsValid_BlockDevice(t *testing.T) {
	present := filepath.Join(t.TempDir(), "dev-present")
	require.NoError(t, os.WriteFile(present, nil, 0o600))
	missing := filepath.Join(t.TempDir(), "dev-missing")

	blockVM := func(path string) *VM {
		v := &VM{ID: "i-blk", Status: StateRunning}
		v.EBSRequests.Requests = []EBSRequest{{Name: "vol-blk", BlockDevice: path, BlockSizeBytes: 1 << 20}}
		return v
	}
	assert.True(t, AreVolumeSocketsValid(blockVM(present)), "a present block device is valid")
	assert.False(t, AreVolumeSocketsValid(blockVM(missing)), "a vanished block device is the orphan-QEMU signal")
}

// classifyTestManager wires a manager with an in-memory StateStore plus
// the InstanceTypes resolver and Resources controller that
// classifyRestoredInstances consults. Returns the manager and the
// fakes for assertion.
func classifyTestManager(t *testing.T) (*Manager, *fakeStateStore, *fakeResourceController) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	store := newFakeStateStore()
	rc := newFakeResourceController()
	m := NewManager()
	m.SetDeps(Deps{
		NodeID:        "test-node",
		StateStore:    store,
		Resources:     rc,
		InstanceTypes: fakeInstanceTypeResolver{"t3.micro": {VCPUs: 1, MemoryMiB: 1024, Architecture: "x86_64"}},
	})
	return m, store, rc
}

// backingStoreReady gates the restore-path kill: an unreachable NBD socket is
// only reaped as an orphan when the store is confirmed up. A nil probe keeps
// today's behaviour so existing classifier tests and storage-unwired nodes are
// unaffected.
func TestManager_backingStoreReady(t *testing.T) {
	m := NewManager()
	assert.True(t, m.backingStoreReady(),
		"a nil probe must default to ready so a missing wiring never blocks recovery")

	m.SetDeps(Deps{BackingStoreReady: func() bool { return false }})
	assert.False(t, m.backingStoreReady(),
		"a store reporting not-ready must gate the kill so a transient gap cannot force-kill a live VM")

	m.SetDeps(Deps{BackingStoreReady: func() bool { return true }})
	assert.True(t, m.backingStoreReady(),
		"a ready store must let genuine orphan reaping proceed")
}

func TestClassifyRestoredInstances_TerminatedMigrates(t *testing.T) {
	m, store, _ := classifyTestManager(t)
	v := &VM{ID: "i-term", Status: StateTerminated, InstanceType: "t3.micro"}
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	assert.Empty(t, toLaunch, "terminated must not be queued for relaunch")
	assert.NotNil(t, store.terminated[v.ID], "terminated must be migrated to the shared bucket")
	_, stillLocal := m.Get(v.ID)
	assert.False(t, stillLocal, "terminated must be removed from the local map")
}

// TestClassifyRestoredInstances_StoppedMigrates covers the operator-stopped
// case: DesiredStopped is the signal stamped only by the
// operator StopInstances path, so classify must honour it and never relaunch.
func TestClassifyRestoredInstances_StoppedMigrates(t *testing.T) {
	m, store, _ := classifyTestManager(t)
	v := &VM{
		ID:           "i-stopped",
		Status:       StateStopped,
		InstanceType: "t3.micro",
		DesiredState: DesiredStopped,
	}
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	assert.Empty(t, toLaunch, "operator-stopped must not be queued for relaunch")
	assert.NotNil(t, store.stopped[v.ID], "stopped must be migrated to the shared bucket")
	_, stillLocal := m.Get(v.ID)
	assert.False(t, stillLocal, "stopped must be removed from the local map after migration")
}

// TestClassifyRestoredInstances_DrainStoppedRelaunches covers the
// coordinated-shutdown DRAIN case: a VM left StateStopped with no operator
// stop intent (DesiredState zero value) must be queued for relaunch,
// not migrated to the stopped bucket, exactly like a running instance whose
// QEMU exited.
func TestClassifyRestoredInstances_DrainStoppedRelaunches(t *testing.T) {
	m, store, rc := classifyTestManager(t)
	v := &VM{
		ID:           "i-drain-stopped",
		Status:       StateStopped,
		InstanceType: "t3.micro",
		DesiredState: DesiredRunning,
		Instance:     &ec2.Instance{},
	}
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	require.Len(t, toLaunch, 1)
	assert.Same(t, v, toLaunch[0])
	assert.Equal(t, StatePending, v.Status,
		"drain-stopped (no operator StopInstance) must reset to Pending so the relaunch path accepts it")
	require.NotNil(t, v.Instance.LaunchTime, "LaunchTime must be reset for the pending watchdog")
	assert.Nil(t, store.stopped[v.ID], "drain-stopped instance must not be migrated to the stopped bucket")
	assert.Equal(t, 1, rc.allocateCount("t3.micro"),
		"resources must be re-allocated before queuing for relaunch")
	assert.Zero(t, rc.adoptedCount("t3.micro"),
		"a relaunch opens a new export, so it is admitted like a launch, not adopted")
	bound, _ := rc.exportCalls()
	assert.Equal(t, []string{v.ID}, bound, "the relaunch's charge is bound to it once, before any retry")
}

// A terminate acknowledged before the restart is finalized whatever the node's capacity:
// on a full node its QEMU-less record must not be refused and moved to the stopped store.
func TestClassifyRestoredInstances_ShuttingDownIsNeverRefused(t *testing.T) {
	m, store, rc := classifyTestManager(t)
	rc.allocateErr = errors.New("InsufficientInstanceCapacity")
	v := &VM{ID: "i-shutdown-full", Status: StateShuttingDown, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
	m.Replace(map[string]*VM{v.ID: v})

	m.classifyRestoredInstances()

	assert.Equal(t, StateTerminated, v.Status, "the acknowledged terminate finishes")
	assert.NotNil(t, store.terminated[v.ID])
	assert.Nil(t, store.stopped[v.ID], "it is never moved to the stopped store for capacity")
}

// A guest whose QEMU survived the restart already holds its export: it is adopted,
// so a node at its viperblock limit never refuses a guest it is serving.
func TestClassifyRestoredInstances_SurvivingQEMUIsAdopted(t *testing.T) {
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	m, _, rc := classifyTestManager(t)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	orig := attachQMPForReconnect
	t.Cleanup(func() { attachQMPForReconnect = orig })
	var attached []string
	attachQMPForReconnect = func(_ *Manager, v *VM) error {
		attached = append(attached, v.ID)
		fakeAttachQMP(t, v)
		return nil
	}
	v := &VM{ID: "i-survived", Status: StateRunning, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
	require.NoError(t, hostprocess.WritePidFile(v.ID, spawnLiveChild(t)))
	m.Replace(map[string]*VM{v.ID: v})

	m.classifyRestoredInstances()

	assert.Equal(t, 1, rc.adoptedCount("t3.micro"), "a surviving guest must be adopted")
	assert.Equal(t, []string{v.ID}, attached, "an adopted guest must be reconnected once")
	assert.Equal(t, StateRunning, m.Status(v), "an adopted guest must stay running, not be marked recovery-failed")
	bound, _ := rc.exportCalls()
	assert.Empty(t, bound, "an adopted export is open, so it has no pending charge to bind")
	assert.FileExists(t, filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), v.ID+".pid"),
		"a guest started before the per-guest layout keeps its flat pidfile while it runs")
}

// TestClassifyRestoredInstances_UnschedulableInstanceNotRelaunched covers the
// markUnschedulable guard: an instance demoted for insufficient
// capacity/unknown type has StopInstance stamped true so the new
// drain-relaunch branch does not mistake it for a drained instance and
// wrongly resume it on a later restore.
func TestClassifyRestoredInstances_UnschedulableInstanceNotRelaunched(t *testing.T) {
	m, store, _ := classifyTestManager(t)
	v := &VM{
		ID:           "i-unschedulable",
		InstanceType: "t3.micro",
		Instance:     &ec2.Instance{},
	}
	markUnschedulable(v, "insufficient resources")
	require.Equal(t, DesiredStopped, v.DesiredState,
		"markUnschedulable must stamp DesiredStopped so a later restore does not resume it")
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	assert.Empty(t, toLaunch, "an unschedulable instance must not be relaunched by the drain-stopped path")
	assert.NotNil(t, store.stopped[v.ID], "must stay migrated to the stopped bucket, not relaunch")
}

func TestClassifyRestoredInstances_UnknownTypeMarkedUnschedulable(t *testing.T) {
	m, store, _ := classifyTestManager(t)
	v := &VM{
		ID:           "i-unknown",
		Status:       StateRunning,
		InstanceType: "z99.nonexistent",
		Instance:     &ec2.Instance{},
	}
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	assert.Empty(t, toLaunch, "unschedulable type must not relaunch on this node")
	assert.Equal(t, StateStopped, v.Status)
	assert.NotNil(t, store.stopped[v.ID])
	require.NotNil(t, v.Instance.StateReason)
	assert.Equal(t, "Server.InsufficientInstanceCapacity", *v.Instance.StateReason.Code)
}

func TestClassifyRestoredInstances_StoppingFinalizesToStopped(t *testing.T) {
	m, store, _ := classifyTestManager(t)
	v := &VM{ID: "i-stopping", Status: StateStopping, InstanceType: "t3.micro", DesiredState: DesiredStopped}
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	assert.Empty(t, toLaunch)
	assert.Equal(t, StateStopped, v.Status, "Stopping → Stopped finalisation when QEMU is gone")
	assert.NotNil(t, store.stopped[v.ID])
}

// A drain stop cut short by the daemon restart leaves the instance Stopping with
// no stop asked for. It must relaunch, never land in the customer-stopped bucket.
func TestClassifyRestoredInstances_DrainStoppingRelaunches(t *testing.T) {
	m, store, rc := classifyTestManager(t)
	v := &VM{ID: "i-drain-stopping", Status: StateStopping, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	require.Len(t, toLaunch, 1)
	assert.Same(t, v, toLaunch[0])
	assert.Equal(t, StatePending, v.Status)
	assert.Nil(t, store.stopped[v.ID], "a drain stop must not be filed as a customer stop")
	assert.Equal(t, 1, rc.allocateCount("t3.micro"), "a relaunch is admitted like a launch")
	bound, _ := rc.exportCalls()
	assert.Equal(t, []string{v.ID}, bound)
}

// A guest whose drain stop was still running at the restart may be powering off,
// so it is not adopted: its QEMU is ended and the instance relaunched.
func TestClassifyRestoredInstances_DrainStoppingWithLiveQEMURelaunches(t *testing.T) {
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	m, store, rc := classifyTestManager(t)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	v := &VM{ID: "i-drain-stopping-live", Status: StateStopping, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
	pid := spawnLiveChild(t)
	require.NoError(t, hostprocess.WritePidFile(v.ID, pid))
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	require.Len(t, toLaunch, 1)
	assert.Equal(t, StatePending, v.Status)
	assert.True(t, hostprocess.ProcessExited(pid), "the half-stopped QEMU must be ended before the relaunch")
	assert.Nil(t, store.stopped[v.ID])
	assert.Zero(t, rc.adoptedCount("t3.micro"), "a relaunch is never adopted")
}

// A drain relaunch the node cannot admit keeps its drain intent: it is parked
// recovery-failed, never filed as a customer stop, and a later restore with room
// relaunches it.
func TestClassifyRestoredInstances_DrainAdmissionFailureKeepsRelaunchIntent(t *testing.T) {
	tests := []struct {
		name   string
		status InstanceState
		live   bool
	}{
		{"StoppedNoIntent", StateStopped, false},
		{"StoppingNoIntent", StateStopping, false},
		{"StoppingLiveQEMU", StateStopping, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
			m, store, rc := classifyTestManager(t)
			var recovering []string
			m.deps.Hooks.OnInstanceRecovering = func(v *VM) { recovering = append(recovering, v.ID) }
			rc.allocateErr = errors.New("no capacity")
			v := &VM{ID: "i-drain-full", Status: tt.status, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
			pid := 0
			if tt.live {
				pid = spawnLiveChild(t)
				require.NoError(t, hostprocess.WritePidFile(v.ID, pid))
			}
			m.Replace(map[string]*VM{v.ID: v})

			assert.Empty(t, m.classifyRestoredInstances())
			if tt.live {
				assert.True(t, hostprocess.ProcessExited(pid), "a half-stopped guest is never left to be adopted")
			}
			assert.Equal(t, StateError, v.Status)
			assert.NotEqual(t, DesiredStopped, v.DesiredState, "a refused drain relaunch must not become a customer stop")
			assert.Nil(t, store.stopped[v.ID], "a refused drain relaunch must not be filed in the stopped bucket")
			assert.Equal(t, []string{v.ID}, recovering, "the command topic is bound so an operator can act")
			require.NotNil(t, v.Instance.StateReason)
			assert.Equal(t, "Server.InsufficientInstanceCapacity", *v.Instance.StateReason.Code)

			rc.allocateErr = nil
			toLaunch := m.classifyRestoredInstances()

			require.Len(t, toLaunch, 1, "a later restore with room relaunches the drained instance")
			assert.Equal(t, StatePending, v.Status)
			assert.Equal(t, 1, rc.allocateCount("t3.micro"))
		})
	}
}

// Capacity refusals never spend restart budget, so a drained instance refused on
// more restores than the budget allows still relaunches once capacity returns.
func TestClassifyRestoredInstances_DrainAdmissionFailureKeepsBudget(t *testing.T) {
	m, store, rc := classifyTestManager(t)
	rc.allocateErr = errors.New("no capacity")
	v := &VM{ID: "i-drain-waits", Status: StateStopping, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
	m.Replace(map[string]*VM{v.ID: v})

	for range MaxRestartsInWindow + 2 {
		assert.Empty(t, m.classifyRestoredInstances())
		assert.Equal(t, StateError, v.Status)
	}
	assert.Zero(t, v.Health.CrashCount, "a capacity refusal is not a crash")
	assert.Nil(t, store.stopped[v.ID])

	rc.allocateErr = nil
	require.Len(t, m.classifyRestoredInstances(), 1, "capacity that returns relaunches the drained instance")
	assert.Equal(t, StatePending, v.Status)
}

func TestClassifyRestoredInstances_ShuttingDownFinalizesToTerminated(t *testing.T) {
	m, store, _ := classifyTestManager(t)
	v := &VM{ID: "i-shutdown", Status: StateShuttingDown, InstanceType: "t3.micro"}
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	assert.Empty(t, toLaunch)
	assert.Equal(t, StateTerminated, v.Status, "ShuttingDown → Terminated finalisation when QEMU is gone")
	assert.NotNil(t, store.terminated[v.ID])
}

// spawnLiveChild starts a real child process and returns its PID, so a test can
// exercise the live-QEMU branch. killOrphanedQEMU SIGKILLs whatever PID it finds,
// so this must be a process the test owns and never the test process itself.
func spawnLiveChild(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "300")
	require.NoError(t, cmd.Start())
	// Reap in the background. A killed child of this process would otherwise
	// linger as a zombie, which still answers signal(0), so the production
	// exit-wait would never observe it dying. Real QEMU is reparented to init.
	reaped := make(chan struct{})
	go func() { _, _ = cmd.Process.Wait(); close(reaped) }()
	t.Cleanup(func() {
		select {
		case <-reaped:
		default:
			_ = cmd.Process.Kill()
			<-reaped
		}
	})
	return cmd.Process.Pid
}

// A terminate acknowledged before a daemon restart must survive the restart. The
// guest can outlive the daemon when it refuses to power down, and reconnecting to
// it silently discarded the terminate and re-advertised the instance as running.
func TestClassifyRestoredInstances_ShuttingDownWithLiveQEMUTerminates(t *testing.T) {
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	m, store, _ := classifyTestManager(t)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	v := &VM{ID: "i-shutdown-live", Status: StateShuttingDown, InstanceType: "t3.micro"}
	require.NoError(t, hostprocess.WritePidFile(v.ID, spawnLiveChild(t)))
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	assert.Empty(t, toLaunch, "a terminating instance must never be queued for relaunch")
	assert.Equal(t, StateTerminated, v.Status,
		"a surviving QEMU must not outrank an acknowledged terminate")
	assert.NotNil(t, store.terminated[v.ID])
}

// The stop half of the same invariant: a stop already acknowledged must finalise
// to Stopped rather than reconnect, so a guest that ignored the power button does
// not come back running.
func TestClassifyRestoredInstances_StoppingWithLiveQEMUStops(t *testing.T) {
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	m, store, _ := classifyTestManager(t)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	v := &VM{ID: "i-stopping-live", Status: StateStopping, InstanceType: "t3.micro", DesiredState: DesiredStopped}
	require.NoError(t, hostprocess.WritePidFile(v.ID, spawnLiveChild(t)))
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	assert.Empty(t, toLaunch)
	assert.Equal(t, StateStopped, v.Status,
		"a surviving QEMU must not outrank an acknowledged stop")
	assert.NotNil(t, store.stopped[v.ID])
}

// The orphan check reads the backing store alone: a socket that fails while the
// provider is down stays failed once it returns, so a stale export under a ready
// store is still reaped and relaunched with the local provider not answering.
func TestClassifyRestoredInstances_StaleSocketsKilledWhileProviderDown(t *testing.T) {
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	m, _, rc := classifyTestManager(t)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	m.deps.BackingStoreReady = func() bool { return true }
	m.deps.EBSProviderReady = func() bool { return false }

	dead := filepath.Join(t.TempDir(), "dead.sock")
	v := withNBDRequests("i-orphan", StateRunning, "nbd:unix:"+dead)
	v.InstanceType = "t3.micro"
	v.Instance = &ec2.Instance{}
	require.NoError(t, hostprocess.WritePidFile(v.ID, spawnLiveChild(t)))
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	require.Len(t, toLaunch, 1, "a stale export under a ready store is an orphan, provider or not")
	assert.Same(t, v, toLaunch[0])
	assert.False(t, isInstanceProcessRunning(v), "the orphaned QEMU must be killed before its relaunch")
	assert.Zero(t, rc.adoptedCount("t3.micro"),
		"a live QEMU that is killed and relaunched opens a new export, so it is admitted, not adopted")
}

// A stale export under a ready store is reaped before admission: when the node then
// refuses the relaunch, the instance is published stopped with no QEMU left running.
func TestClassifyRestoredInstances_RefusedOrphanIsKilledBeforeStopped(t *testing.T) {
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	m, store, rc := classifyTestManager(t)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	m.deps.BackingStoreReady = func() bool { return true }
	rc.allocateErr = errors.New("InsufficientInstanceCapacity")

	dead := filepath.Join(t.TempDir(), "dead.sock")
	v := withNBDRequests("i-refused", StateRunning, "nbd:unix:"+dead)
	v.InstanceType = "t3.micro"
	v.Instance = &ec2.Instance{}
	require.NoError(t, hostprocess.WritePidFile(v.ID, spawnLiveChild(t)))
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	assert.Empty(t, toLaunch, "a refused relaunch is not queued")
	assert.NotNil(t, store.stopped[v.ID], "it is published stopped")
	assert.False(t, isInstanceProcessRunning(v), "and its orphaned QEMU was killed first")
}

// Belt and braces for the same invariant at its last enforcement point: even if a
// future caller reaches reconnectInstance with a transitional instance, it must
// refuse rather than promote it to Running.
func TestReconnectInstance_RefusesTransitionalState(t *testing.T) {
	m, _, _ := classifyTestManager(t)

	// Succeed at every step a reconnect would otherwise fail on, so the refusal
	// under test is the guard itself and not a missing QMP socket.
	orig := attachQMPForReconnect
	t.Cleanup(func() { attachQMPForReconnect = orig })
	attachQMPForReconnect = func(_ *Manager, v *VM) error { fakeAttachQMP(t, v); return nil }

	for _, status := range []InstanceState{StateStopping, StateShuttingDown} {
		v := &VM{ID: "i-" + string(status), Status: status, InstanceType: "t3.micro"}
		err := m.reconnectInstance(v)
		require.Errorf(t, err, "reconnect must refuse an instance in %s", status)
		assert.Equal(t, status, v.Status, "a refused reconnect must not change the status")
	}
}

// TestClassifyRestoredInstances_RunningWithDeadPidQueuedForRelaunch
// covers the no-PID-file path: Status was Running at shutdown but no
// QEMU process is alive. classify must reset Status to Pending and
// queue the instance for relaunch.
//
// Live-PID coverage (reconnect success/failure) is intentionally not
// driven from a vm-package unit test — the SIGKILL path inside
// killOrphanedQEMU and the long blocking PID-file polls in
// MarkFailed's goroutine make process-spawn fakes too risky for a
// hermetic test. The reconnect-failure regression is covered
// separately by a daemon-side test against a real QEMU.
func TestClassifyRestoredInstances_RunningWithDeadPidQueuedForRelaunch(t *testing.T) {
	m, _, rc := classifyTestManager(t)
	v := &VM{
		ID:           "i-running-dead",
		Status:       StateRunning,
		InstanceType: "t3.micro",
		Instance:     &ec2.Instance{},
	}
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	require.Len(t, toLaunch, 1)
	assert.Same(t, v, toLaunch[0])
	assert.Equal(t, StatePending, v.Status, "QEMU exited → reset to Pending so the relaunch path accepts it")
	require.NotNil(t, v.Instance.LaunchTime, "LaunchTime must be reset for the pending watchdog")
	assert.Equal(t, 1, rc.allocateCount("t3.micro"),
		"resources must be re-allocated before queuing for relaunch")
}

func TestClassifyRestoredInstances_PendingQueuedForRelaunch(t *testing.T) {
	m, _, rc := classifyTestManager(t)
	v := &VM{
		ID:           "i-pending",
		Status:       StatePending,
		InstanceType: "t3.micro",
		Instance:     &ec2.Instance{},
	}
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	require.Len(t, toLaunch, 1)
	assert.Equal(t, StatePending, v.Status, "Pending must remain Pending — no transitional reset")
	require.NotNil(t, v.Instance.LaunchTime, "LaunchTime must be reset for the pending watchdog")
	assert.Equal(t, 1, rc.allocateCount("t3.micro"),
		"resources must be re-allocated before queuing for relaunch")
}

func TestClassifyRestoredInstances_AllocateFailureMarksUnschedulable(t *testing.T) {
	m, store, rc := classifyTestManager(t)
	rc.allocateErr = errors.New("no capacity")

	v := &VM{
		ID:           "i-no-cap",
		Status:       StateRunning,
		InstanceType: "t3.micro",
		Instance:     &ec2.Instance{},
	}
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	assert.Empty(t, toLaunch, "allocate failure must demote the instance, not relaunch it")
	assert.Equal(t, StateStopped, v.Status)
	assert.NotNil(t, store.stopped[v.ID])
	require.NotNil(t, v.Instance.StateReason)
	assert.Equal(t, "Server.InsufficientInstanceCapacity", *v.Instance.StateReason.Code)
}

// finalizeRevertStateStore fails every shared-bucket write and the
// running-state save so finalizeTransitionalRestore exercises the
// revert-on-write-failure path. Embeds fakeStateStore so we still
// satisfy the full interface.
type finalizeRevertStateStore struct {
	*fakeStateStore
}

func (finalizeRevertStateStore) WriteStoppedInstance(string, *VM) error {
	return errors.New("stopped write failed")
}
func (finalizeRevertStateStore) WriteTerminatedInstance(string, *VM) error {
	return errors.New("terminated write failed")
}
func (finalizeRevertStateStore) SaveRunningState(string, func(func(map[string]*VM))) error {
	return errors.New("save failed")
}

// TestFinalizeTransitionalRestore_WriteFailureReverts covers the
// last-resort revert in finalizeTransitionalRestore: when both the
// shared-bucket migration and the running-state save fail, the
// instance's Status must revert to its pre-classify value so the next
// daemon restart retries the same path. Without the revert the
// instance would be left in an unstable in-memory state that no
// startup branch knows how to recover.
func TestFinalizeTransitionalRestore_WriteFailureReverts(t *testing.T) {
	m := NewManager()
	m.SetDeps(Deps{
		NodeID:     "test-node",
		StateStore: finalizeRevertStateStore{newFakeStateStore()},
	})

	v := &VM{ID: "i-revert", Status: StateStopping, InstanceType: "t3.micro"}
	m.Insert(v)

	ok := m.finalizeTransitionalRestore(v)

	assert.True(t, ok, "finalizeTransitionalRestore returns true on the revert path so the caller continues")
	assert.Equal(t, StateStopping, v.Status,
		"both the migrate and the save failed — Status must revert so the next restart retries cleanly")
}

// markerStateStore captures the LoadRunningState call for assertions
// against Restore's clean-shutdown handling. Returns the canned snapshot.
type markerStateStore struct {
	*fakeStateStore

	loadCalls atomic.Int32
	snapshot  map[string]*VM
}

func (s *markerStateStore) LoadRunningState(string) (map[string]*VM, bool, error) {
	s.loadCalls.Add(1)
	out := make(map[string]*VM, len(s.snapshot))
	maps.Copy(out, s.snapshot)
	return out, true, nil
}

// TestRestore_HappyPath exercises Restore's clean-shutdown branch end-
// to-end with a snapshot that classifies cleanly without entering
// relaunch fan-out. Asserts: the marker callback is consulted, the
// state store is loaded, terminated/stopped instances migrate to
// their shared buckets, and the running-state snapshot is persisted.
func TestRestore_HappyPath(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	store := &markerStateStore{
		fakeStateStore: newFakeStateStore(),
		snapshot: map[string]*VM{
			"i-term": {ID: "i-term", Status: StateTerminated, InstanceType: "t3.micro"},
			"i-stopped": {
				ID: "i-stopped", Status: StateStopped, InstanceType: "t3.micro",
				DesiredState: DesiredStopped,
			},
		},
	}

	markerConsumed := atomic.Bool{}
	m := NewManager()
	m.SetDeps(Deps{
		NodeID:     "test-node",
		StateStore: store,
		ConsumeCleanShutdownMarker: func() bool {
			markerConsumed.Store(true)
			return true
		},
		InstanceTypes: fakeInstanceTypeResolver{"t3.micro": {VCPUs: 1, MemoryMiB: 1024, Architecture: "x86_64"}},
		Resources:     newFakeResourceController(),
	})

	m.Restore()

	assert.True(t, markerConsumed.Load(), "Restore must consult ConsumeCleanShutdownMarker")
	assert.Equal(t, int32(1), store.loadCalls.Load(), "Restore must call LoadRunningState exactly once")
	assert.NotNil(t, store.terminated["i-term"])
	assert.NotNil(t, store.stopped["i-stopped"])
	saved, ok := store.saved["test-node"]
	require.True(t, ok, "Restore must persist the running snapshot at the end")
	assert.Empty(t, saved, "running snapshot must be empty after both instances migrated to shared buckets")
}

// findDeadPID returns a PID that is guaranteed not to be alive at the
// moment of return. It spawns "true", waits for it to exit, then reaps
// it — the PID slot is no longer claimed by a live process, so
// signal(0) on it returns ESRCH.
func findDeadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	require.NoError(t, cmd.Start())
	require.NoError(t, cmd.Wait())
	return cmd.Process.Pid
}

func TestIsInstanceProcessRunning(t *testing.T) {
	t.Run("ReadPidFile fails returns false", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		instance := &VM{ID: "i-no-pidfile"}
		assert.False(t, isInstanceProcessRunning(instance),
			"missing PID file is the no-process signal")
	})

	t.Run("non-positive pid returns false", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "i-zero.pid"), []byte("0"), 0o600))

		instance := &VM{ID: "i-zero"}
		assert.False(t, isInstanceProcessRunning(instance),
			"pid <= 0 must short-circuit before FindProcess so a corrupt PID file cannot be probed")
	})

	t.Run("signal nil returns true", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		require.NoError(t, hostprocess.WritePidFile("i-alive", os.Getpid()))

		instance := &VM{ID: "i-alive"}
		assert.True(t, isInstanceProcessRunning(instance),
			"a live PID we can signal(0) without error must report alive")
	})

	t.Run("signal ESRCH returns false", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		dead := findDeadPID(t)
		require.NoError(t, hostprocess.WritePidFile("i-esrch", dead))

		instance := &VM{ID: "i-esrch"}
		assert.False(t, isInstanceProcessRunning(instance),
			"a reaped PID slot returns ESRCH from signal(0) and must be reported dead")
	})

	t.Run("signal EPERM returns false (regression guard)", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root: cannot trigger EPERM by signalling PID 1")
		}
		if syscall.Kill(1, 0) == nil {
			t.Skip("running as the owner of PID 1: cannot trigger EPERM by signalling PID 1")
		}
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		require.NoError(t, hostprocess.WritePidFile("i-eperm", 1))

		instance := &VM{ID: "i-eperm"}
		assert.False(t, isInstanceProcessRunning(instance),
			"EPERM from signal(0) means a process owned by another user occupies that PID; "+
				"the conservative answer is 'not our process' so reconnect does not attach to a stranger's QEMU")
	})
}

func TestKillOrphanedQEMU(t *testing.T) {
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	t.Run("ReadPidFile fails returns false without kill", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		instance := &VM{ID: "i-no-pidfile"}

		ok := killOrphanedQEMU(instance)

		assert.False(t, ok, "no PID file means no orphan to kill; caller must skip relaunch")
	})

	t.Run("non-positive pid returns false", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "i-zero.pid"), []byte("0"), 0o600))

		ok := killOrphanedQEMU(&VM{ID: "i-zero"})

		assert.False(t, ok, "pid <= 0 must not be signalled — a corrupt PID file cannot identify a real process")
	})

	// Dead-PID case covers the "signal error silently swallowed,
	// WaitForProcessExit still called" path: on Linux os.FindProcess
	// never fails, but signaling a reaped PID returns ESRCH which the
	// `_ =` discards; the subsequent WaitForProcessExit poll then sees
	// the process gone and returns nil. The function must clean up the
	// PID file even though the signal "failed".
	t.Run("dead pid: signal error swallowed, wait succeeds, pid file removed", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		dead := findDeadPID(t)
		require.NoError(t, hostprocess.WritePidFile("i-dead", dead))

		ok := killOrphanedQEMU(&VM{ID: "i-dead"})

		assert.True(t, ok, "WaitForProcessExit returns nil for an already-dead pid; caller proceeds with relaunch")
		_, readErr := hostprocess.ReadGuestPid("i-dead")
		assert.Error(t, readErr, "PID file must be removed after a successful wait")
	})

	t.Run("success: real subprocess SIGKILLed, pid file removed", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		cmd := exec.Command("sleep", "60")
		require.NoError(t, cmd.Start())
		// Reap in the background so the kernel releases the PID entry
		// once SIGKILL fires; without this the process becomes a
		// zombie and signal(0) still succeeds, deadlocking
		// WaitForProcessExit until its 10s timeout.
		reaped := make(chan struct{})
		go func() {
			_, _ = cmd.Process.Wait()
			close(reaped)
		}()
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			<-reaped
		})
		require.NoError(t, hostprocess.WritePidFile("i-real", cmd.Process.Pid))

		ok := killOrphanedQEMU(&VM{ID: "i-real"})

		assert.True(t, ok, "SIGKILLing the live subprocess must report success")
		_, readErr := hostprocess.ReadGuestPid("i-real")
		assert.Error(t, readErr, "PID file must be removed on the success path")
	})
}

// recoveryMounter wraps a per-id behaviour map so relaunchAll tests can
// script launch outcomes (block, fail, panic) per instance.
type recoveryMounter struct {
	mu       sync.Mutex
	mounted  []string
	behavior map[string]func(*VM) error
}

func (f *recoveryMounter) Mount(_ context.Context, v *VM) error {
	f.mu.Lock()
	f.mounted = append(f.mounted, v.ID)
	fn := f.behavior[v.ID]
	f.mu.Unlock()
	if fn != nil {
		return fn(v)
	}
	return nil
}

func (f *recoveryMounter) Unmount(context.Context, *VM) error                   { return nil }
func (f *recoveryMounter) Abandon(context.Context, *VM, string) error           { return nil }
func (f *recoveryMounter) MountOne(context.Context, string, *EBSRequest) error  { return nil }
func (f *recoveryMounter) UnmountOne(context.Context, string, EBSRequest) error { return nil }

var _ VolumeMounter = (*recoveryMounter)(nil)

// captureSlogRestore captures slog output for the duration of t. Local
// duplicate of captureSlog in volumes_test.go to keep restore_test.go's
// dependencies self-contained.
func captureSlogRestore(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// relaunchTestManager wires the deps relaunchAll actually consults:
// VolumeMounter for Run's Mount call, InstanceCleaner for
// MarkRecoveryFailed's stopCleanup goroutine, and recordedTransitions so
// tests can assert the StateError transition.
func relaunchTestManager(t *testing.T) (*Manager, *recoveryMounter, *recordingInstanceCleaner, *recordedTransitions) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	mounter := &recoveryMounter{behavior: map[string]func(*VM) error{}}
	cleaner := &recordingInstanceCleaner{}
	rt := &recordedTransitions{}
	m := NewManager()
	rt.bind(m)
	m.SetDeps(Deps{
		NodeID:          "test-node",
		StateStore:      newFakeStateStore(),
		VolumeMounter:   mounter,
		InstanceCleaner: cleaner,
		TransitionState: rt.apply,
		ShutdownSignal:  func() bool { return false },
	})
	return m, mounter, cleaner, rt
}

func TestRelaunchAll(t *testing.T) {
	t.Run("nil OnInstanceRecovering is a no-op", func(t *testing.T) {
		m, mounter, _, _ := relaunchTestManager(t)
		// Status set outside {Pending, Provisioning} so the
		// status-check at line 298 short-circuits before Run; this
		// keeps the test focused on the OnInstanceRecovering nil-guard
		// without dragging Run/Mount/MarkRecoveryFailed into the
		// expected behaviour set.
		instances := []*VM{{ID: "i-no-hook", Status: StateRunning, InstanceType: "t3.micro"}}
		for _, v := range instances {
			m.Insert(v)
		}

		require.NotPanics(t, func() { m.relaunchAll(instances) },
			"with no OnInstanceRecovering hook, the announcement loop must skip cleanly; "+
				"a missing nil-check here would NPE on first instance")
		mounter.mu.Lock()
		defer mounter.mu.Unlock()
		assert.Empty(t, mounter.mounted,
			"status-check at line 298 short-circuits before Run; Mount must not fire for a non-launchable instance")
	})

	t.Run("panic during Run is recovered and logged", func(t *testing.T) {
		buf := captureSlogRestore(t)
		m, mounter, _, _ := relaunchTestManager(t)
		instance := &VM{ID: "i-panic", Status: StatePending, InstanceType: "t3.micro"}
		m.Insert(instance)
		mounter.behavior["i-panic"] = func(*VM) error {
			panic("synthetic mount panic")
		}

		require.NotPanics(t, func() { m.relaunchAll([]*VM{instance}) },
			"relaunchAll must absorb per-goroutine panics — one bad instance must not bring down recovery")
		assert.Contains(t, buf.String(), "Panic during instance recovery",
			"recover() must record the panic at error level so operators are not blind to silent recovery failures")
		assert.Contains(t, buf.String(), "i-panic",
			"the log line must name the instance whose Run panicked")
	})

	t.Run("Run error triggers MarkRecoveryFailed", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		mounter := &recoveryMounter{behavior: map[string]func(*VM) error{}}
		cleaner := &recordingInstanceCleaner{}
		rt := &recordedTransitions{}

		saved := make(chan struct{}, 1)
		m := NewManager()
		rt.bind(m)
		var instanceDown atomic.Int64
		m.SetDeps(Deps{
			NodeID:          "test-node",
			StateStore:      &signalingStore{onSave: func() { saved <- struct{}{} }},
			VolumeMounter:   mounter,
			InstanceCleaner: cleaner,
			TransitionState: rt.apply,
			ShutdownSignal:  func() bool { return false },
			Hooks: ManagerHooks{
				OnInstanceDown: func(string) { instanceDown.Add(1) },
			},
		})

		instance := &VM{
			ID:           "i-run-fail",
			Status:       StatePending,
			InstanceType: "t3.micro",
			Instance:     &ec2.Instance{},
		}
		m.Insert(instance)

		errored := rt.waitFor(instance.ID, StateError)
		mounter.behavior["i-run-fail"] = func(*VM) error {
			return errors.New("mount failed during recovery")
		}

		m.relaunchAll([]*VM{instance})

		select {
		case <-errored:
		case <-time.After(markFailedDeadline):
			t.Fatalf("MarkRecoveryFailed did not record StateError transition within %s", markFailedDeadline)
		}

		assert.Equal(t, StateError, m.Status(instance),
			"a Run error during relaunch must drive the instance into StateError via MarkRecoveryFailed")
		require.NotNil(t, instance.Instance.StateReason)
		assert.Equal(t, "Server.RecoveryFailed", *instance.Instance.StateReason.Code)
		assert.Equal(t, "recovery_launch_failed", *instance.Instance.StateReason.Message,
			"the reason string identifies the failure class so support can grep audit logs")

		select {
		case <-saved:
		case <-time.After(markFailedDeadline):
			t.Fatalf("MarkRecoveryFailed cleanup goroutine did not finish within %s", markFailedDeadline)
		}

		cleaner.mu.Lock()
		assert.Len(t, cleaner.releaseGPU, 1,
			"stopCleanup must release host-side GPU claim after recovery failure")
		cleaner.mu.Unlock()
		assert.Zero(t, instanceDown.Load(),
			"recovery failure preserves per-id subscriptions: OnInstanceDown must not fire")
	})

	t.Run("BeforeInstanceRelaunch fires once before Run on success", func(t *testing.T) {
		m, mounter, _, _ := relaunchTestManager(t)
		var hookOrder []string
		var mu sync.Mutex
		m.deps.Hooks.BeforeInstanceRelaunch = func(v *VM) error {
			mu.Lock()
			hookOrder = append(hookOrder, "hook:"+v.ID)
			mu.Unlock()
			return nil
		}
		mounter.behavior["i-hook-ok"] = func(v *VM) error {
			mu.Lock()
			hookOrder = append(hookOrder, "mount:"+v.ID)
			mu.Unlock()
			return nil
		}

		instance := &VM{
			ID:           "i-hook-ok",
			Status:       StatePending,
			InstanceType: "t3.micro",
			Instance:     &ec2.Instance{},
		}
		m.Insert(instance)

		m.relaunchAll([]*VM{instance})

		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, []string{"hook:i-hook-ok", "mount:i-hook-ok"}, hookOrder,
			"hook must fire before Run's Mount")
	})

	t.Run("BeforeInstanceRelaunch error marks recovery_failed and skips Run", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
		mounter := &recoveryMounter{behavior: map[string]func(*VM) error{}}
		cleaner := &recordingInstanceCleaner{}
		rt := &recordedTransitions{}
		m := NewManager()
		rt.bind(m)
		m.SetDeps(Deps{
			NodeID:          "test-node",
			StateStore:      newFakeStateStore(),
			VolumeMounter:   mounter,
			InstanceCleaner: cleaner,
			TransitionState: rt.apply,
			ShutdownSignal:  func() bool { return false },
			Hooks: ManagerHooks{
				BeforeInstanceRelaunch: func(*VM) error {
					return errors.New("blob regeneration failed")
				},
			},
		})

		instance := &VM{
			ID:           "i-hook-fail",
			Status:       StatePending,
			InstanceType: "t3.micro",
			Instance:     &ec2.Instance{},
		}
		m.Insert(instance)
		errored := rt.waitFor(instance.ID, StateError)

		m.relaunchAll([]*VM{instance})

		select {
		case <-errored:
		case <-time.After(markFailedDeadline):
			t.Fatalf("MarkRecoveryFailed did not record StateError transition within %s", markFailedDeadline)
		}

		assert.Equal(t, StateError, m.Status(instance))
		require.NotNil(t, instance.Instance.StateReason)
		assert.Equal(t, "pre_relaunch_hook_failed", *instance.Instance.StateReason.Message)

		mounter.mu.Lock()
		defer mounter.mu.Unlock()
		assert.Empty(t, mounter.mounted, "Run must not fire when hook errors")
	})

	t.Run("status check skips instances flipped before launch", func(t *testing.T) {
		m, mounter, _, _ := relaunchTestManager(t)
		const total = 5
		instances := make([]*VM, total)
		for i := range instances {
			instances[i] = &VM{
				ID:           fmt.Sprintf("i-race-%d", i),
				Status:       StatePending,
				InstanceType: "t3.micro",
				Instance:     &ec2.Instance{},
			}
			m.Insert(instances[i])
		}

		// The first maxConcurrentRecovery instances block in Mount until
		// release is closed. While they block, relaunchAll's main loop
		// parks on `sem <- struct{}{}` waiting for a slot, so it has
		// not yet entered instance[maxConcurrentRecovery]'s goroutine.
		// We flip that instance to StateShuttingDown, then release the
		// gate. When the loop unblocks, the flipped instance's
		// m.Status(inst) read returns StateShuttingDown and the launch
		// is skipped — exactly the race the status check is for.
		release := make(chan struct{})
		gateReady := make(chan struct{}, maxConcurrentRecovery)
		for i := range maxConcurrentRecovery {
			id := instances[i].ID
			mounter.behavior[id] = func(*VM) error {
				gateReady <- struct{}{}
				<-release
				return nil
			}
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			m.relaunchAll(instances)
		}()

		for i := range maxConcurrentRecovery {
			select {
			case <-gateReady:
			case <-time.After(5 * time.Second):
				t.Fatalf("Mount call %d did not start within 5s", i)
			}
		}

		skipped := instances[maxConcurrentRecovery]
		m.UpdateState(skipped.ID, func(v *VM) { v.Status = StateShuttingDown })

		close(release)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("relaunchAll did not return within 5s after release")
		}

		mounter.mu.Lock()
		defer mounter.mu.Unlock()
		mountedSet := map[string]bool{}
		for _, id := range mounter.mounted {
			mountedSet[id] = true
		}
		assert.False(t, mountedSet[skipped.ID],
			"instance flipped out of {Pending,Provisioning} between semaphore acquire and Run "+
				"must be skipped by the status guard; otherwise a concurrent terminate races with relaunch")
		assert.Len(t, mounter.mounted, total-1,
			"every eligible instance must reach Mount: only the flipped one is skipped")
	})

	t.Run("ErrMountRetryable is retried until Run succeeds", func(t *testing.T) {
		m, _, _, _ := relaunchTestManager(t)

		origBase, origCap := relaunchBackoffBase, relaunchBackoffCap
		relaunchBackoffBase, relaunchBackoffCap = time.Millisecond, 4*time.Millisecond
		t.Cleanup(func() { relaunchBackoffBase, relaunchBackoffCap = origBase, origCap })

		origRun := runForRelaunch
		t.Cleanup(func() { runForRelaunch = origRun })

		const wantAttempts = 3
		var calls atomic.Int64
		runForRelaunch = func(_ *Manager, _ context.Context, _ *VM) error {
			if calls.Add(1) < wantAttempts {
				return fmt.Errorf("state not yet loaded: %w", ErrMountRetryable)
			}
			return nil
		}

		instance := &VM{ID: "i-retry-ok", Status: StatePending, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
		m.Insert(instance)

		m.relaunchAll([]*VM{instance})

		assert.EqualValues(t, wantAttempts, calls.Load(),
			"Run must be called once per attempt until it stops returning ErrMountRetryable")
		status := m.Status(instance)
		assert.NotEqual(t, StateError, status,
			"a retry that eventually succeeds must never drive the instance into StateError")
		assert.Equal(t, StatePending, status,
			"the stub bypasses the real launch/TransitionState, so status stays whatever Run's caller left it at "+
				"(Pending here) rather than advancing to Running — the point under test is that it is NOT StateError")
	})

	t.Run("permanent Run error marks recovery_failed after exactly one attempt", func(t *testing.T) {
		m, mounter, _, rt := relaunchTestManager(t)

		instance := &VM{ID: "i-permanent-fail", Status: StatePending, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
		m.Insert(instance)
		errored := rt.waitFor(instance.ID, StateError)

		var calls atomic.Int64
		mounter.behavior[instance.ID] = func(*VM) error {
			calls.Add(1)
			return errors.New("permanent mount failure, not a backing-store readiness issue")
		}

		m.relaunchAll([]*VM{instance})

		select {
		case <-errored:
		case <-time.After(markFailedDeadline):
			t.Fatalf("MarkRecoveryFailed did not record StateError transition within %s", markFailedDeadline)
		}

		assert.EqualValues(t, 1, calls.Load(),
			"a permanent (non-ErrMountRetryable) error must fail fast with no retry")
		assert.Equal(t, StateError, m.Status(instance))
		require.NotNil(t, instance.Instance.StateReason)
		assert.Equal(t, "recovery_launch_failed", *instance.Instance.StateReason.Message)
	})

	t.Run("exhausted retries against a still-unready backing store marks recovery_mount_state_unavailable", func(t *testing.T) {
		m, _, _, _ := relaunchTestManager(t)

		origBase, origCap := relaunchBackoffBase, relaunchBackoffCap
		relaunchBackoffBase, relaunchBackoffCap = time.Millisecond, 4*time.Millisecond
		t.Cleanup(func() { relaunchBackoffBase, relaunchBackoffCap = origBase, origCap })

		origRun := runForRelaunch
		t.Cleanup(func() { runForRelaunch = origRun })

		var calls atomic.Int64
		runForRelaunch = func(_ *Manager, _ context.Context, _ *VM) error {
			calls.Add(1)
			return fmt.Errorf("state still not loaded: %w", ErrMountRetryable)
		}

		instance := &VM{ID: "i-retry-exhausted", Status: StatePending, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
		m.Insert(instance)

		m.relaunchAll([]*VM{instance})

		assert.EqualValues(t, relaunchMaxAttempts, calls.Load(),
			"the retry loop must stop at the bounded attempt count, never spin forever")
		assert.Equal(t, StateError, m.Status(instance))
		require.NotNil(t, instance.Instance.StateReason)
		assert.Equal(t, "recovery_mount_state_unavailable", *instance.Instance.StateReason.Message)
	})

	t.Run("shutdown signal aborts the retry loop without marking terminal", func(t *testing.T) {
		mounter := &recoveryMounter{behavior: map[string]func(*VM) error{}}
		cleaner := &recordingInstanceCleaner{}
		rt := &recordedTransitions{}
		m := NewManager()
		rt.bind(m)

		var shuttingDown atomic.Bool
		m.SetDeps(Deps{
			NodeID:          "test-node",
			StateStore:      newFakeStateStore(),
			VolumeMounter:   mounter,
			InstanceCleaner: cleaner,
			TransitionState: rt.apply,
			ShutdownSignal:  shuttingDown.Load,
		})

		origRun := runForRelaunch
		t.Cleanup(func() { runForRelaunch = origRun })
		var calls atomic.Int64
		runForRelaunch = func(_ *Manager, _ context.Context, _ *VM) error {
			calls.Add(1)
			shuttingDown.Store(true)
			return fmt.Errorf("state not yet loaded: %w", ErrMountRetryable)
		}

		instance := &VM{ID: "i-shutdown-abort", Status: StatePending, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
		m.Insert(instance)

		m.relaunchAll([]*VM{instance})

		assert.EqualValues(t, 1, calls.Load(),
			"the loop must check the shutdown signal before its next attempt and stop, not keep retrying")
		assert.NotEqual(t, StateError, m.Status(instance),
			"an abort for shutdown must never mark the instance recovery-failed")
	})
}

// closeTrackingConn wraps net.Conn so a test can assert the connection
// was closed (e.g. by reconnectInstance's OnInstanceUp-failure branch)
// without leaking the pipe across the test boundary.
type closeTrackingConn struct {
	net.Conn

	closed atomic.Bool
}

func (c *closeTrackingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// fakeAttachQMP installs a QMPClient with closeTrackingConn on the
// supplied VM and returns the tracker so the caller can assert close
// behaviour. It does NOT spawn a heartbeat — that is the whole point of
// the seam: bypass the production heartbeat goroutine to keep the test
// hermetic.
func fakeAttachQMP(t *testing.T, instance *VM) *closeTrackingConn {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})
	tracked := &closeTrackingConn{Conn: clientConn}
	instance.QMPClient = &qmp.QMPClient{Conn: tracked}
	return tracked
}

// errStateStore fails SaveRunningState so reconnectInstance's
// writeRunningState-error branch can be exercised without disturbing the
// rest of the StateStore interface.
type errStateStore struct {
	*fakeStateStore
}

func (errStateStore) SaveRunningState(string, func(func(map[string]*VM))) error {
	return errors.New("save failed")
}

func TestReconnectInstance(t *testing.T) {
	t.Run("AttachQMP fails: error returned, hook not invoked", func(t *testing.T) {
		var hookCalls atomic.Int64
		m := NewManager()
		m.SetDeps(Deps{
			NodeID:     "test-node",
			StateStore: newFakeStateStore(),
			Hooks: ManagerHooks{
				OnInstanceUp: func(*VM) error { hookCalls.Add(1); return nil },
			},
		})

		orig := attachQMPForReconnect
		t.Cleanup(func() { attachQMPForReconnect = orig })
		attachFailure := errors.New("dial refused")
		attachQMPForReconnect = func(*Manager, *VM) error { return attachFailure }

		instance := &VM{ID: "i-attach-fail", Status: StatePending}

		err := m.reconnectInstance(instance)

		require.Error(t, err)
		require.ErrorIs(t, err, attachFailure,
			"the dial error must be wrapped so callers can match on it")
		assert.Zero(t, hookCalls.Load(),
			"OnInstanceUp must not fire when QMP is not connected — there is no live channel for NATS subs to control")
		assert.NotEqual(t, StateRunning, instance.Status,
			"a failed AttachQMP must not advertise the instance as running")
	})

	t.Run("AttachQMP succeeds, nil OnInstanceUp: state persisted, status Running", func(t *testing.T) {
		store := newFakeStateStore()
		m := NewManager()
		m.SetDeps(Deps{
			NodeID:     "test-node",
			StateStore: store,
		})

		orig := attachQMPForReconnect
		t.Cleanup(func() { attachQMPForReconnect = orig })
		var tracker *closeTrackingConn
		attachQMPForReconnect = func(_ *Manager, v *VM) error {
			tracker = fakeAttachQMP(t, v)
			return nil
		}

		instance := &VM{ID: "i-no-hook", Status: StatePending}
		m.Insert(instance)

		err := m.reconnectInstance(instance)

		require.NoError(t, err)
		assert.Equal(t, StateRunning, instance.Status,
			"a successful reconnect with no hook must flip status to Running")
		require.NotNil(t, tracker)
		assert.False(t, tracker.closed.Load(),
			"a successful reconnect must leave the QMP connection open for heartbeat reuse")
		saved, ok := store.saved["test-node"]
		require.True(t, ok, "writeRunningState must persist after reconnect")
		assert.NotNil(t, saved["i-no-hook"], "the reconnected instance must appear in the persisted snapshot")
	})

	t.Run("reconnect re-asserts in-use for boot and non-boot volumes", func(t *testing.T) {
		stateUpdater := &fakeVolumeStateUpdater{}
		m := NewManager()
		m.SetDeps(Deps{
			NodeID:             "test-node",
			StateStore:         newFakeStateStore(),
			VolumeStateUpdater: stateUpdater,
		})

		orig := attachQMPForReconnect
		t.Cleanup(func() { attachQMPForReconnect = orig })
		attachQMPForReconnect = func(_ *Manager, v *VM) error { fakeAttachQMP(t, v); return nil }

		instance := &VM{ID: "i-reconnect-vol", Status: StatePending}
		instance.EBSRequests.Requests = []EBSRequest{
			{Name: "vol-root", Boot: true},
			{Name: "vol-data", Boot: false, DeviceName: "/dev/sdf"},
		}
		m.Insert(instance)

		require.NoError(t, m.reconnectInstance(instance))

		calls := stateUpdater.snapshot()
		require.Len(t, calls, 2,
			"reconnect must re-assert every attached volume — a daemon restart otherwise leaves attached volumes 'available' while the VM runs, wedging stateful workloads that check volume availability")
		assert.Equal(t, volumeStateUpdate{VolumeID: "vol-root", State: "in-use", InstanceID: "i-reconnect-vol"}, calls[0],
			"the boot volume must be marked in-use under the running instance with no API device (boot volumes carry none)")
		assert.Equal(t, volumeStateUpdate{VolumeID: "vol-data", State: "in-use", InstanceID: "i-reconnect-vol", AttachmentDevice: "/dev/sdf"}, calls[1],
			"non-boot volumes must also be marked in-use, carrying the persisted API-form device name (not a guest/nbd path)")
	})

	t.Run("AttachQMP succeeds, OnInstanceUp errors: QMP closed and nil'd", func(t *testing.T) {
		m := NewManager()
		hookErr := errors.New("nats subscribe failed")
		m.SetDeps(Deps{
			NodeID:     "test-node",
			StateStore: newFakeStateStore(),
			Hooks: ManagerHooks{
				OnInstanceUp: func(*VM) error { return hookErr },
			},
		})

		orig := attachQMPForReconnect
		t.Cleanup(func() { attachQMPForReconnect = orig })
		var tracker *closeTrackingConn
		attachQMPForReconnect = func(_ *Manager, v *VM) error {
			tracker = fakeAttachQMP(t, v)
			return nil
		}

		instance := &VM{ID: "i-hook-fail", Status: StatePending}

		err := m.reconnectInstance(instance)

		require.Error(t, err)
		require.ErrorIs(t, err, hookErr,
			"the hook error must be wrapped so callers can distinguish reconnect failure from launch failure")
		require.NotNil(t, tracker)
		assert.True(t, tracker.closed.Load(),
			"a failed hook must close the QMP connection so the heartbeat exits — otherwise the goroutine leaks")
		assert.Nil(t, instance.QMPClient,
			"QMPClient must be nil after the hook failure so the next reconnect attempt does not re-use a dead client")
		assert.NotEqual(t, StateRunning, instance.Status,
			"status must NOT flip to Running when the hook fails — a half-wired instance must not be advertised live")
	})

	// OnInstanceUp succeeds, writeRunningState fails: pins the
	// documented inconsistency. The hook side effects are live, the
	// in-memory Status is Running, but the disk state is stale. The
	// caller in classifyRestoredInstances logs and continues without
	// re-reconnect; this test exists so a future fix (retry, rollback,
	// or compensating writeRunningState in the caller) can pivot off
	// the regression.
	t.Run("OnInstanceUp succeeds, writeRunningState fails: error returned, status Running in memory (documents the gap)", func(t *testing.T) {
		var hookCalls atomic.Int64
		m := NewManager()
		m.SetDeps(Deps{
			NodeID:     "test-node",
			StateStore: errStateStore{newFakeStateStore()},
			Hooks: ManagerHooks{
				OnInstanceUp: func(*VM) error { hookCalls.Add(1); return nil },
			},
		})

		orig := attachQMPForReconnect
		t.Cleanup(func() { attachQMPForReconnect = orig })
		attachQMPForReconnect = func(_ *Manager, v *VM) error {
			fakeAttachQMP(t, v)
			return nil
		}

		instance := &VM{ID: "i-persist-fail", Status: StatePending}
		m.Insert(instance)

		err := m.reconnectInstance(instance)

		require.Error(t, err, "persistence failure must surface to the caller")
		assert.Contains(t, err.Error(), "failed to persist reconnected instance state")
		assert.Equal(t, int64(1), hookCalls.Load(),
			"OnInstanceUp was invoked before the persist failure — the hook's side effects are already live")
		assert.Equal(t, StateRunning, instance.Status,
			"DOCUMENTED GAP: status is Running in memory but the disk state is stale; "+
				"classifyRestoredInstances logs and continues without re-reconnect")
	})
}

// An instance left in StateError with its restart budget spent is not
// relaunched, but the operator is told to retry or terminate it — which needs
// the per-instance command topic bound, or the terminate never reaches a
// responder and the record is stranded for good.
func TestClassifyRestoredInstances_ErrorStateStillAnnouncesForCommands(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	var announced []string
	m := NewManager()
	m.SetDeps(Deps{
		NodeID:        "test-node",
		StateStore:    newFakeStateStore(),
		Resources:     newFakeResourceController(),
		InstanceTypes: fakeInstanceTypeResolver{"t3.micro": {VCPUs: 1, MemoryMiB: 1024, Architecture: "x86_64"}},
		Hooks: ManagerHooks{
			OnInstanceRecovering: func(v *VM) { announced = append(announced, v.ID) },
		},
	})
	v := &VM{
		ID:           "i-errored",
		Status:       StateError,
		InstanceType: "t3.micro",
		Health:       InstanceHealthState{CrashCount: MaxRestartsInWindow + 1, FirstCrashTime: time.Now()},
		Instance:     &ec2.Instance{},
	}
	m.Replace(map[string]*VM{v.ID: v})

	toLaunch := m.classifyRestoredInstances()

	assert.Empty(t, toLaunch, "an instance in error state must not be relaunched")
	assert.Equal(t, StateError, v.Status, "classify must leave the error state alone")
	assert.Equal(t, []string{v.ID}, announced,
		"ec2.cmd.<id> must be bound for an error-state instance or terminate can never reach it")
}
