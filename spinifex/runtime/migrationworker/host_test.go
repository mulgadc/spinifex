package migrationworker_test

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	mw "github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// execLog records the commands a SystemHost runs.
type execLog struct {
	calls []string
	out   string
	err   error
}

func (e *execLog) exec(_ context.Context, privileged bool, name string, args ...string) ([]byte, error) {
	prefix := "user"
	if privileged {
		prefix = "root"
	}
	e.calls = append(e.calls, prefix+" "+name+" "+strings.Join(args, " "))
	return []byte(e.out), e.err
}

// Only the helper runs with privilege, and only with a verb and a valid run ID.
func TestSystemHostRunsOnlyTheHelperAsRoot(t *testing.T) {
	e := &execLog{}
	h := &mw.SystemHost{Exec: e.exec}

	require.NoError(t, h.Start(t.Context(), testRunID))
	require.NoError(t, h.Stop(t.Context(), testRunID))
	require.NoError(t, h.Clean(t.Context(), testRunID))
	require.Error(t, h.Start(t.Context(), "../etc/passwd00"))
	require.Error(t, h.Stop(t.Context(), "0123456789ABCDEF"))
	require.Error(t, h.Clean(t.Context(), "--what=all000000"))
	require.Error(t, (&mw.Launcher{Host: h}).Clean(t.Context(), "../x"))

	assert.Equal(t, []string{
		"root " + mw.HelperPath + " start " + testRunID,
		"root " + mw.HelperPath + " stop " + testRunID,
		"root " + mw.HelperPath + " clean " + testRunID,
	}, e.calls)

	e.err = errors.New("exit status 2: verb not permitted: clean")
	require.Error(t, (&mw.Launcher{Host: h}).Clean(t.Context(), testRunID), "an older helper fails the clean")
}

func TestSystemHostReadsTheUnit(t *testing.T) {
	for name, tc := range map[string]struct {
		out  string
		want mw.Unit
	}{
		"a running unit": {
			out:  "UID=61234\nControlGroup=/spinifex.slice/x.service\nMainPID=42\nActiveState=active\n",
			want: mw.Unit{UID: 61234, ControlGroup: "/spinifex.slice/x.service", MainPID: 42, ActiveState: "active"},
		},
		"an unset UID": {
			out:  "UID=[not set]\nControlGroup=\nMainPID=0\nActiveState=inactive\n",
			want: mw.Unit{UID: -1, ActiveState: "inactive"},
		},
		"the maximum UID": {out: "UID=4294967295\n", want: mw.Unit{UID: -1}},
	} {
		t.Run(name, func(t *testing.T) {
			e := &execLog{out: tc.out}
			u, err := (&mw.SystemHost{Exec: e.exec}).Unit(t.Context(), testRunID)
			require.NoError(t, err)
			assert.Equal(t, tc.want, u)
			assert.Equal(t, []string{"user systemctl show -p UID -p ControlGroup -p MainPID -p ActiveState -- " +
				mw.UnitName(testRunID)}, e.calls)
		})
	}
}

func TestSystemHostListsOnlyWorkerUnits(t *testing.T) {
	e := &execLog{out: "spinifex-migration-worker@0123456789abcdef.service loaded active running Spinifex migration worker\n" +
		"spinifex-migration-worker@bad.service loaded failed failed x\n" +
		"spinifex-daemon.service loaded active running y\n\n"}
	ids, err := (&mw.SystemHost{Exec: e.exec}).Running(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{testRunID}, ids)
	assert.Equal(t, "user systemctl list-units --all --plain --no-legend --no-pager spinifex-migration-worker@*.service", e.calls[0])

	_, err = (&mw.SystemHost{Exec: (&execLog{err: errors.New("no bus")}).exec}).Running(t.Context())
	require.Error(t, err)
}

func TestSystemHostReadsTheCgroup(t *testing.T) {
	root := t.TempDir()
	h := &mw.SystemHost{CgroupRoot: root}
	cg := "/a.slice/b.service"

	populated, err := h.Populated(cg)
	require.NoError(t, err)
	assert.False(t, populated, "a cgroup that is gone is empty")
	in, err := h.InCgroup(cg, 7)
	require.NoError(t, err)
	assert.False(t, in)

	require.NoError(t, os.MkdirAll(filepath.Join(root, cg), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, cg, "cgroup.events"), []byte("populated 1\nfrozen 0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, cg, "cgroup.procs"), []byte("70\n7\n"), 0o644))
	populated, err = h.Populated(cg)
	require.NoError(t, err)
	assert.True(t, populated)
	in, err = h.InCgroup(cg, 7)
	require.NoError(t, err)
	assert.True(t, in)
	in, err = h.InCgroup(cg, 77)
	require.NoError(t, err)
	assert.False(t, in)

	require.NoError(t, os.WriteFile(filepath.Join(root, cg, "cgroup.events"), []byte("populated 0\n"), 0o644))
	populated, err = h.Populated(cg)
	require.NoError(t, err)
	assert.False(t, populated)

	for _, bad := range []string{"", "/../etc", "/a/../../x"} {
		_, err := h.Populated(bad)
		require.Error(t, err, bad)
		_, err = h.InCgroup(bad, 1)
		require.Error(t, err, bad)
	}
}

// The kernel names the connecting process, with a pidfd that refers to it.
func TestPeerOfReadsTheKernelRecord(t *testing.T) {
	d, err := os.MkdirTemp("", "mwp") //nolint:usetesting // t.TempDir can exceed the socket path limit
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	ln, err := net.Listen("unix", filepath.Join(d, "s"))
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	c, err := net.Dial("unix", filepath.Join(d, "s"))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	s, err := ln.Accept()
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	p, err := mw.PeerOf(s)
	require.NoError(t, err)
	assert.Equal(t, os.Getuid(), p.UID)
	assert.Equal(t, os.Getpid(), p.PID)
	require.GreaterOrEqual(t, p.PIDFD, 0)
	defer func() { _ = unix.Close(p.PIDFD) }()
	require.NoError(t, unix.PidfdSendSignal(p.PIDFD, 0, nil, 0))

	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = tcp.Close() }()
	tc, err := net.Dial("tcp", tcp.Addr().String())
	require.NoError(t, err)
	defer func() { _ = tc.Close() }()
	_, err = mw.PeerOf(tc)
	require.Error(t, err)
}

// A live process of another UID counts as alive although we may not signal
// it; an exited process counts as gone.
func TestPidfdAliveNeedsNoRightToSignal(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may signal every process")
	}
	initFD, err := unix.PidfdOpen(1, 0)
	require.NoError(t, err)
	defer func() { _ = unix.Close(initFD) }()
	require.ErrorIs(t, unix.PidfdSendSignal(initFD, 0, nil, 0), unix.EPERM)
	alive, err := mw.PidfdAlive(initFD)
	require.NoError(t, err)
	assert.True(t, alive)

	cmd := exec.Command("true")
	require.NoError(t, cmd.Start())
	child, err := unix.PidfdOpen(cmd.Process.Pid, 0)
	require.NoError(t, err)
	defer func() { _ = unix.Close(child) }()
	require.NoError(t, cmd.Wait())
	alive, err = mw.PidfdAlive(child)
	require.NoError(t, err)
	assert.False(t, alive)
}

// cleanupHost lists left-over instances and records each stop.
type cleanupHost struct {
	*fakeHost

	ids []string
}

func (h *cleanupHost) Running(context.Context) ([]string, error) { return h.ids, nil }

// A daemon that starts stops the worker units and clears the run directories
// that the one before it left.
func TestCleanupStopsLeftOverWorkers(t *testing.T) {
	root := shortRoot(t)
	other := "fedcba9876543210"
	for _, d := range []string{testRunID, other, "keep"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, d), 0o700))
	}
	h := &cleanupHost{fakeHost: newFakeHost(t, root), ids: []string{testRunID}}

	require.NoError(t, (&mw.Launcher{Root: root, Host: h}).Cleanup(t.Context()))

	assert.Equal(t, []string{"stop " + testRunID}, h.log())
	assert.NoDirExists(t, filepath.Join(root, testRunID))
	assert.NoDirExists(t, filepath.Join(root, other))
	assert.DirExists(t, filepath.Join(root, "keep"), "only run directories are removed")
}

func TestCleanupWithNoRootIsQuiet(t *testing.T) {
	root := filepath.Join(t.TempDir(), "absent")
	h := &cleanupHost{fakeHost: newFakeHost(t, root)}
	require.NoError(t, (&mw.Launcher{Root: root, Host: h}).Cleanup(t.Context()))
}
