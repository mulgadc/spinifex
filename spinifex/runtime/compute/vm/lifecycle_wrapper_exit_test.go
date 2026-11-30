package vm

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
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
