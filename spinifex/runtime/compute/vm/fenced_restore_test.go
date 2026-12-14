package vm

//test:in-package — restore's handling of a fenced QEMU that survived is
//unexported manager behaviour driven by the PID file and the process table.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeProcRootForTest points the process-table scans at an empty fabricated root.
func fakeProcRootForTest(t *testing.T) string {
	t.Helper()
	procRoot := t.TempDir()
	orig := qemuProcRoot
	qemuProcRoot = procRoot
	t.Cleanup(func() { qemuProcRoot = orig })
	return procRoot
}

// fakeQEMUCmdline gives pid a QEMU entry under procRoot whose -name names guest.
func fakeQEMUCmdline(t *testing.T, procRoot string, pid int, guest string) {
	t.Helper()
	fakeProcEntry(t, procRoot, pid, "qemu-system-x86")
	cmdline := "/usr/bin/qemu-system-x86_64\x00-name\x00guest=" + guest + ",debug-threads=on\x00"
	require.NoError(t, os.WriteFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"), []byte(cmdline), 0o644))
}

// standIn starts a live process and returns its PID and a check of whether it runs.
func standIn(t *testing.T) (int, func() bool) {
	t.Helper()
	cmd := exec.Command("sleep", "300")
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	var reaped sync.WaitGroup
	reaped.Go(func() { _ = cmd.Wait(); close(done) })
	t.Cleanup(func() { _ = cmd.Process.Kill(); reaped.Wait() })
	return cmd.Process.Pid, func() bool {
		select {
		case <-done:
			return false
		default:
			return true
		}
	}
}

func fencedRecord(id string) *VM {
	return &VM{
		ID:           id,
		Status:       StateError,
		DesiredState: DesiredRunning,
		InstanceType: "t3.micro",
		Instance:     &ec2.Instance{StateReason: &ec2.StateReason{Code: aws.String(fenceStateReasonCode)}},
	}
}

// TestClassifyRestoredInstances_KillsAVerifiedFencedQEMU: the PID file and the
// process agree on the instance, so restore stops the guest the fence could not.
func TestClassifyRestoredInstances_KillsAVerifiedFencedQEMU(t *testing.T) {
	m, _, rc := classifyTestManager(t)
	procRoot := fakeProcRootForTest(t)
	pid, running := standIn(t)
	v := fencedRecord("i-0fe0ced0ver1f1ed0")
	require.NoError(t, hostprocess.WritePidFile(v.ID, pid))
	fakeQEMUCmdline(t, procRoot, pid, v.ID)
	m.Replace(map[string]*VM{v.ID: v})

	require.Empty(t, m.classifyRestoredInstances())

	assert.Eventually(t, func() bool { return !running() }, fencedGuestTeardownBound, 10*time.Millisecond)
	assert.Zero(t, rc.adoptedCount("t3.micro"), "a guest shown gone holds no charge")
}

// A fenced guest started by this daemon has its PID file in its runtime
// directory, and restore finds and stops it there too.
func TestClassifyRestoredInstances_KillsAFencedQEMUFromItsGuestDir(t *testing.T) {
	m, _, _ := classifyTestManager(t)
	procRoot := fakeProcRootForTest(t)
	pid, running := standIn(t)
	v := fencedRecord("i-0fe0ced0d1r0000001")
	dir, err := hostprocess.GuestDir(v.ID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, hostprocess.WritePidFileTo(dir, v.ID, pid))
	fakeQEMUCmdline(t, procRoot, pid, v.ID)
	m.Replace(map[string]*VM{v.ID: v})

	require.Empty(t, m.classifyRestoredInstances())

	assert.Eventually(t, func() bool { return !running() }, fencedGuestTeardownBound, 10*time.Millisecond)
	_, err = hostprocess.ReadGuestPid(v.ID)
	assert.ErrorIs(t, err, os.ErrNotExist, "the PID file of the stopped guest is removed")
}

// TestClassifyRestoredInstances_NeverSignalsAReusedPID: the PID file outlived
// its QEMU and the PID now runs another process, which restore must not touch.
func TestClassifyRestoredInstances_NeverSignalsAReusedPID(t *testing.T) {
	m, _, rc := classifyTestManager(t)
	procRoot := fakeProcRootForTest(t)
	pid, running := standIn(t)
	v := fencedRecord("i-0fe0ced0reused000")
	require.NoError(t, hostprocess.WritePidFile(v.ID, pid))
	fakeQEMUCmdline(t, procRoot, pid, "i-0ther0guest000000")
	m.Replace(map[string]*VM{v.ID: v})

	require.Empty(t, m.classifyRestoredInstances())

	assert.True(t, running(), "ADR-0003:S7: a process restore cannot tie to the instance is never killed")
	assert.Zero(t, rc.adoptedCount("t3.micro"), "and it is not counted as this guest")
	_, err := hostprocess.ReadPidFile(v.ID)
	assert.Error(t, err, "the stale PID file goes, so a start of the guest is not refused for that process")
}

// TestClassifyRestoredInstances_CountsAFencedQEMUWithoutAPIDFile: a QEMU that
// names the instance but has no PID file is not killed, and stays counted.
func TestClassifyRestoredInstances_CountsAFencedQEMUWithoutAPIDFile(t *testing.T) {
	m, _, rc := classifyTestManager(t)
	procRoot := fakeProcRootForTest(t)
	v := fencedRecord("i-0fe0ced0n0p1df000")
	fakeQEMUCmdline(t, procRoot, 4242, v.ID)
	m.Replace(map[string]*VM{v.ID: v})

	require.Empty(t, m.classifyRestoredInstances())

	assert.Equal(t, 1, rc.adoptedCount("t3.micro"), "ADR-0015: a QEMU that may still run stays counted")
	assert.False(t, v.chargeReturned.Load(), "the record holds that charge")
}

// TestStartCharge_RefusesAnInstanceAnotherStartMoved: a start whose first read
// came before another path moved the guest to pending must not use its charge.
func TestStartCharge_RefusesAnInstanceAnotherStartMoved(t *testing.T) {
	m := NewManagerWithDeps(Deps{NodeID: "node-a"})
	v := &VM{ID: "i-pending", Status: StatePending, InstanceType: "t3.micro"}
	m.Insert(v)

	_, err := m.StartCharge(v)
	assert.ErrorIs(t, err, ErrInvalidTransition)
}
