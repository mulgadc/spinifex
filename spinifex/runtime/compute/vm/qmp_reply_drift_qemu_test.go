package vm

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/stretchr/testify/require"
)

// startProcess runs a helper for one test and kills that PID, and only it,
// at cleanup.
func startProcess(t *testing.T, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
}

// The same late-reply sequence against a real QEMU. blockdev-add of an nbd
// node blocks the monitor until nbdkit's delayed open completes, which is
// longer than the client waits. Set SPINIFEX_QMP_QEMU_TEST=1 to run it.
func TestSendQMPCommand_LateReplyAfterReconnect_RealQEMU(t *testing.T) {
	if os.Getenv("SPINIFEX_QMP_QEMU_TEST") != "1" {
		t.Skip("set SPINIFEX_QMP_QEMU_TEST=1 to run against a real QEMU")
	}
	for _, bin := range []string{"qemu-system-x86_64", "nbdkit"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}

	dir := t.TempDir()
	qmpSock := filepath.Join(dir, "qmp.sock")
	nbdSock := filepath.Join(dir, "nbd.sock")
	startProcess(t, "nbdkit", "-f", "--unix", nbdSock, "--filter=delay", "memory", "1M", "delay-open=3")
	startProcess(t, "qemu-system-x86_64", "-machine", "none", "-nodefaults", "-display", "none",
		"-qmp", "unix:"+qmpSock+",server=on,wait=off")
	require.NoError(t, hostprocess.WaitForUnixSocket(qmpSock, 10*time.Second))
	require.NoError(t, hostprocess.WaitForUnixSocket(nbdSock, 10*time.Second))

	client := handshakeClient(t, qmpSock)
	instance := &VM{ID: "i-real-qemu", QMPClient: client}

	_, err := sendQMPCommandWithTimeout(t.Context(), client, qmp.QMPCommand{
		Execute: "blockdev-add",
		Arguments: map[string]any{
			"driver": "nbd", "node-name": "slow",
			"server": map[string]any{"type": "unix", "path": nbdSock},
		},
	}, instance.ID, 500*time.Millisecond)
	require.Error(t, err, "blockdev-add must outlast the client's wait")
	require.True(t, client.Dead)

	status, err := queryQMPStatus(t.Context(), instance, 10*time.Second)
	require.NoError(t, err, "query-status must not read the late blockdev-add reply")
	require.Equal(t, "running", status.Status)

	status, err = queryQMPStatus(t.Context(), instance, 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, "running", status.Status)
}
