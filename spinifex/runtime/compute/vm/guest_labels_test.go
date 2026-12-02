package vm

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/mulgadc/spinifex/spinifex/runtime/host/selinux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// orderLabeler records each relabel and each labelled start in one ordered
// log, so a test can tell what was labelled before QEMU started.
type orderLabeler struct {
	mu     sync.Mutex
	labels map[string]string
	events []string
	failOn string
}

var _ selinux.Labeler = (*orderLabeler)(nil)

func newOrderLabeler() *orderLabeler { return &orderLabeler{labels: map[string]string{}} }

func (o *orderLabeler) Active() bool { return true }

func (o *orderLabeler) FileLabel(path string) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if l, ok := o.labels[path]; ok {
		return l, nil
	}
	return "", os.ErrNotExist
}

func (o *orderLabeler) SetFileLabel(path, label string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if path == o.failOn {
		return errors.New("relabel refused")
	}
	o.labels[path] = label
	o.events = append(o.events, "set "+path)
	return nil
}

func (o *orderLabeler) StartLabelled(cmd *exec.Cmd, label string) error {
	o.mu.Lock()
	o.events = append(o.events, "start "+label)
	o.mu.Unlock()
	return cmd.Start()
}

func (o *orderLabeler) label(path string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.labels[path]
}

func (o *orderLabeler) log() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.events...)
}

// guestLabelFixture is a direct-boot manager whose guests run under sVirt with
// a recording labeller. No process carries a pair in its /proc.
type guestLabelFixture struct {
	m       *Manager
	labels  *orderLabeler
	alloc   *selinux.Allocator
	runDir  string
	dataDir string
	nbdDir  string
}

func newGuestLabelFixture(t *testing.T) *guestLabelFixture {
	t.Helper()
	m := directBootManager(t, &fakeNetworkPlumber{})
	f := &guestLabelFixture{
		m:       m,
		labels:  newOrderLabeler(),
		runDir:  hostprocess.RuntimeDir(),
		dataDir: t.TempDir(),
		nbdDir:  shortTempDir(t),
	}
	f.alloc = newGuestLabels(f.labels, f.runDir, f.dataDir, t.TempDir(), f.nbdDir, filepath.Join(t.TempDir(), "none"))
	m.deps.GuestLabels = f.alloc
	return f
}

// shortTempDir is a temporary directory short enough for a unix socket path.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "svt") //nolint:usetesting // t.TempDir() yields a path too long for the unix socket
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// labelledExport serves a unix NBD export that its provider labelled for p.
func (f *guestLabelFixture) labelledExport(t *testing.T, name string, p selinux.Pair) EBSRequest {
	t.Helper()
	sock := filepath.Join(f.nbdDir, "nbd-"+name+".sock")
	l, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	if p != (selinux.Pair{}) {
		require.NoError(t, f.labels.SetFileLabel(sock, selinux.ImageLabel(p)))
	}
	return EBSRequest{Name: name, NBDURI: "nbd+unix:///?socket=" + sock}
}

// guestInstance is a direct-boot instance with a fw_cfg blob of its own.
func (f *guestLabelFixture) guestInstance(t *testing.T, id string, requests ...EBSRequest) *VM {
	t.Helper()
	instance := directBootInstance(id, requests...)
	blob := filepath.Join(f.runDir, "fwcfg-"+id+"-netcfg.tmp")
	require.NoError(t, os.WriteFile(blob, []byte("NIC0_DHCP=1\n"), 0o600))
	instance.Config.FwCfg = []FwCfgEntry{{Name: "opt/spinifex/netcfg", File: blob}}
	return instance
}

func indexOf(events []string, want string) int {
	for i, e := range events {
		if e == want {
			return i
		}
	}
	return -1
}

func TestStartQEMU_LabelsEveryGuestFileBeforeQEMUStarts(t *testing.T) {
	f := newGuestLabelFixture(t)
	launches := withFakeQEMU(t)
	const id = "i-svirt-order"
	p, err := f.alloc.Allocate(id)
	require.NoError(t, err)
	instance := f.guestInstance(t, id, f.labelledExport(t, "vol-a", p))

	require.NoError(t, f.m.startQEMU(instance))
	require.Len(t, launches(), 1)

	dir, err := hostprocess.GuestDir(id)
	require.NoError(t, err)
	events := f.labels.log()
	start := indexOf(events, "start "+selinux.ProcessLabel(p))
	require.NotEqual(t, -1, start, "QEMU starts in svirt_t at the guest's pair: %v", events)
	for _, path := range []string{dir, instance.Config.ConsoleLogPath, instance.Config.FwCfg[0].File} {
		at := indexOf(events, "set "+path)
		require.NotEqual(t, -1, at, "%s is labelled", path)
		assert.Less(t, at, start, "%s is labelled before QEMU starts", path)
	}
	assert.Equal(t, selinux.RunDirLabel(p), f.labels.label(dir))
	assert.Equal(t, selinux.ImageLabel(p), f.labels.label(instance.Config.ConsoleLogPath))
	assert.Equal(t, selinux.ImageLabel(p), f.labels.label(instance.Config.FwCfg[0].File))

	// The files QEMU creates are in the labelled directory, so they take its pair.
	for _, path := range []string{instance.Config.PIDFile, instance.Config.QMPSocket, instance.Config.TelemetryQMPSocket} {
		assert.Equal(t, dir, filepath.Dir(path))
	}
	_, err = os.Stat(instance.Config.ConsoleLogPath)
	require.NoError(t, err, "the console log exists before QEMU opens it")
}

func TestStartQEMU_LabelErrorNeverStartsQEMU(t *testing.T) {
	cases := map[string]func(f *guestLabelFixture, t *testing.T, p selinux.Pair) *VM{
		"fw_cfg blob refused": func(f *guestLabelFixture, t *testing.T, p selinux.Pair) *VM {
			instance := f.guestInstance(t, "i-svirt-fail")
			f.labels.failOn = instance.Config.FwCfg[0].File
			return instance
		},
		"export not labelled by its provider": func(f *guestLabelFixture, t *testing.T, p selinux.Pair) *VM {
			return f.guestInstance(t, "i-svirt-fail", f.labelledExport(t, "vol-b", selinux.Pair{}))
		},
		"export labelled for another guest": func(f *guestLabelFixture, t *testing.T, p selinux.Pair) *VM {
			other := selinux.Pair{Lo: p.Lo, Hi: p.Hi + 1}
			if other.Hi > 1023 {
				other = selinux.Pair{Lo: 0, Hi: 1}
			}
			return f.guestInstance(t, "i-svirt-fail", f.labelledExport(t, "vol-c", other))
		},
		"TCP export": func(f *guestLabelFixture, t *testing.T, p selinux.Pair) *VM {
			return f.guestInstance(t, "i-svirt-fail", EBSRequest{Name: "vol-d", NBDURI: nbdListener(t)})
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			f := newGuestLabelFixture(t)
			launches := withFakeQEMU(t)
			p, err := f.alloc.Allocate("i-svirt-fail")
			require.NoError(t, err)
			instance := build(f, t, p)

			err = f.m.startQEMU(instance)
			require.ErrorIs(t, err, errQEMUNotStarted)
			assert.Empty(t, launches(), "QEMU never runs")
			for _, e := range f.labels.log() {
				assert.NotContains(t, e, "start ", "QEMU never runs, labelled or not")
			}
		})
	}
}

// Under sVirt a guest never starts unconfined, so one with no pair is refused.
func TestStartQEMU_GuestWithNoPairIsRefused(t *testing.T) {
	f := newGuestLabelFixture(t)
	launches := withFakeQEMU(t)

	err := f.m.startQEMU(f.guestInstance(t, "i-svirt-none"))
	require.ErrorIs(t, err, errQEMUNotStarted)
	assert.Empty(t, launches())
	assert.Empty(t, f.labels.log())
}

// Where sVirt is inactive, guests start with no label in the same layout.
func TestStartQEMU_InactiveHostUsesTheGuestDirWithNoLabel(t *testing.T) {
	m := directBootManager(t, &fakeNetworkPlumber{})
	launches := withFakeQEMU(t)
	instance := directBootInstance("i-plain")

	require.NoError(t, m.startQEMU(instance))
	require.Len(t, launches(), 1)
	dir, err := hostprocess.GuestDir(instance.ID)
	require.NoError(t, err)
	for _, path := range []string{instance.Config.PIDFile, instance.Config.QMPSocket, instance.Config.TelemetryQMPSocket} {
		assert.Equal(t, dir, filepath.Dir(path))
	}
	t.Cleanup(func() { _ = os.Remove(instance.Config.QMPSocket) })
}

func TestStartQEMU_RetiresTheFlatPidfile(t *testing.T) {
	f := newGuestLabelFixture(t)
	withFakeQEMU(t)
	const id = "i-svirt-flat"
	exited := exec.Command("true")
	require.NoError(t, exited.Run())
	require.NoError(t, hostprocess.WritePidFile(id, exited.Process.Pid))
	_, err := f.alloc.Allocate(id)
	require.NoError(t, err)

	require.NoError(t, f.m.startQEMU(f.guestInstance(t, id)))
	_, err = os.Stat(filepath.Join(f.runDir, id+".pid"))
	assert.ErrorIs(t, err, os.ErrNotExist, "a lookup must not fall back to the old pidfile")
	pid, err := hostprocess.ReadGuestPid(id)
	require.NoError(t, err)
	assert.NotEqual(t, exited.Process.Pid, pid)
}

// After QEMU exits, the guest directory goes and each file it kept is closed
// before its pair can be given out again.
func TestRetireGuest_ClosesKeptFilesAndRemovesTheGuestDir(t *testing.T) {
	f := newGuestLabelFixture(t)
	withFakeQEMU(t)
	const id = "i-svirt-retire"
	p, err := f.alloc.Allocate(id)
	require.NoError(t, err)
	instance := f.guestInstance(t, id)
	varsDir := filepath.Join(f.dataDir, uefiStoreDirName, id)
	require.NoError(t, os.MkdirAll(varsDir, 0o700))
	vars := filepath.Join(varsDir, uefiVarsFileName)
	require.NoError(t, os.WriteFile(vars, make([]byte, 16), 0o600))
	instance.Config.Drives = append(instance.Config.Drives, Drive{File: vars, Format: "raw", If: "pflash", Unit: 1})
	require.NoError(t, f.m.startQEMU(instance))
	dir, err := hostprocess.GuestDir(id)
	require.NoError(t, err)
	assert.Equal(t, selinux.ImageLabel(p), f.labels.label(vars))
	assert.Equal(t, selinux.UEFIDirLabel, f.labels.label(varsDir))

	// The fake QEMU exits once its QMP socket goes.
	pid, err := hostprocess.ReadGuestPid(id)
	require.NoError(t, err)
	require.NoError(t, os.Remove(instance.Config.QMPSocket))
	require.NoError(t, hostprocess.WaitForProcessExit(pid, 5e9))
	f.m.retireGuest(id)

	_, err = os.Stat(dir)
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, held := f.alloc.Held(id)
	assert.False(t, held)
	for _, path := range []string{instance.Config.ConsoleLogPath, instance.Config.FwCfg[0].File, vars} {
		typ, _, ok := selinux.ParseLabel(f.labels.label(path))
		assert.False(t, ok, "%s keeps no pair", path)
		assert.Equal(t, selinux.ImageType, typ)
		assert.Contains(t, f.labels.label(path), selinux.ClosedLevel)
	}
}

// A QEMU that has not exited keeps its directory; its pair stays in use
// through /proc, not through the reservation.
func TestRetireGuest_KeepsTheDirOfALiveQEMU(t *testing.T) {
	f := newGuestLabelFixture(t)
	withFakeQEMU(t)
	const id = "i-svirt-live"
	_, err := f.alloc.Allocate(id)
	require.NoError(t, err)
	instance := f.guestInstance(t, id)
	require.NoError(t, f.m.startQEMU(instance))
	t.Cleanup(func() { _ = os.Remove(instance.Config.QMPSocket) })

	f.m.retireGuest(id)
	dir, err := hostprocess.GuestDir(id)
	require.NoError(t, err)
	_, err = os.Stat(instance.Config.QMPSocket)
	assert.NoError(t, err, "the live guest keeps its sockets in %s", dir)
}

// Neither retiring a guest nor launching it again removes the pidfile of a
// QEMU that is not proven gone, because that pidfile is the only proof of exit.
func TestGuestDir_KeepsThePidfileWhenExitIsNotProven(t *testing.T) {
	cases := map[string]struct {
		content string
		probe   error
	}{
		"malformed pidfile":               {content: "not-a-pid\n", probe: syscall.ESRCH},
		"process of another user (EPERM)": {content: "4242\n", probe: syscall.EPERM},
		"live process":                    {content: "4242\n", probe: nil},
	}
	for name, tc := range cases {
		t.Run(name+"/retire", func(t *testing.T) {
			f := newGuestLabelFixture(t)
			t.Cleanup(hostprocess.SetSignalProbe(func(int) error { return tc.probe }))
			const id = "i-svirt-unproven"
			_, err := f.alloc.Allocate(id)
			require.NoError(t, err)
			pidFile := writeGuestPidfile(t, id, tc.content)

			f.m.retireGuest(id)

			_, err = os.Stat(pidFile)
			assert.NoError(t, err, "the pidfile survives")
			_, held := f.alloc.Held(id)
			assert.False(t, held, "the reservation goes; the live process keeps the pair in use")
		})
		t.Run(name+"/relaunch", func(t *testing.T) {
			f := newGuestLabelFixture(t)
			t.Cleanup(hostprocess.SetSignalProbe(func(int) error { return tc.probe }))
			const id = "i-svirt-unproven"
			pidFile := writeGuestPidfile(t, id, tc.content)

			require.Error(t, f.m.prepareGuestDir(id, selinux.Pair{}, false))

			_, err := os.Stat(pidFile)
			assert.NoError(t, err, "the pidfile survives")
		})
		t.Run(name+"/relaunch with a flat pidfile", func(t *testing.T) {
			f := newGuestLabelFixture(t)
			t.Cleanup(hostprocess.SetSignalProbe(func(int) error { return tc.probe }))
			const id = "i-svirt-flat-unproven"
			pidFile := filepath.Join(f.runDir, id+".pid")
			require.NoError(t, os.WriteFile(pidFile, []byte(tc.content), 0o600))

			require.Error(t, f.m.prepareGuestDir(id, selinux.Pair{}, false))

			_, err := os.Stat(pidFile)
			assert.NoError(t, err, "the flat pidfile survives")
		})
	}
	t.Run("process proven gone", func(t *testing.T) {
		f := newGuestLabelFixture(t)
		t.Cleanup(hostprocess.SetSignalProbe(func(int) error { return syscall.ESRCH }))
		const id = "i-svirt-gone"
		pidFile := writeGuestPidfile(t, id, "4242\n")

		require.NoError(t, f.m.prepareGuestDir(id, selinux.Pair{}, false))
		_, err := os.Stat(pidFile)
		require.ErrorIs(t, err, os.ErrNotExist, "a relaunch clears the old directory")

		pidFile = writeGuestPidfile(t, id, "4242\n")
		f.m.retireGuest(id)
		_, err = os.Stat(filepath.Dir(pidFile))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}

// writeGuestPidfile writes a QEMU pidfile in the guest's runtime directory.
func writeGuestPidfile(t *testing.T, id, content string) string {
	t.Helper()
	dir, err := hostprocess.GuestDir(id)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	pidFile := filepath.Join(dir, id+".pid")
	require.NoError(t, os.WriteFile(pidFile, []byte(content), 0o600))
	return pidFile
}

func TestAttachVolume_LabelsTheExportBeforeBlockdevAdd(t *testing.T) {
	for _, providerLabels := range []bool{true, false} {
		t.Run("provider labels "+strconv.FormatBool(providerLabels), func(t *testing.T) {
			labels := newOrderLabeler()
			alloc := selinux.NewAllocator(labels, filepath.Join(t.TempDir(), "l"), t.TempDir(), nil)
			p, err := alloc.Allocate("i-1")
			require.NoError(t, err)
			recorder := &qmpRecorder{}
			qmpClient, cancel := newMockQMPClient(t, func(cmd qmp.QMPCommand) map[string]any {
				recorder.record(cmd)
				return nil
			})
			defer cancel()
			mounter := &labellingMounter{
				fakeVolumeMounter: &fakeVolumeMounter{mountOneBlockDevice: "/dev/sdx", mountOneBlockSize: 1 << 30},
				labels:            labels, enabled: providerLabels,
			}
			m, _ := attachVolumeRunningInstance(t, qmpClient, mounter)
			m.deps.GuestLabels = alloc

			_, err = m.AttachVolume(t.Context(), "i-1", "vol-1", "/dev/sdf")

			assert.Equal(t, selinux.ImageLabel(p), mounter.gotLabel, "the mount request carries the guest's label")
			if providerLabels {
				require.NoError(t, err)
				assert.Contains(t, recorder.executes(), "blockdev-add")
				return
			}
			require.Error(t, err)
			assert.NotContains(t, recorder.executes(), "blockdev-add", "QEMU never opens an unlabelled export")
			assert.Equal(t, []string{"vol-1"}, mounter.unmountedOne)
		})
	}
}

// labellingMounter labels the block export with the request's label, as an
// EBS provider does, when enabled.
type labellingMounter struct {
	*fakeVolumeMounter

	labels   *orderLabeler
	enabled  bool
	gotLabel string
}

func (l *labellingMounter) MountOne(ctx context.Context, accountID string, req *EBSRequest) error {
	l.gotLabel = req.ExportLabel
	if err := l.fakeVolumeMounter.MountOne(ctx, accountID, req); err != nil {
		return err
	}
	if l.enabled {
		return l.labels.SetFileLabel(req.BlockDevice, req.ExportLabel)
	}
	return nil
}

// A daemon restart finds the guest running at its pair. The pair stays held
// for that guest, so a hot-attach labels for it and no other guest gets it.
func TestReconnect_AdoptsTheLivePair(t *testing.T) {
	labels := newOrderLabeler()
	proc := t.TempDir()
	p := selinux.Pair{Lo: 4, Hi: 9}
	attr := filepath.Join(proc, "4242", "attr")
	require.NoError(t, os.MkdirAll(attr, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(attr, "current"), []byte(selinux.ProcessLabel(p)+"\x00"), 0o644))
	alloc := selinux.NewAllocator(labels, filepath.Join(t.TempDir(), "l"), proc, nil)
	m := NewManagerWithDeps(Deps{GuestLabels: alloc})

	m.adoptGuestPair("i-live", 4242)

	assert.Equal(t, selinux.ImageLabel(p), m.exportLabel("i-live"))
	require.NoError(t, os.RemoveAll(filepath.Join(proc, "4242")))
	for range 50 {
		got, err := alloc.Allocate("i-new")
		require.NoError(t, err)
		assert.NotEqual(t, p, got, "the adopted pair stays held after its process is gone")
	}
}

// launch gives the guest a pair before the volumes mount, and gives it back
// when the launch fails before QEMU starts.
func TestLaunch_PairIsAssignedBeforeMountAndReleasedOnEarlyFailure(t *testing.T) {
	f := newGuestLabelFixture(t)
	launches := withFakeQEMU(t)
	var mountLabel string
	mounter := &fakeVolumeMounter{mountErr: errors.New("backend down")}
	mounter.onMount = func(v *VM) {
		v.EBSRequests.Mu.Lock()
		mountLabel = v.EBSRequests.Requests[0].ExportLabel
		v.EBSRequests.Mu.Unlock()
	}
	f.m.deps.VolumeMounter = mounter
	instance := f.guestInstance(t, "i-svirt-launch", EBSRequest{Name: "vol-f"})
	instance.Status = StatePending
	instance.Instance = &ec2.Instance{}
	f.m.Insert(instance)

	err := f.m.launch(t.Context(), instance, &uefiPrecheck{})

	require.Error(t, err)
	assert.Empty(t, launches())
	typ, _, ok := selinux.ParseLabel(mountLabel)
	assert.True(t, ok, "the mount request carries a pair")
	assert.Equal(t, selinux.ImageType, typ)
	_, held := f.alloc.Held(instance.ID)
	assert.False(t, held, "a launch that never started QEMU gives its pair back")
}

// The startup sweep closes a stopped guest's files before any guest starts.
func TestRestore_SweepsBeforeAnyGuestStarts(t *testing.T) {
	f := newGuestLabelFixture(t)
	console := filepath.Join(f.runDir, "console-i-old.log")
	require.NoError(t, os.WriteFile(console, nil, 0o600))
	require.NoError(t, f.labels.SetFileLabel(console, selinux.ImageLabel(selinux.Pair{Lo: 1, Hi: 2})))
	f.m.deps.ConsumeCleanShutdownMarker = func() bool { return true }

	f.m.Restore()

	assert.Contains(t, f.labels.label(console), selinux.ClosedLevel)
}

// A directory of the inventory that cannot be read fails the allocation and
// the sweep, so a file in it never lets its pair go to another guest.
func TestGuestLabels_UnreadableInventoryDirectoryFailsAllocation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory with no permissions")
	}
	f := newGuestLabelFixture(t)
	dir, err := hostprocess.GuestDir("i-kept")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	guests := filepath.Dir(dir)
	require.NoError(t, os.Chmod(guests, 0))
	t.Cleanup(func() { _ = os.Chmod(guests, 0o700) })

	_, err = f.alloc.Allocate("i-new")
	require.ErrorIs(t, err, os.ErrPermission)
	require.ErrorIs(t, f.alloc.Sweep(), os.ErrPermission)
	_, held := f.alloc.Held("i-new")
	assert.False(t, held)

	require.NoError(t, os.Chmod(guests, 0o700))
	_, err = f.alloc.Allocate("i-new")
	require.NoError(t, err)
}

// A guest pidfile naming a live process that the scan cannot see stops the
// startup sweep, so the files of a QEMU hidden from /proc keep their pair.
func TestRestore_SweepKeepsTheFilesOfAHiddenQEMU(t *testing.T) {
	f := newGuestLabelFixture(t)
	const id = "i-hidden"
	console := filepath.Join(f.runDir, "console-"+id+".log")
	require.NoError(t, os.WriteFile(console, nil, 0o600))
	guestLabel := selinux.ImageLabel(selinux.Pair{Lo: 1, Hi: 2})
	require.NoError(t, f.labels.SetFileLabel(console, guestLabel))
	pidFile := writeGuestPidfile(t, id, strconv.Itoa(os.Getpid())+"\n")
	f.m.deps.ConsumeCleanShutdownMarker = func() bool { return true }

	f.m.Restore()
	assert.Equal(t, guestLabel, f.labels.label(console), "a live process the scan missed keeps its files")

	require.NoError(t, os.Remove(pidFile))
	require.NoError(t, f.m.deps.GuestLabels.Sweep())
	assert.Contains(t, f.labels.label(console), selinux.ClosedLevel, "with no pidfile, the file is closed")
}

func TestPidFileOwners_ReadsGuestDirsAndTheFlatPath(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", root)
	require.NoError(t, hostprocess.WritePidFile("i-old", 101))
	dir, err := hostprocess.GuestDir("i-new")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "i-new.pid"), []byte("202\n"), 0o600))

	assert.Equal(t, map[int]string{101: "i-old", 202: "i-new"}, pidFileOwners(root))
}

// A labelling failure on the start of an instance that has run before fails
// before QEMU starts, and the failure path keeps the instance and its volumes.
func TestLaunch_LabelFailureOnAStartedBeforeInstanceKeepsItsVolumes(t *testing.T) {
	m, _, mounter, cleaner, rt := shutdownTestManager(t)
	f := &guestLabelFixture{m: m, labels: newOrderLabeler(), runDir: hostprocess.RuntimeDir(), dataDir: t.TempDir(), nbdDir: shortTempDir(t)}
	f.alloc = selinux.NewAllocator(f.labels, filepath.Join(f.runDir, "svirt.lock"), t.TempDir(), nil)
	m.deps.GuestLabels = f.alloc
	m.deps.InstanceTypes = fakeInstanceTypeResolver{"t3.nano": {Architecture: "x86_64", VCPUs: 1, MemoryMiB: 512}}
	m.deps.NetworkPlumber = &fakeNetworkPlumber{}
	launches := withFakeQEMU(t)
	instance := f.guestInstance(t, "i-svirt-restart")
	instance.Status = StatePending
	instance.AccountID = "111122223333"
	instance.Instance = &ec2.Instance{}
	f.labels.failOn = instance.Config.FwCfg[0].File
	m.Insert(instance)

	err := m.launch(t.Context(), instance, &uefiPrecheck{})
	require.ErrorIs(t, err, errQEMUNotStarted)
	assert.Empty(t, launches())
	assert.Equal(t, []string{instance.ID}, mounter.mounted)

	errored := rt.waitFor(instance.ID, StateError)
	m.MarkFailed(t.Context(), instance, "launch_failed")
	select {
	case <-errored:
	case <-time.After(markFailedDeadline):
		t.Fatalf("the instance did not settle within %s", markFailedDeadline)
	}
	assert.NotEqual(t, StateTerminated, m.Status(instance))
	cleaner.mu.Lock()
	defer cleaner.mu.Unlock()
	assert.Empty(t, cleaner.deleteVolumes, "a started-before instance keeps its volumes")
}

// A crashed guest gives up its pair and its runtime directory, so a restart
// allocates a new pair.
func TestHandleCrash_RetiresTheGuest(t *testing.T) {
	f := newGuestLabelFixture(t)
	const id = "i-crashed"
	_, err := f.alloc.Allocate(id)
	require.NoError(t, err)
	dir, err := hostprocess.GuestDir(id)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	exited := exec.Command("true")
	require.NoError(t, exited.Run())
	require.NoError(t, hostprocess.WritePidFileTo(dir, id, exited.Process.Pid))
	instance := &VM{ID: id, Status: StateRunning}
	f.m.Insert(instance)

	f.m.HandleCrash(instance, errors.New("qemu crashed"))

	_, held := f.alloc.Held(id)
	assert.False(t, held, "a crashed guest keeps no pair")
	assert.NoDirExists(t, dir, "a crashed guest keeps no runtime directory")
}
