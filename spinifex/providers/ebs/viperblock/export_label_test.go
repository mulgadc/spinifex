package viperblock

//test:in-package — drives the unexported mountVolume and its labeler seam.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/nbd"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/mulgadc/spinifex/spinifex/runtime/host/selinux"
	"github.com/mulgadc/viperblock/viperblock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingLabeler records each relabel, and refuses every one when fail is set.
type recordingLabeler struct {
	mu       sync.Mutex
	sets     map[string]string
	fail     bool
	inactive bool
	started  []string
}

var _ selinux.Labeler = (*recordingLabeler)(nil)

func (r *recordingLabeler) Active() bool { return !r.inactive }
func (r *recordingLabeler) FileLabel(path string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l, ok := r.sets[path]; ok {
		return l, nil
	}
	return "", os.ErrNotExist
}
func (r *recordingLabeler) SetFileLabel(path, label string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return errors.New("relabel refused")
	}
	if r.sets == nil {
		r.sets = map[string]string{}
	}
	r.sets[path] = label
	return nil
}
func (r *recordingLabeler) StartLabelled(cmd *exec.Cmd, label string) error {
	r.mu.Lock()
	r.started = append(r.started, label)
	r.mu.Unlock()
	return cmd.Start()
}

var guestLabel = selinux.ImageLabel(selinux.Pair{Lo: 3, Hi: 7})

// A republish for a new guest gives the running export that guest's label.
func TestMountVolume_AlreadyMountedRelabelsForTheNewGuest(t *testing.T) {
	_, natsURL := setupEmbeddedNATS(t)
	cfg := setupTestConfig(t, natsURL)
	labels := &recordingLabeler{}
	cfg.labeler = labels
	sock := filepath.Join(t.TempDir(), "nbd-vol-label01.sock")
	require.NoError(t, os.WriteFile(sock, nil, 0o600))
	cfg.MountedVolumes = append(cfg.MountedVolumes, MountedVolume{
		Name: "vol-label01", Socket: sock, NBDURI: "nbd+unix:///?socket=" + sock, PID: os.Getpid(),
	})

	resp, err := mountVolume(context.Background(), cfg, nil, "vol-label01", false, guestLabel)
	require.NoError(t, err)
	assert.True(t, resp.Mounted)
	assert.Equal(t, map[string]string{sock: guestLabel}, labels.sets)

	labels.fail = true
	_, err = mountVolume(context.Background(), cfg, nil, "vol-label01", false, guestLabel)
	require.Error(t, err, "an export the guest cannot open is never handed back")
	assert.Len(t, cfg.MountedVolumes, 1, "the running export stays tracked")
}

// A TCP export has no file to label, so a guest that needs a label is refused.
func TestMountVolume_TCPExportCannotCarryALabel(t *testing.T) {
	_, natsURL := setupEmbeddedNATS(t)
	cfg := setupTestConfig(t, natsURL)
	cfg.labeler = &recordingLabeler{}
	cfg.MountedVolumes = append(cfg.MountedVolumes, MountedVolume{
		Name: "vol-label02", NBDURI: "nbd://127.0.0.1:10809", PID: os.Getpid(),
	})
	_, err := mountVolume(context.Background(), cfg, nil, "vol-label02", false, guestLabel)
	require.Error(t, err)

	cfg.NBDTransport = NBDTransportTCP
	opened := 0
	errStop := errors.New("stop at the engine")
	cfg.constructVB = func(context.Context, string) (*viperblock.VB, int, error) {
		opened++
		return nil, 0, errStop
	}
	_, err = mountVolume(context.Background(), cfg, nil, "vol-label03", false, guestLabel)
	require.ErrorContains(t, err, "cannot carry an SELinux label")
	assert.Zero(t, opened, "no engine opens for an export that cannot be labelled")
	_, err = mountVolume(context.Background(), cfg, nil, "vol-label03", false, "")
	require.ErrorIs(t, err, errStop, "without a label the TCP mount goes ahead")
}

// fakeNbdkit puts an nbdkit first on PATH that listens on its --unix socket
// until it is killed, and writes its pid to the returned file.
func fakeNbdkit(t *testing.T) (pidFile string) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is needed to stand in for nbdkit")
	}
	dir := t.TempDir()
	pidFile = filepath.Join(dir, "nbdkit.pid")
	script := `#!/bin/sh
echo $$ > ` + pidFile + `
while [ $# -gt 0 ]; do [ "$1" = --unix ] && sock=$2; shift; done
exec python3 -c 'import socket,sys,time
s=socket.socket(socket.AF_UNIX); s.bind(sys.argv[1]); s.listen(1)
time.sleep(300)' "$sock"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "nbdkit"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return pidFile
}

// shortRuntimeDir sets runtime and NBD socket dirs short enough for a unix
// socket path, which the long test names in t.TempDir() can exceed.
func shortRuntimeDir(t *testing.T) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vbl") //nolint:usetesting // t.TempDir() yields a path too long for the unix socket
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("XDG_RUNTIME_DIR", dir)
	nbd.SetNBDSocketDirForTest(t, dir)
}

// Where sVirt is active, nbdkit starts in its own domain; elsewhere it starts
// with no label change.
func TestMountVolume_StartsNbdkitInItsDomain(t *testing.T) {
	for _, active := range []bool{true, false} {
		t.Run("active "+strconv.FormatBool(active), func(t *testing.T) {
			fakeNbdkit(t)
			shortRuntimeDir(t)
			hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
			_, natsURL := setupEmbeddedNATS(t)
			cfg := setupTestConfig(t, natsURL)
			labels := &recordingLabeler{inactive: !active}
			cfg.labeler = labels
			cfg.exportStopWait = 2 * time.Second
			const volumeName = "vol-label07"
			cfg.constructVB = func(context.Context, string) (*viperblock.VB, int, error) {
				return createTestVBWithState(t, volumeName), 0, nil
			}

			_, err := mountVolume(context.Background(), cfg, nil, volumeName, false, "")
			require.NoError(t, err)
			if active {
				assert.Equal(t, []string{selinux.NBDKitLabel}, labels.started)
			} else {
				assert.Empty(t, labels.started)
			}
			_, err = unmountVolume(context.Background(), cfg, volumeName)
			require.NoError(t, err)
		})
	}
}

// A mount with no label, as an older daemon sends, publishes the export and
// sets no label.
func TestMountVolume_NoLabelSetsNone(t *testing.T) {
	fakeNbdkit(t)
	shortRuntimeDir(t)
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	_, natsURL := setupEmbeddedNATS(t)
	cfg := setupTestConfig(t, natsURL)
	labels := &recordingLabeler{fail: true}
	cfg.labeler = labels
	cfg.exportStopWait = 2 * time.Second
	const volumeName = "vol-label06"
	cfg.constructVB = func(context.Context, string) (*viperblock.VB, int, error) {
		return createTestVBWithState(t, volumeName), 0, nil
	}

	resp, err := mountVolume(context.Background(), cfg, nil, volumeName, false, "")
	require.NoError(t, err)
	assert.True(t, resp.Mounted)
	assert.Empty(t, labels.sets)
	_, err = unmountVolume(context.Background(), cfg, volumeName)
	require.NoError(t, err)
}

// A socket that cannot be labelled is not published: nbdkit is stopped, the
// socket goes, the lease is given back and nothing is registered.
func TestMountVolume_LabelFailureStopsTheNewExport(t *testing.T) {
	pidFile := fakeNbdkit(t)
	shortRuntimeDir(t)
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	_, natsURL := setupEmbeddedNATS(t)
	cfg := setupTestConfig(t, natsURL)
	cfg.labeler = &recordingLabeler{fail: true}
	cfg.exportStopWait = 2 * time.Second
	const volumeName = "vol-label04"
	cfg.constructVB = func(context.Context, string) (*viperblock.VB, int, error) {
		return createTestVBWithState(t, volumeName), 0, nil
	}

	_, err := mountVolume(context.Background(), cfg, nil, volumeName, false, guestLabel)
	require.ErrorContains(t, err, "relabel refused")

	_, mounted := findMountedVolume(cfg, volumeName)
	assert.False(t, mounted)
	socks, _ := filepath.Glob(filepath.Join(nbd.NBDSocketDir(), "nbd-"+volumeName+"-*.sock"))
	assert.Empty(t, socks, "the socket of the failed publish is removed")
	raw, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	var pid int
	_, err = fmt.Sscan(string(raw), &pid)
	require.NoError(t, err)
	assert.False(t, hostprocess.ProcessAlive(pid), "nbdkit of the failed publish is stopped")

	// The lease went back, so the same volume mounts once labelling works.
	cfg.labeler = &recordingLabeler{}
	resp, err := mountVolume(context.Background(), cfg, nil, volumeName, false, guestLabel)
	require.NoError(t, err)
	assert.True(t, resp.Mounted)
	mv, ok := findMountedVolume(cfg, volumeName)
	require.True(t, ok)
	label, err := cfg.labeler.FileLabel(mv.Socket)
	require.NoError(t, err)
	assert.Equal(t, guestLabel, label)
	_, err = unmountVolume(context.Background(), cfg, volumeName)
	require.NoError(t, err)
}

// When the nbdkit of an export that failed its label cannot be killed, the
// export stays registered and the lease stays held, so no other writer opens
// the volume while that nbdkit may still write it.
func TestMountVolume_LabelFailureKeepsTheLeaseWhenTheKillFails(t *testing.T) {
	fakeNbdkit(t)
	shortRuntimeDir(t)
	hostprocess.ShortenProcessExitPollForTest(t, 5*time.Millisecond)
	_, natsURL := setupEmbeddedNATS(t)
	cfg := setupTestConfig(t, natsURL)
	cfg.labeler = &recordingLabeler{fail: true}
	cfg.exportStopWait = 2 * time.Second
	cfg.killNbdkit = func(int, time.Duration) error { return errors.New("kill refused") }
	const volumeName = "vol-label05"
	cfg.constructVB = func(context.Context, string) (*viperblock.VB, int, error) {
		return createTestVBWithState(t, volumeName), 0, nil
	}

	_, err := mountVolume(context.Background(), cfg, nil, volumeName, false, guestLabel)
	require.ErrorContains(t, err, "relabel refused")

	mv, mounted := findMountedVolume(cfg, volumeName)
	require.True(t, mounted, "the entry stays so a retry re-attempts the kill")
	_, held := cfg.leases.currentOwner(t.Context(), volumeName)
	assert.True(t, held, "the lease is not given back while nbdkit may still write")

	cfg.killNbdkit = nil
	_, err = unmountVolume(context.Background(), cfg, volumeName)
	require.NoError(t, err)
	assert.False(t, hostprocess.ProcessAlive(mv.PID))
	_, held = cfg.leases.currentOwner(t.Context(), volumeName)
	assert.False(t, held, "the lease goes back once nbdkit has exited")
}
