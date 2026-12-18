package vm

import (
	"os/exec"
	"testing"
	"time"

	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/require"
)

// stubGuest starts a process the fence can kill and records it as id's QEMU.
func stubGuest(t *testing.T, id string) *exec.Cmd {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	cmd := exec.Command("sleep", "300")
	require.NoError(t, cmd.Start())
	// One reaper, so ProcessExited sees the kill and cleanup does not race a second Wait.
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })
	require.NoError(t, hostprocess.WritePidFile(id, cmd.Process.Pid))
	return cmd
}
