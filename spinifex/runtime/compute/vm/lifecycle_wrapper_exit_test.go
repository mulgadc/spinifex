package vm

import (
	"errors"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWrapperExitError_Classification pins the startup-exit classification:
// the exec-status marker is the deterministic evidence — the shell between
// setpriv and QEMU writes it after setpriv's privilege setup succeeded and
// before it execs QEMU — so a launch whose marker is absent at exit never
// reached QEMU's exec, the error carries errQEMUNotStarted, and the UEFI
// rollback runs. An exit that cannot be tied to the wrapper stays on the
// may-have-run path, preserving every pending write; the wrapper's own
// diagnostic, when the stderr drain caught it, names the cause.
func TestWrapperExitError_Classification(t *testing.T) {
	err := wrapperExitError(127, "setpriv: apply capabilities: Operation not permitted", true)
	assert.ErrorIs(t, err, errQEMUNotStarted, "a marker-less exit with a wrapper diagnostic classifies as not-started")
	assert.Contains(t, err.Error(), "exit 127")
	assert.Contains(t, err.Error(), "setpriv: apply capabilities",
		"the wrapper's own diagnostic is embedded in the startup error")

	err = wrapperExitError(1, "setpriv: failed to execute /usr/bin/qemu-system-x86_64: No such file or directory", true)
	assert.ErrorIs(t, err, errQEMUNotStarted, "an exec failure the wrapper reports classifies as not-started")

	err = wrapperExitError(1, "", true)
	assert.ErrorIs(t, err, errQEMUNotStarted,
		"a marker-less exit is positive evidence the wrapper never exec'd QEMU, whatever the exit code")

	for _, code := range []int{1, 126, 127} {
		err = wrapperExitError(code, "", false)
		assert.NotErrorIs(t, err, errQEMUNotStarted,
			"exit %d with a marker, or without one to check, keeps the may-have-run path", code)
		assert.Error(t, err)
	}
}

// TestWrapperExitError_ErrorsAs pins that the sentinel survives wrapping by
// the caller's own error chain.
func TestWrapperExitError_ErrorsAs(t *testing.T) {
	err := wrapperExitError(127, "setpriv: apply capabilities: Operation not permitted", true)
	assert.True(t, errors.Is(errors.Join(errors.New("launch failed"), err), errQEMUNotStarted))
}

// TestFrozenLaunchComm pins the kill-time evidence: a launch frozen at the
// wrapper has not exec'd QEMU — the stop is what keeps the kernel's record
// of the program at the pid from changing between the read and the kill —
// and a launch already at its final program, or one the kernel no longer
// records, reports false so the exec-status marker decides.
func TestFrozenLaunchComm(t *testing.T) {
	start := func(argv ...string) *launchIdentity {
		cmd := exec.Command(argv[0], argv[1:]...)
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		})
		ticks, err := procStartTicks(cmd.Process.Pid)
		require.NoError(t, err)
		return &launchIdentity{proc: cmd.Process, startTicks: ticks}
	}

	// The wrapper chain's shell names: the script's shell forks for the
	// external command it runs and waits, so the launch process is still the
	// shell — under whatever name this distro's /bin/sh resolves to.
	name, killed := frozenLaunchComm(start("/bin/sh", "-c", "sleep 30; true"))
	assert.True(t, killed, "a launch frozen at the shell has not exec'd: %q", name)
	assert.Contains(t, []string{"sh", "dash", "bash"}, name)

	name, killed = frozenLaunchComm(start("/bin/bash", "-c", "sleep 30"))
	assert.True(t, killed, "a launch frozen at bash has not exec'd: %q", name)

	name, killed = frozenLaunchComm(start("/bin/sleep", "30"))
	assert.False(t, killed, "a launch already at its final program is the marker's to vouch for: %q", name)

	// A pid the kernel no longer records — already reaped — leaves the
	// decision to the marker rather than claiming evidence it does not have.
	done := start("/bin/true")
	_, _ = done.proc.Wait()
	_, killed = frozenLaunchComm(done)
	assert.False(t, killed, "a reaped handle signals nothing and reads nothing")

	// A /proc record whose start time differs from the birth record is a
	// replacement process the kernel reused the pid for: the name it carries
	// is not the launch's and must not override the marker.
	replaced := start("/bin/sleep", "30")
	_, killed = frozenLaunchComm(&launchIdentity{proc: replaced.proc, startTicks: replaced.startTicks + 1000})
	assert.False(t, killed, "a start-time mismatch is a reused pid, not the launch")
}

// TestFrozenLaunchComm_RequiresConfirmedStop pins the confirmation: a stop
// signal being accepted is not the process being stopped, and a name read
// before the stop took could authorize a rollback for a launch that then
// exec'd QEMU. Until the kernel reports state T, the name is not evidence.
func TestFrozenLaunchComm_RequiresConfirmedStop(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	ticks, err := procStartTicks(cmd.Process.Pid)
	require.NoError(t, err)
	launch := &launchIdentity{proc: cmd.Process, startTicks: ticks}

	oldConfirm := launchStopConfirm
	launchStopConfirm = 20 * time.Millisecond
	t.Cleanup(func() { launchStopConfirm = oldConfirm })

	states := []string{"R", "S", "R"}
	oldState := procState
	procState = func(int) (string, error) {
		if len(states) == 0 {
			return "", errors.New("still running")
		}
		s := states[0]
		states = states[1:]
		return s, nil
	}
	t.Cleanup(func() { procState = oldState })

	_, killed := frozenLaunchComm(launch)
	assert.False(t, killed, "a launch that never confirms stopped leaves the decision to the marker")
}
