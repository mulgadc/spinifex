package qemunbdd_test

// The point of this provider: the same contract suite that covers
// MemoryProvider, run unmodified against an implementation that shares no
// code with viperblock and stores real qcow2 files.

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs/conformance"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs/natsserve"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/nbd"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/qemunbdd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireQEMUTools skips when the host has no qemu, so the suite stays
// runnable on a machine that cannot exercise the real binaries. CI sets
// SPINIFEX_REQUIRE_CONFORMANCE_TOOLS so a runner image that loses qemu fails
// loudly instead of quietly leaving MemoryProvider as the only implementation
// the contract suite judges.
func requireQEMUTools(t testing.TB) {
	t.Helper()
	for _, bin := range []string{"qemu-img", "qemu-nbd", "qemu-io"} {
		if _, err := exec.LookPath(bin); err != nil {
			if os.Getenv("SPINIFEX_REQUIRE_CONFORMANCE_TOOLS") != "" {
				t.Fatalf("%s not installed, but SPINIFEX_REQUIRE_CONFORMANCE_TOOLS is set", bin)
			}
			t.Skipf("%s not installed", bin)
		}
	}
}

// shortTempDir is used instead of t.TempDir because the test name is part of
// that path, and AF_UNIX truncates a socket path at 108 bytes. Real base
// directories are short; only the test names are not.
func shortTempDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "qnbd") //nolint:usetesting // t.TempDir embeds the test name and overflows the 108-byte socket path limit
	require.NoError(t, err)
	t.Cleanup(func() {
		killQEMUNBDUnder(t, dir)
		_ = os.RemoveAll(dir)
	})
	return dir
}

// killQEMUNBDUnder kills every qemu-nbd whose arguments name a path under dir.
// A qemu-nbd started with --fork outlives the test, and an unpublish deletes
// its pid file before the process exits, so /proc is the only full record.
func killQEMUNBDUnder(t testing.TB, dir string) {
	t.Helper()
	names, err := os.ReadDir("/proc")
	require.NoError(t, err)
	for _, entry := range names {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		// One readlink per process is far cheaper than reading every cmdline,
		// so only a process running a qemu-nbd binary has its cmdline read.
		exe, err := os.Readlink(filepath.Join("/proc", entry.Name(), "exe"))
		if err != nil || !strings.HasPrefix(filepath.Base(exe), "qemu-nbd") {
			continue // not ours, not a qemu-nbd, or it exited after the listing
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
		if filepath.Base(args[0]) != "qemu-nbd" || !slices.ContainsFunc(args[1:], func(arg string) bool {
			return strings.HasPrefix(arg, dir+string(filepath.Separator))
		}) {
			continue
		}
		assert.NoError(t, hostprocess.ForceKillProcess(pid, 5*time.Second), "kill qemu-nbd %d left by the test", pid)
	}
}

func newQEMUProvider(t *testing.T) ebsprovider.EBSProvider {
	t.Helper()
	return newQEMUProviderTB(t)
}

func newQEMUProviderTB(t testing.TB) ebsprovider.EBSProvider {
	t.Helper()
	provider, err := qemunbdd.NewProvider(shortTempDir(t))
	require.NoError(t, err)
	return provider
}

// killQEMUExport stops the qemu-nbd serving an export behind the provider's
// back, through the pid file it writes beside the socket, as a crash would.
func killQEMUExport(t *testing.T, published *ebsprovider.PublishedVolume) {
	t.Helper()
	serverType, socketPath, _, _, err := nbd.ParseNBDURI(published.Export.NBD.NBDURI)
	require.NoError(t, err)
	require.Equal(t, "unix", serverType)
	data, err := os.ReadFile(strings.TrimSuffix(socketPath, ".sock") + ".pid")
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	require.NoError(t, hostprocess.ForceKillProcess(pid, 5*time.Second))
}

// shortenExitPoll polls for a stopped qemu-nbd every few milliseconds, as most
// of a test that unpublishes otherwise sleeps in the default poll. The interval
// is process-wide, so a caller must not call t.Parallel.
func shortenExitPoll(t *testing.T) {
	t.Helper()
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
}

func TestQEMUNBDProviderConformance(t *testing.T) {
	shortenExitPoll(t)
	requireQEMUTools(t)
	conformance.RunSuiteWithConfig(t, newQEMUProvider, conformance.SuiteConfig{KillExport: killQEMUExport})
}

// TestQEMUNBDExternalNBDClient checks the half of the boundary our own Go
// client can never check: whether the export we publish is usable by an NBD
// client that knows nothing about this codebase.
func TestQEMUNBDExternalNBDClient(t *testing.T) {
	shortenExitPoll(t)
	requireQEMUTools(t)
	conformance.RunNBDClientSuite(t, newQEMUProvider)
}

// TestQEMUNBDProviderNATSConformance is the swappability claim itself: the
// same wire contract, the same neutral server, a provider with no viperblock
// in it, and a client that cannot tell the difference.
func TestQEMUNBDProviderNATSConformance(t *testing.T) {
	shortenExitPoll(t)
	requireQEMUTools(t)
	conformance.RunSuiteWithConfig(t, func(t *testing.T) ebsprovider.EBSProvider {
		t.Helper()
		_, conn := testutil.StartTestNATS(t)
		stop, err := natsserve.Serve(t.Context(), conn, newQEMUProvider(t), natsserve.Options{})
		require.NoError(t, err)
		t.Cleanup(stop)
		return ebsprovider.NewNATSProvider(conn, 15*time.Second)
	}, conformance.SuiteConfig{KillExport: killQEMUExport})
}

// A test that fails with a volume still published must not leave its forked
// qemu-nbd running once the test's cleanup has run.
func TestQEMUNBDTestCleanupStopsForkedExports(t *testing.T) {
	shortenExitPoll(t)
	requireQEMUTools(t)
	var pid int
	t.Run("publishes and never unpublishes", func(t *testing.T) {
		provider := newQEMUProvider(t)
		ctx := t.Context()
		const volumeID = "vol-left-published"
		_, err := provider.CreateVolume(ctx, ebsprovider.CreateVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 1 << 20}})
		require.NoError(t, err)
		published, err := provider.PublishVolume(ctx, ebsprovider.PublishVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, NodeID: "node-1"})
		require.NoError(t, err)
		_, socketPath, _, _, err := nbd.ParseNBDURI(published.Export.NBD.NBDURI)
		require.NoError(t, err)
		data, err := os.ReadFile(strings.TrimSuffix(socketPath, ".sock") + ".pid")
		require.NoError(t, err)
		pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		require.NoError(t, err)
		require.True(t, hostprocess.ProcessAlive(pid))
	})
	require.NotZero(t, pid)
	assert.True(t, hostprocess.ProcessExited(pid), "qemu-nbd %d outlived the test that started it", pid)
}
