package vm

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestWrapperExitError_Classification pins the startup-exit classification: a
// wrapper diagnostic on stderr is positive evidence that the failure was
// setpriv's before QEMU exec'd, so the error carries errQEMUNotStarted and
// the UEFI rollback runs; QEMU's own exit codes — whatever they are — stay on
// the may-have-run path, since once setpriv execs, the status belongs to
// QEMU and could belong to a guest that already wrote pending state.
func TestWrapperExitError_Classification(t *testing.T) {
	err := wrapperExitError(127, "setpriv: apply capabilities: Operation not permitted")
	assert.ErrorIs(t, err, errQEMUNotStarted, "a wrapper diagnostic classifies as not-started")
	assert.Contains(t, err.Error(), "exit 127")
	assert.Contains(t, err.Error(), "setpriv: apply capabilities",
		"the wrapper's own diagnostic is embedded in the startup error")

	err = wrapperExitError(1, "setpriv: failed to execute /usr/bin/qemu-system-x86_64: No such file or directory")
	assert.ErrorIs(t, err, errQEMUNotStarted, "an exec failure the wrapper reports classifies as not-started")

	for _, code := range []int{1, 126, 127} {
		err = wrapperExitError(code, "")
		assert.NotErrorIs(t, err, errQEMUNotStarted,
			"exit %d without a wrapper diagnostic belongs to QEMU and keeps the may-have-run path", code)
		assert.Error(t, err)
	}
}

// TestWrapperExitError_ErrorsAs pins that the sentinel survives wrapping by
// the caller's own error chain.
func TestWrapperExitError_ErrorsAs(t *testing.T) {
	err := wrapperExitError(127, "setpriv: apply capabilities: Operation not permitted")
	assert.True(t, errors.Is(errors.Join(errors.New("launch failed"), err), errQEMUNotStarted))
}
