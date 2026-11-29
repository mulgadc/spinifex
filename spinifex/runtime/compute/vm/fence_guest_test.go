package vm

import (
	"os/exec"
	"testing"

	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/require"
)

// stubGuest starts a process the fence can kill and records it as id's QEMU.
func stubGuest(t *testing.T, id string) *exec.Cmd {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	cmd := exec.Command("sleep", "300")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	go func() { _ = cmd.Wait() }()
	require.NoError(t, hostprocess.WritePidFile(id, cmd.Process.Pid))
	return cmd
}
