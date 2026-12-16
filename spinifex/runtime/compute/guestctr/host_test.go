// unexported hostEnv, which these tests fill with a fake host.
//
//test:in-package — the root-only host steps are reached only through the
package guestctr

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const testID = "i-0123456789abcdef0"

// fakeHost records each host change and keeps a mount table that the
// hostEnv reads back through its mountinfo file.
type fakeHost struct {
	t         *testing.T
	env       hostEnv
	calls     []string
	mounts    []string
	failRun   map[string]error // keyed by command prefix
	failUmnt  map[string]error // keyed by mount point
	blkid     map[string]string
	holderOff bool
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	root := t.TempDir()
	f := &fakeHost{t: t, failRun: map[string]error{}, failUmnt: map[string]error{}, blkid: map[string]string{}}
	dir := func(name string) string {
		d := filepath.Join(root, name)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}
	cgroup := dir("cgroup")
	// cgroupfs has this file already; os.WriteFile would create it mode 0.
	if err := os.WriteFile(filepath.Join(cgroup, "cgroup.subtree_control"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// The cgroup root as on a freshly booted host: systemd enables only cpu,
	// memory and pids for its children.
	for name, v := range map[string]string{"cgroup.controllers": allControllers, "cgroup.subtree_control": "cpu memory pids"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	nbdDir := t.TempDir()

	f.env = hostEnv{
		stateRoot:        filepath.Join(root, "state"),
		netnsDir:         filepath.Join(root, "netns"),
		cgroupParent:     cgroup,
		nbdSocketDir:     nbdDir,
		daemonRuntimeDir: dir("run"),
		sysBlock:         dir("sys-block"),
		mountInfo:        filepath.Join(root, "mountinfo"),
		runc:             "runc",
		run:              f.run,
		output:           f.output,
		mount:            f.mount,
		unmount:          f.unmount,
		chown: func(path string, uid, gid int) error {
			f.calls = append(f.calls, fmt.Sprintf("chown %s %d:%d", path, uid, gid))
			return nil
		},
		writeCgroup: f.writeCgroup,
		spawnNSHolder: func(uint32) (int, func(), error) {
			return 4242, func() { f.holderOff = true }, nil
		},
		charDevice: func(path string) (int64, int64, error) {
			return 195, int64(len(path)), nil
		},
	}
	f.writeMountInfo()
	return f
}

const allControllers = "cpuset cpu io memory hugetlb pids rdma misc"

// writeCgroup applies the kernel rule for cgroup.subtree_control: a write of
// +X fails with ENOENT unless the cgroup itself has X available.
func (f *fakeHost) writeCgroup(path, value string) error {
	dir := filepath.Dir(path)
	available := readFields(f.t, filepath.Join(filepath.Dir(dir), "cgroup.subtree_control"))
	if dir == f.cgroupRoot() {
		available = readFields(f.t, filepath.Join(dir, "cgroup.controllers"))
	}
	enabled := readFields(f.t, path)
	for c := range strings.FieldsSeq(value) {
		name := strings.TrimPrefix(c, "+")
		if !slices.Contains(available, name) {
			return &os.PathError{Op: "write", Path: path, Err: unix.ENOENT}
		}
		if !slices.Contains(enabled, name) {
			enabled = append(enabled, name)
		}
	}
	return os.WriteFile(path, []byte(strings.Join(enabled, " ")), 0o644)
}

func (f *fakeHost) cgroupRoot() string { return filepath.Dir(f.env.cgroupParent) }

func readFields(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

func (f *fakeHost) addMount(mp string) {
	f.mounts = append(f.mounts, mp)
	f.writeMountInfo()
}

func (f *fakeHost) writeMountInfo() {
	var b strings.Builder
	for i, mp := range f.mounts {
		fmt.Fprintf(&b, "%d 1 0:%d / %s rw - ext4 /dev/x rw\n", 100+i, i, mp)
	}
	if err := os.WriteFile(f.env.mountInfo, []byte(b.String()), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeHost) run(name string, args ...string) error {
	call := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, call)
	for prefix, err := range f.failRun {
		if strings.HasPrefix(call, prefix) {
			return err
		}
	}
	if name == "mount" {
		f.addMount(args[len(args)-1])
	}
	return nil
}

func (f *fakeHost) output(name string, args ...string) ([]byte, error) {
	dev := args[len(args)-1]
	out, ok := f.blkid[dev]
	if !ok {
		return nil, errors.New("blkid: no file system")
	}
	return []byte(out), nil
}

func (f *fakeHost) mount(source, target, _ string, flags uintptr, _ string) error {
	if flags&unix.MS_PRIVATE != 0 {
		f.calls = append(f.calls, "private "+target)
		return nil
	}
	f.calls = append(f.calls, "bind "+source+" "+target)
	f.addMount(target)
	return nil
}

func (f *fakeHost) unmount(target string, flags int) error {
	f.calls = append(f.calls, fmt.Sprintf("umount %s %d", target, flags))
	if err := f.failUmnt[target]; err != nil {
		return err
	}
	f.mounts = slices.DeleteFunc(f.mounts, func(mp string) bool { return mp == target })
	f.writeMountInfo()
	return nil
}

// addNBD adds /sys/block/<dev> with a size, and a pid file when busy.
func (f *fakeHost) addNBD(dev, size string, busy bool) {
	d := filepath.Join(f.env.sysBlock, dev)
	if err := os.MkdirAll(d, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "size"), []byte(size+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	if busy {
		if err := os.WriteFile(filepath.Join(d, "pid"), []byte("1\n"), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
}

// addPartition adds a partition of dev with a size and the blkid output for it.
func (f *fakeHost) addPartition(dev, part string, sectors int, blkid string) {
	d := filepath.Join(f.env.sysBlock, dev, part)
	if err := os.MkdirAll(d, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "size"), fmt.Appendf(nil, "%d\n", sectors), 0o644); err != nil {
		f.t.Fatal(err)
	}
	if blkid != "" {
		f.blkid["/dev/"+part] = blkid
	}
}

func (f *fakeHost) listenNBD(name string) string {
	path := filepath.Join(f.env.nbdSocketDir, name)
	l, err := net.Listen("unix", path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = l.Close() })
	return path
}

func (f *fakeHost) index(call string) int {
	f.t.Helper()
	i := slices.Index(f.calls, call)
	if i < 0 {
		f.t.Fatalf("no call %q in:\n%s", call, strings.Join(f.calls, "\n"))
	}
	return i
}

func hostParams() Params {
	return Params{
		InstanceID:  testID,
		CPUs:        []int{0},
		MemoryBytes: 2 << 30,
		UIDBase:     UIDBaseFor(testID),
		Hostname:    "ip-172-31-0-6",
		NBDSocket:   "vol-1.sock",
		VethPeer:    VethPeerName(testID),
		MAC:         "02:00:00:aa:bb:cc",
		MTU:         1500,
		SMBIOSUUID:  "ec2a1b2c-0000-1111-2222-333344445555",
	}
}

// readyHost is a fake host on which Prepare can succeed: params written, a
// listening NBD socket, nbd0 busy, nbd1 free with an ext4 root partition,
// and a CDI spec.
func readyHost(t *testing.T) (*fakeHost, Params) {
	t.Helper()
	f := newFakeHost(t)
	p := hostParams()
	if err := WriteParams(f.env.daemonRuntimeDir, p); err != nil {
		t.Fatal(err)
	}
	f.listenNBD(p.NBDSocket)
	f.addNBD("nbd0", "0", true)
	f.addNBD("nbd1", "0", false)
	f.addPartition("nbd1", "nbd1p1", 2048, "TYPE=vfat\nPART_ENTRY_TYPE=C12A7328-F81F-11D2-BA4B-00A0C93EC93B\n")
	f.addPartition("nbd1", "nbd1p2", 8<<20, "TYPE=ext4\nLABEL=cloudimg-rootfs\n")
	cdi := filepath.Join(t.TempDir(), "nvidia.yaml")
	spec := "kind: nvidia.com/gpu\ncontainerEdits:\n  deviceNodes:\n  - path: /dev/nvidiactl\ndevices:\n- name: all\n  containerEdits:\n    deviceNodes:\n    - path: /dev/nvidia0\n"
	if err := os.WriteFile(cdi, []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	f.env.cdiPaths = []string{filepath.Join(t.TempDir(), "missing.yaml"), cdi}
	return f, p
}

func TestPrepareBuildsTheBundleOnTheFirstFreeNBDDevice(t *testing.T) {
	f, p := readyHost(t)
	if err := f.env.prepare(testID); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	ps := f.env.pathsFor(testID)

	netns := NetnsName(testID)
	link := f.index("ip link set " + p.VethPeer + " netns " + netns)
	rename := f.index("ip -n " + netns + " link set " + p.VethPeer + " name eth0 address " + p.MAC + " mtu 1500")
	attach := f.index("nbd-client -u " + filepath.Join(f.env.nbdSocketDir, p.NBDSocket) + " /dev/nbd1")
	mountRoot := f.index("mount -t ext4 -o nodev,errors=remount-ro /dev/nbd1p2 " + ps.disk)
	idmap := f.index("mount --bind -o X-mount.idmap=" + ps.userns + " " + ps.disk + " " + ps.rootfs)
	if !slices.IsSorted([]int{link, rename, attach, mountRoot, idmap}) {
		t.Fatalf("steps out of order:\n%s", strings.Join(f.calls, "\n"))
	}
	f.index("bind /proc/4242/ns/user " + ps.userns)
	f.index("bind /proc/4242/ns/net " + ps.netns)
	if !f.holderOff {
		t.Fatal("the namespace holder was left running")
	}
	for _, c := range []string{"", "cgroup.procs", "cgroup.subtree_control", "cgroup.threads"} {
		f.index(fmt.Sprintf("chown %s %d:%d", filepath.Join(ps.cgroup, c), p.UIDBase, p.UIDBase))
	}

	if dev, _ := os.ReadFile(ps.nbdFile); string(dev) != "/dev/nbd1" {
		t.Fatalf("nbd file = %q", dev)
	}
	for _, c := range []struct{ file, want string }{
		{filepath.Join(ps.dmi, "sys_vendor"), "Amazon EC2\n"},
		{filepath.Join(ps.dmi, "board_asset_tag"), testID + "\n"},
		{filepath.Join(ps.dmi, "hypervisor", "uuid"), p.SMBIOSUUID + "\n"},
	} {
		if got, err := os.ReadFile(c.file); err != nil || string(got) != c.want {
			t.Fatalf("%s = %q, %v; want %q", c.file, got, err, c.want)
		}
	}
	for _, d := range []string{ps.dir, ps.bundle, ps.dmi} {
		if st, err := os.Stat(d); err != nil || st.Mode().Perm() != 0o711 {
			t.Fatalf("%s mode = %v, %v; want traverse-only 0711", d, st.Mode().Perm(), err)
		}
	}
	if st, err := os.Stat(ps.private); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("%s mode = %v, %v; want root-only 0700", ps.private, st.Mode().Perm(), err)
	}
	if filepath.Dir(ps.disk) != ps.private {
		t.Fatalf("raw mount %s is outside %s", ps.disk, ps.private)
	}

	data, err := os.ReadFile(filepath.Join(ps.bundle, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var spec ociSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Root.Path != ps.rootfs {
		t.Fatalf("root = %q, want %q", spec.Root.Path, ps.rootfs)
	}
	var paths []string
	for _, d := range spec.Linux.Devices {
		paths = append(paths, d.Path)
		if d.Major != 195 {
			t.Fatalf("device %s major = %d", d.Path, d.Major)
		}
	}
	if !slices.Contains(paths, "/dev/nvidia0") || !slices.Contains(paths, "/dev/nvidiactl") {
		t.Fatalf("devices = %v", paths)
	}
}

func TestPrepareRefusesBadInputBeforeTouchingTheHost(t *testing.T) {
	f := newFakeHost(t)
	if err := f.env.prepare("../etc"); err == nil {
		t.Fatal("prepare accepted a path as an instance ID")
	}
	if err := f.env.prepare(testID); err == nil || !strings.Contains(err.Error(), "params") {
		t.Fatalf("prepare with no params: err = %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("host changed: %v", f.calls)
	}
}

func TestPrepareStopsWhenAHostStepFails(t *testing.T) {
	cases := map[string]func(*fakeHost){
		"veth move":   func(f *fakeHost) { f.failRun["ip link set"] = errors.New("no such device") },
		"nbd attach":  func(f *fakeHost) { f.failRun["nbd-client -u"] = errors.New("connection refused") },
		"root mount":  func(f *fakeHost) { f.failRun["mount -t"] = errors.New("bad superblock") },
		"idmap mount": func(f *fakeHost) { f.failRun["mount --bind"] = errors.New("idmap not supported") },
		"no cdi spec": func(f *fakeHost) { f.env.cdiPaths = nil },
		"gpu node": func(f *fakeHost) {
			f.env.charDevice = func(p string) (int64, int64, error) { return 0, 0, errors.New(p + " is not a character device") }
		},
		"namespace holder": func(f *fakeHost) {
			f.env.spawnNSHolder = func(uint32) (int, func(), error) { return 0, nil, errors.New("clone: EPERM") }
		},
	}
	for name, breakHost := range cases {
		t.Run(name, func(t *testing.T) {
			f, _ := readyHost(t)
			breakHost(f)
			if err := f.env.prepare(testID); err == nil {
				t.Fatal("prepare succeeded on a broken host")
			}
			if _, err := os.Stat(filepath.Join(f.env.pathsFor(testID).bundle, "config.json")); err == nil {
				t.Fatal("a bundle was written after a failed step")
			}
		})
	}
}

func TestPrepareGrowsAnIdentifiedExt4Root(t *testing.T) {
	const (
		grow   = "growpart /dev/nbd1 2"
		resize = "resize2fs /dev/nbd1p2"
	)
	cases := map[string]map[string]error{
		"free space after the root":   nil,
		"partition already full size": {"growpart": errors.New("NOCHANGE: partition 2 is size 62652383. it cannot be grown")},
		"growpart fails":              {"growpart": errors.New("failed to resize")},
		"resize2fs fails":             {"resize2fs": errors.New("bad superblock")},
	}
	for name, failRun := range cases {
		t.Run(name, func(t *testing.T) {
			f, _ := readyHost(t)
			maps.Copy(f.failRun, failRun)
			if err := f.env.prepare(testID); err != nil {
				t.Fatalf("a best-effort grow stopped the start: %v", err)
			}
			ps := f.env.pathsFor(testID)
			order := []int{
				f.index(grow),
				f.index("mount -t ext4 -o nodev,errors=remount-ro /dev/nbd1p2 " + ps.disk),
				f.index(resize),
				f.index("mount --bind -o X-mount.idmap=" + ps.userns + " " + ps.disk + " " + ps.rootfs),
			}
			if !slices.IsSorted(order) {
				t.Fatalf("grow steps out of order:\n%s", strings.Join(f.calls, "\n"))
			}
			if _, err := os.Stat(filepath.Join(ps.bundle, "config.json")); err != nil {
				t.Fatalf("no bundle after a best-effort grow: %v", err)
			}
		})
	}
}

func TestPrepareGrowsNothingWithoutAnIdentifiedExt4Root(t *testing.T) {
	cases := map[string]func(*fakeHost){
		"root chosen by size": func(f *fakeHost) { f.blkid["/dev/nbd1p2"] = "TYPE=ext4\n" },
		"two marked roots":    func(f *fakeHost) { f.addPartition("nbd1", "nbd1p3", 4<<20, "TYPE=ext4\nLABEL=root\n") },
		"xfs root":            func(f *fakeHost) { f.blkid["/dev/nbd1p2"] = "TYPE=xfs\nLABEL=cloudimg-rootfs\n" },
	}
	for name, layout := range cases {
		t.Run(name, func(t *testing.T) {
			f, _ := readyHost(t)
			layout(f)
			if err := f.env.prepare(testID); err != nil {
				t.Fatalf("prepare: %v", err)
			}
			for _, call := range f.calls {
				if strings.HasPrefix(call, "growpart") || strings.HasPrefix(call, "resize2fs") {
					t.Fatalf("grew a root that is not an identified ext4 root: %q", call)
				}
			}
		})
	}
}

func TestCleanupUnmountsBeforeItDisconnectsNBD(t *testing.T) {
	f, _ := readyHost(t)
	if err := f.env.prepare(testID); err != nil {
		t.Fatal(err)
	}
	ps := f.env.pathsFor(testID)
	if err := os.MkdirAll(filepath.Join(ps.runcRoot, testID), 0o700); err != nil {
		t.Fatal(err)
	}
	f.calls = nil

	if err := f.env.cleanup(testID); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	del := f.index("runc --root " + ps.runcRoot + " delete --force " + testID)
	rootfs := f.index(fmt.Sprintf("umount %s 0", ps.rootfs))
	disk := f.index(fmt.Sprintf("umount %s 0", ps.disk))
	nbd := f.index("nbd-client -d /dev/nbd1")
	if !slices.IsSorted([]int{del, rootfs, disk, nbd}) {
		t.Fatalf("cleanup order:\n%s", strings.Join(f.calls, "\n"))
	}
	f.index(fmt.Sprintf("umount %s %d", ps.netns, unix.MNT_DETACH))
	f.index(fmt.Sprintf("umount %s %d", ps.userns, unix.MNT_DETACH))
	for _, gone := range []string{ps.dir, ps.netns, ps.userns, ps.cgroup} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", gone, err)
		}
	}
}

func TestCleanupKeepsNBDAttachedWhileTheDiskIsMounted(t *testing.T) {
	f, _ := readyHost(t)
	if err := f.env.prepare(testID); err != nil {
		t.Fatal(err)
	}
	ps := f.env.pathsFor(testID)
	f.failUmnt[ps.disk] = unix.EBUSY
	f.calls = nil

	err := f.env.cleanup(testID)
	if !errors.Is(err, unix.EBUSY) {
		t.Fatalf("cleanup err = %v, want EBUSY", err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "nbd-client -d") {
			t.Fatalf("NBD disconnected under a mounted file system: %v", f.calls)
		}
	}
	if _, err := os.Stat(ps.nbdFile); err != nil {
		t.Fatalf("nbd record removed while the device is in use: %v", err)
	}
	if _, err := os.Stat(ps.disk); err != nil {
		t.Fatalf("state removed under a mount: %v", err)
	}
}

func TestCleanupWithNothingToCleanChangesNothing(t *testing.T) {
	f := newFakeHost(t)
	if err := f.env.cleanup(testID); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("host changed: %v", f.calls)
	}
	if err := f.env.cleanup("not-an-id"); err == nil {
		t.Fatal("cleanup accepted a bad instance ID")
	}
}

func TestAttachNBD(t *testing.T) {
	t.Run("skips busy and sized devices", func(t *testing.T) {
		f := newFakeHost(t)
		sock := f.listenNBD("v.sock")
		f.addNBD("nbd0", "0", true)
		f.addNBD("nbd1", "1073741824", false)
		f.addNBD("nbd2", "0", false)
		dev, err := f.env.attachNBD(sock)
		if err != nil || dev != "/dev/nbd2" {
			t.Fatalf("attachNBD = %q, %v; want /dev/nbd2", dev, err)
		}
	})
	t.Run("no free device", func(t *testing.T) {
		f := newFakeHost(t)
		sock := f.listenNBD("v.sock")
		f.addNBD("nbd0", "0", true)
		if _, err := f.env.attachNBD(sock); err == nil {
			t.Fatal("attached to a busy device")
		}
	})
	t.Run("not a socket", func(t *testing.T) {
		f := newFakeHost(t)
		path := filepath.Join(f.env.nbdSocketDir, "file")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f.addNBD("nbd0", "0", false)
		if _, err := f.env.attachNBD(path); err == nil {
			t.Fatal("attached a regular file")
		}
		if len(f.calls) != 0 {
			t.Fatalf("ran %v", f.calls)
		}
	})
	t.Run("nbd-client fails", func(t *testing.T) {
		f := newFakeHost(t)
		sock := f.listenNBD("v.sock")
		f.addNBD("nbd0", "0", false)
		f.failRun["nbd-client"] = errors.New("negotiation failed")
		if _, err := f.env.attachNBD(sock); err == nil {
			t.Fatal("nbd-client error was dropped")
		}
	})
}

func TestFindRootPartition(t *testing.T) {
	const (
		esp       = "TYPE=vfat\n"
		armRoot   = "TYPE=ext4\nPART_ENTRY_TYPE=B921B045-1DF0-41C3-AF44-4C6F280D3FAE\n"
		plainExt4 = "TYPE=ext4\n"
		plainXFS  = "TYPE=xfs\n"
		rootLabel = "TYPE=xfs\nLABEL=root\n"
	)
	type part struct {
		name    string
		sectors int
		blkid   string
	}
	cases := []struct {
		name       string
		parts      []part
		wantDev    string
		wantFSType string
		identified bool
	}{
		{"GPT root type wins over size", []part{{"nbd0p1", 100, armRoot}, {"nbd0p2", 900, plainExt4}}, "/dev/nbd0p1", "ext4", true},
		{"root label wins over size", []part{{"nbd0p1", 900, plainExt4}, {"nbd0p2", 100, rootLabel}}, "/dev/nbd0p2", "xfs", true},
		{"two marked roots are a guess", []part{{"nbd0p1", 100, armRoot}, {"nbd0p2", 900, rootLabel}}, "/dev/nbd0p1", "ext4", false},
		{"largest ext4 or XFS is a guess", []part{{"nbd0p1", 50, esp}, {"nbd0p2", 100, plainExt4}, {"nbd0p3", 300, plainXFS}}, "/dev/nbd0p3", "xfs", false},
		{"unknown file system ignored", []part{{"nbd0p1", 900, ""}, {"nbd0p2", 10, plainExt4}}, "/dev/nbd0p2", "ext4", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeHost(t)
			for _, p := range c.parts {
				f.addPartition("nbd0", p.name, p.sectors, p.blkid)
			}
			root, err := f.env.findRootPartition("/dev/nbd0")
			want := rootPartition{dev: c.wantDev, fstype: c.wantFSType, identified: c.identified}
			if err != nil || root != want {
				t.Fatalf("findRootPartition = %+v %v; want %+v", root, err, want)
			}
		})
	}

	t.Run("only an ESP", func(t *testing.T) {
		f := newFakeHost(t)
		f.addPartition("nbd0", "nbd0p1", 100, esp)
		if _, err := f.env.findRootPartition("/dev/nbd0"); err == nil {
			t.Fatal("picked a vfat partition as root")
		}
	})
	t.Run("no partitions after the wait", func(t *testing.T) {
		f := newFakeHost(t)
		f.addNBD("nbd0", "0", false)
		f.env.partitionWait = time.Millisecond
		if _, err := f.env.findRootPartition("/dev/nbd0"); err == nil {
			t.Fatal("found a root on a disk with no partitions")
		}
		f.index("partx -u /dev/nbd0")
	})
}

func TestEnsurePrivateMountBindsOnlyWhenNotMounted(t *testing.T) {
	f := newFakeHost(t)
	dir := filepath.Join(f.env.netnsDir)
	if err := f.env.ensurePrivateMount(dir); err != nil {
		t.Fatal(err)
	}
	if err := f.env.ensurePrivateMount(dir); err != nil {
		t.Fatal(err)
	}
	want := []string{"bind " + dir + " " + dir, "private " + dir, "private " + dir}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
}

func TestCreateNamespacesReportsAPinFailure(t *testing.T) {
	f := newFakeHost(t)
	stopped := false
	f.env.spawnNSHolder = func(uint32) (int, func(), error) { return 7, func() { stopped = true }, nil }
	f.env.mount = func(source, target, _ string, flags uintptr, _ string) error {
		if strings.HasSuffix(source, "/ns/net") {
			return unix.EPERM
		}
		return nil
	}
	ps := f.env.pathsFor(testID)
	err := f.env.createNamespaces(1<<30, ps.userns, ps.netns)
	if !errors.Is(err, unix.EPERM) || !strings.Contains(err.Error(), "pin net namespace") {
		t.Fatalf("err = %v", err)
	}
	if !stopped {
		t.Fatal("the namespace holder was left running")
	}
}

func TestMountsUnderCountsSubtreeOnlyWhenAsked(t *testing.T) {
	f := newFakeHost(t)
	f.addMount("/run/g/i-1/disk")
	f.addMount("/run/g/i-1/bundle/rootfs")
	f.addMount("/run/g/i-10")
	if n := f.env.mountsUnder("/run/g/i-1", false); n != 2 {
		t.Fatalf("mounts under = %d, want 2 (i-10 is a sibling)", n)
	}
	if f.env.isMountpoint("/run/g/i-1") {
		t.Fatal("a directory with mounts below it is not itself a mount point")
	}
	f.env.mountInfo = filepath.Join(t.TempDir(), "missing")
	if f.env.isMountpoint("/run/g/i-10") {
		t.Fatal("an unreadable mount table reported a mount")
	}
}

func TestRunGuestReturnsTheRuncExitCode(t *testing.T) {
	if _, err := os.Stat("/dev/ptmx"); err != nil {
		t.Skip("no /dev/ptmx")
	}
	f := newFakeHost(t)
	runc := filepath.Join(t.TempDir(), "runc")
	// 130 is the code runc gives when the guest powers off.
	script := "#!/bin/sh\n[ \"$3\" = run ] || exit 2\necho guest console\nexit 130\n"
	if err := os.WriteFile(runc, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env.runc = runc

	code, err := f.env.runGuest(testID)
	if err != nil || code != 130 {
		t.Fatalf("runGuest = %d, %v; want 130", code, err)
	}
	st, err := os.Stat(consoleLogIn(f.env.daemonRuntimeDir, testID))
	if err != nil || st.Mode().Perm() != 0o640 {
		t.Fatalf("console log = %v, %v; want mode 0640", st, err)
	}

	f.env.runc = filepath.Join(t.TempDir(), "missing")
	if code, err := f.env.runGuest(testID); err == nil || code != 1 {
		t.Fatalf("runGuest with no runc = %d, %v", code, err)
	}
	if code, err := f.env.runGuest("bad"); err == nil || code != 1 {
		t.Fatalf("runGuest with a bad ID = %d, %v", code, err)
	}
}

func TestRunReportsTheFailedCommandAndItsOutput(t *testing.T) {
	if err := run("true"); err != nil {
		t.Fatal(err)
	}
	err := run("sh", "-c", "echo no such device >&2; exit 3")
	if err == nil || !strings.Contains(err.Error(), "no such device") || !strings.Contains(err.Error(), "sh -c") {
		t.Fatalf("err = %v", err)
	}
}

func TestCharDeviceRefusesANonDeviceNode(t *testing.T) {
	if _, _, err := charDevice(t.TempDir()); err == nil {
		t.Fatal("accepted a directory")
	}
	if _, _, err := charDevice(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("accepted a missing path")
	}
	if major, minor, err := charDevice("/dev/null"); err != nil || major != 1 || minor != 3 {
		t.Fatalf("/dev/null = %d:%d, %v; want 1:3", major, minor, err)
	}
}

func TestDelegateCgroup_FreshBootRootGetsTheGuestControllers(t *testing.T) {
	f := newFakeHost(t)
	dir := filepath.Join(f.env.cgroupParent, "i-test")

	if err := f.env.delegateCgroup(dir, 100000); err != nil {
		t.Fatalf("delegateCgroup on a fresh-boot root: %v", err)
	}
	want := []string{"cpuset", "cpu", "memory", "pids", "io"}
	for _, file := range []string{filepath.Join(f.cgroupRoot(), "cgroup.subtree_control"), filepath.Join(f.env.cgroupParent, "cgroup.subtree_control")} {
		got := readFields(t, file)
		for _, c := range want {
			if !slices.Contains(got, c) {
				t.Errorf("%s = %v, missing %s", file, got, c)
			}
		}
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("guest cgroup not created: %v", err)
	}
}

func TestDelegateCgroup_RootWithoutAControllerFailsBeforeTheGuestCgroup(t *testing.T) {
	f := newFakeHost(t)
	if err := os.WriteFile(filepath.Join(f.cgroupRoot(), "cgroup.controllers"), []byte("cpuset cpu memory pids"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.env.cgroupParent, "i-test")

	err := f.env.delegateCgroup(dir, 100000)
	rootFile := filepath.Join(f.cgroupRoot(), "cgroup.subtree_control")
	var pe *os.PathError
	if !errors.As(err, &pe) || pe.Path != rootFile || !errors.Is(err, unix.ENOENT) {
		t.Fatalf("err = %v, want ENOENT from %s", err, rootFile)
	}
	if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
		t.Errorf("guest cgroup exists after a failed root write: %v", statErr)
	}
}
