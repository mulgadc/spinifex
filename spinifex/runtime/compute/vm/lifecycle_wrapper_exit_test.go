package vm

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestWrapperExitError_Classification pins the startup-exit classification:
// it rests on positive exec-status evidence — the last observed executable
// name was still the wrapper's, or the wrapper's own diagnostic reached us —
// so the error carries errQEMUNotStarted and the UEFI rollback runs. An exit
// that cannot be tied to the wrapper stays on the may-have-run path,
// preserving every pending write, whatever the exit code: QEMU's own socket
// cleanup on a clean post-run exit must not reach the rollback.
func TestWrapperExitError_Classification(t *testing.T) {
	err := wrapperExitError(127, "setpriv: apply capabilities: Operation not permitted", true)
	assert.ErrorIs(t, err, errQEMUNotStarted, "a wrapper diagnostic on a pre-exec failure classifies as not-started")
	assert.Contains(t, err.Error(), "exit 127")
	assert.Contains(t, err.Error(), "setpriv: apply capabilities",
		"the wrapper's own diagnostic is embedded in the startup error")

	err = wrapperExitError(1, "setpriv: failed to execute /usr/bin/qemu-system-x86_64: No such file or directory", true)
	assert.ErrorIs(t, err, errQEMUNotStarted, "an exec failure the wrapper reports classifies as not-started")

	err = wrapperExitError(1, "", true)
	assert.ErrorIs(t, err, errQEMUNotStarted,
		"a process still named setpriv at exit never exec'd QEMU, whatever the exit code")

	for _, code := range []int{1, 126, 127} {
		err = wrapperExitError(code, "", false)
		assert.NotErrorIs(t, err, errQEMUNotStarted,
			"exit %d that cannot be tied to the wrapper keeps the may-have-run path", code)
		assert.Error(t, err)
	}
}

// TestWrapperExitError_ErrorsAs pins that the sentinel survives wrapping by
// the caller's own error chain.
func TestWrapperExitError_ErrorsAs(t *testing.T) {
	err := wrapperExitError(127, "setpriv: apply capabilities: Operation not permitted", true)
	assert.True(t, errors.Is(errors.Join(errors.New("launch failed"), err), errQEMUNotStarted))
}
