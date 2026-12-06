package vm

//test:in-package — the charges awaiting a QEMU exit and the process scan that
//settles them are unexported manager state.

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeProcQEMU puts a live QEMU for instanceID in a fabricated process table,
// named only by its -name argument, and returns a func that ends it.
func fakeProcQEMU(t *testing.T, instanceID string) (stop func()) {
	t.Helper()
	procRoot := t.TempDir()
	orig := qemuProcRoot
	qemuProcRoot = procRoot
	t.Cleanup(func() { qemuProcRoot = orig })
	const pid = 4242
	fakeProcEntry(t, procRoot, pid, "qemu-system-x86")
	cmdline := "/usr/bin/qemu-system-x86_64\x00-name\x00guest=" + instanceID + ",debug-threads=on\x00-pidfile\x00/nonexistent\x00"
	require.NoError(t, os.WriteFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"), []byte(cmdline), 0o644))
	return func() { require.NoError(t, os.RemoveAll(filepath.Join(procRoot, strconv.Itoa(pid)))) }
}

// TestLiveQEMUNames_ReadsTheGuestName: without a PID file, the -name argument
// is the only sign that a QEMU still runs a guest.
func TestLiveQEMUNames_ReadsTheGuestName(t *testing.T) {
	fakeProcQEMU(t, "i-0123456789abcdef0")
	names, err := liveQEMUNames(qemuProcRoot)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"i-0123456789abcdef0": true}, names)
}

// TestTerminate_KeepsTheChargeUntilQEMUExits: capacity that a live process
// still uses is not offered to another guest; the sweep returns it after the exit.
func TestTerminate_KeepsTheChargeUntilQEMUExits(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	stop := fakeProcQEMU(t, "i-0te0a1ive0000000a")
	res := newFakeResourceController()
	m := NewManagerWithDeps(Deps{NodeID: "node-a", Resources: res})
	v := &VM{ID: "i-0te0a1ive0000000a", Status: StateRunning, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
	m.Insert(v)

	require.NoError(t, m.Terminate(v.ID))
	assert.Zero(t, res.returnedCount(), "ADR-0015: a QEMU that may still run keeps its charge")

	reaper := m.NewOrphanQEMUReaper()
	_, err := reaper.Sweep(t.Context())
	require.NoError(t, err)
	assert.Zero(t, res.returnedCount(), "the process still runs")

	stop()
	_, err = reaper.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, res.deallocateCount("t3.micro"), "the sweep returns the charge once the process exits")
	_, err = reaper.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, res.returnedCount(), "a settled charge is returned once")
}

// TestChargeSurvivingTerminated_CountsAQEMUThatOutlivedADaemonRestart: the
// charge list is lost with the process, so restore counts the survivor again.
func TestChargeSurvivingTerminated_CountsAQEMUThatOutlivedADaemonRestart(t *testing.T) {
	m, store, rc := classifyTestManager(t)
	stop := fakeProcQEMU(t, "i-0te0a1ive0000000b")
	store.terminated["i-0te0a1ive0000000b"] = &VM{ID: "i-0te0a1ive0000000b", InstanceType: "t3.micro", LastNode: "test-node"}
	store.terminated["i-0e1sewhere0000000"] = &VM{ID: "i-0e1sewhere0000000", InstanceType: "t3.micro", LastNode: "other-node"}
	store.terminated["i-0g0ne000000000000"] = &VM{ID: "i-0g0ne000000000000", InstanceType: "t3.micro", LastNode: "test-node"}

	m.chargeSurvivingTerminated()
	assert.Equal(t, 1, rc.adoptedCount("t3.micro"), "only the survivor last run here is counted")

	stop()
	assert.Equal(t, 1, m.settleChargesAwaitingExit())
	assert.Equal(t, 1, rc.deallocateCount("t3.micro"))
}

// TestClassifyRestoredInstances_CountsAFencedQEMUThatSurvived: a fence whose
// kill did not finish leaves a QEMU that restore can neither kill nor ignore.
func TestClassifyRestoredInstances_CountsAFencedQEMUThatSurvived(t *testing.T) {
	m, _, rc := classifyTestManager(t)
	fakeProcQEMU(t, "i-0fe0ced0a1ive0000")
	v := &VM{
		ID:           "i-0fe0ced0a1ive0000",
		Status:       StateError,
		DesiredState: DesiredRunning,
		InstanceType: "t3.micro",
		Instance:     &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String(fenceStateReasonCode)}},
	}
	m.Replace(map[string]*VM{v.ID: v})

	require.Empty(t, m.classifyRestoredInstances())

	assert.Equal(t, 1, rc.adoptedCount("t3.micro"), "a QEMU restore could not stop stays counted")
	assert.False(t, v.chargeReturned.Load(), "the record holds that charge")
}

// TestStartCharge_RefusesAnInstanceAnotherStartMoved: a start whose first read
// came before a crash restart moved the guest to pending must not use its charge.
func TestStartCharge_RefusesAnInstanceAnotherStartMoved(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	v := &VM{ID: "i-pending", Status: StatePending, InstanceType: "t3.micro"}
	m.Insert(v)

	_, err := m.StartCharge(v)
	assert.ErrorIs(t, err, ErrInvalidTransition)
}

// TestRestartCrashedInstance_YieldsToAStartThatHoldsTheCharge: the guest's
// charge belongs to a start already under way, so the restart takes none.
func TestRestartCrashedInstance_YieldsToAStartThatHoldsTheCharge(t *testing.T) {
	m, rc, _, _ := crashTestManager(t)
	v := &VM{ID: "i-startunderway", Status: StateError, InstanceType: "t3.micro", Instance: &ec2.Instance{}}
	m.Insert(v)

	m.RestartCrashedInstance(v)

	assert.Zero(t, rc.takeCount(), "the restart takes no charge of its own")
	assert.Zero(t, rc.returnedCount(), "and returns none it does not own")
	assert.Equal(t, StateError, m.Status(v))
}
