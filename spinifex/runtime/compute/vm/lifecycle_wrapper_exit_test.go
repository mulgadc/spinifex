package vm

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestWrapperExitError_Classification pins the startup-exit classification:
// it rests on whether the guest could have run, not on stderr delivery or
// the exit code. A QMP socket left behind means the exec'd QEMU built its
// management plane — which happens before any vCPU runs — so the guest
// could have, and the may-have-run path keeps every pending write. Without
// a socket no guest can have run, whatever the exit code, and the error
// carries errQEMUNotStarted so the UEFI rollback runs; the wrapper's own
// diagnostic, when the stderr drain caught it, names the cause.
func TestWrapperExitError_Classification(t *testing.T) {
	err := wrapperExitError(127, "setpriv: apply capabilities: Operation not permitted", false)
	assert.ErrorIs(t, err, errQEMUNotStarted, "a wrapper diagnostic on a pre-exec failure classifies as not-started")
	assert.Contains(t, err.Error(), "exit 127")
	assert.Contains(t, err.Error(), "setpriv: apply capabilities",
		"the wrapper's own diagnostic is embedded in the startup error")

	err = wrapperExitError(1, "setpriv: failed to execute /usr/bin/qemu-system-x86_64: No such file or directory", false)
	assert.ErrorIs(t, err, errQEMUNotStarted, "an exec failure the wrapper reports classifies as not-started")

	err = wrapperExitError(1, "", false)
	assert.ErrorIs(t, err, errQEMUNotStarted,
		"no QMP socket means no guest could have run, whatever the exit code")

	for _, code := range []int{1, 126, 127} {
		err = wrapperExitError(code, "", true)
		assert.NotErrorIs(t, err, errQEMUNotStarted,
			"exit %d with a QMP socket belongs to QEMU and keeps the may-have-run path", code)
		assert.Error(t, err)
	}
}

// TestWrapperExitError_ErrorsAs pins that the sentinel survives wrapping by
// the caller's own error chain.
func TestWrapperExitError_ErrorsAs(t *testing.T) {
	err := wrapperExitError(127, "setpriv: apply capabilities: Operation not permitted", false)
	assert.True(t, errors.Is(errors.Join(errors.New("launch failed"), err), errQEMUNotStarted))
}
