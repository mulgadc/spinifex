package guestctr

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// DaemonRuntimeDir is the daemon's XDG_RUNTIME_DIR, where it writes params and reads console logs.
	DaemonRuntimeDir = "/run/spinifex"
	netnsDir         = "/run/netns"
	partitionWait    = 10 * time.Second
)

// GPT partition types of a Linux root file system.
var rootPartTypes = []string{
	"b921b045-1df0-41c3-af44-4c6f280d3fae", // root (ARM-64)
	"4f68bce3-e8cd-4db1-96e7-fbcaf984b709", // root (x86-64)
}

// hostEnv is the host that the root-run steps act on: its directories and the
// commands and system calls that change it. hostOS is the real host.
type hostEnv struct {
	stateRoot, netnsDir, cgroupParent string
	nbdSocketDir, daemonRuntimeDir    string
	sysBlock, mountInfo, runc         string
	cdiPaths                          []string
	partitionWait, partitionPoll      time.Duration

	run           func(name string, args ...string) error
	output        func(name string, args ...string) ([]byte, error)
	mount         func(source, target, fstype string, flags uintptr, data string) error
	unmount       func(target string, flags int) error
	chown         func(path string, uid, gid int) error
	writeCgroup   func(path, value string) error
	spawnNSHolder func(base uint32) (pid int, stop func(), err error)
	charDevice    func(path string) (major, minor int64, err error)
}

func hostOS() hostEnv {
	return hostEnv{
		stateRoot:        StateRoot,
		netnsDir:         netnsDir,
		cgroupParent:     CgroupParent,
		nbdSocketDir:     NBDSocketDir,
		daemonRuntimeDir: DaemonRuntimeDir,
		sysBlock:         "/sys/block",
		mountInfo:        "/proc/self/mountinfo",
		runc:             "runc",
		cdiPaths:         CDISpecPaths,
		partitionWait:    partitionWait,
		partitionPoll:    200 * time.Millisecond,
		run:              run,
		output:           func(name string, args ...string) ([]byte, error) { return exec.Command(name, args...).Output() },
		mount:            unix.Mount,
		unmount:          unix.Unmount,
		chown:            os.Chown,
		writeCgroup:      func(path, value string) error { return os.WriteFile(path, []byte(value), 0) },
		spawnNSHolder:    spawnNSHolder,
		charDevice:       charDevice,
	}
}

type paths struct {
	dir, bundle, rootfs, private, disk, legacyDisk, dmi, nbdFile, userns, netns, cgroup, runcRoot string
}

func (h hostEnv) pathsFor(id string) paths {
	dir := filepath.Join(h.stateRoot, id)
	// The raw root filesystem keeps the guest's host-side owners and setuid
	// bits, so it sits under a root-only directory. The guest uses rootfs.
	return paths{
		dir:        dir,
		bundle:     filepath.Join(dir, "bundle"),
		rootfs:     filepath.Join(dir, "bundle", "rootfs"),
		private:    filepath.Join(dir, "private"),
		disk:       filepath.Join(dir, "private", "disk"),
		legacyDisk: filepath.Join(dir, "disk"),
		dmi:        filepath.Join(dir, "dmi"),
		nbdFile:    filepath.Join(dir, "nbd"),
		userns:     filepath.Join(h.stateRoot, "ns", id+".user"),
		netns:      filepath.Join(h.netnsDir, NetnsName(id)),
		cgroup:     filepath.Join(h.cgroupParent, id),
		runcRoot:   filepath.Join(h.stateRoot, "runc"),
	}
}

// ConsoleLogPath is the file GetConsoleOutput reads for id.
func ConsoleLogPath(id string) string {
	return consoleLogIn(DaemonRuntimeDir, id)
}

func consoleLogIn(dir, id string) string {
	return filepath.Join(dir, fmt.Sprintf("console-%s.log", id))
}

func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %s: %w", name, strings.Join(args, " "), strings.TrimSpace(string(out)), err)
	}
	return nil
}

// Prepare checks the daemon's params for id and sets up everything runc
// needs: namespaces, the guest network link, the root volume on a host NBD
// device, the delegated cgroup and the bundle. It runs as root.
func Prepare(id string) error { return hostOS().prepare(id) }

func (h hostEnv) prepare(id string) error {
	if !ValidInstanceID(id) {
		return fmt.Errorf("invalid instance id %q", id)
	}
	p, err := ReadParams(ParamsPath(h.daemonRuntimeDir, id), id, runtime.NumCPU())
	if err != nil {
		return fmt.Errorf("params: %w", err)
	}
	// A failed earlier start can leave state behind; start from nothing.
	if err := h.cleanup(id); err != nil {
		return fmt.Errorf("clean earlier state: %w", err)
	}
	ps := h.pathsFor(id)
	for _, d := range []string{h.stateRoot, ps.dir, ps.bundle, ps.rootfs, ps.private, ps.disk, ps.dmi, filepath.Dir(ps.userns)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	// The guest's mapped root resolves the rootfs and DMI paths, so it may
	// pass through these directories but list none of them.
	for _, d := range []string{h.stateRoot, ps.dir, ps.bundle, ps.dmi} {
		if err := os.Chmod(d, 0o711); err != nil { //nolint:gosec // traverse-only for the mapped guest root
			return err
		}
	}
	if err := h.createNamespaces(p.UIDBase, ps.userns, ps.netns); err != nil {
		return err
	}
	if err := h.moveGuestLink(p); err != nil {
		return err
	}
	dev, err := h.attachNBD(filepath.Join(h.nbdSocketDir, p.NBDSocket))
	if err != nil {
		return err
	}
	if err := os.WriteFile(ps.nbdFile, []byte(dev), 0o600); err != nil {
		return err
	}
	root, err := h.findRootPartition(dev)
	if err != nil {
		return err
	}
	h.growRootPartition(dev, root)
	opts := "nodev"
	if strings.HasPrefix(root.fstype, "ext") {
		opts += ",errors=remount-ro"
	}
	if err := h.run("mount", "-t", root.fstype, "-o", opts, root.dev, ps.disk); err != nil {
		return err
	}
	h.growRootFS(root)
	if err := h.run("mount", "--bind", "-o", "X-mount.idmap="+ps.userns, ps.disk, ps.rootfs); err != nil {
		return err
	}
	for name, v := range DMIValues(p) {
		if err := os.WriteFile(filepath.Join(ps.dmi, name), []byte(v+"\n"), 0o444); err != nil { //nolint:gosec // read by the mapped guest root
			return err
		}
	}
	hv := filepath.Join(ps.dmi, "hypervisor")
	if err := os.Mkdir(hv, 0o755); err != nil { //nolint:gosec // read by the mapped guest root
		return err
	}
	if err := os.WriteFile(filepath.Join(hv, "uuid"), []byte(p.SMBIOSUUID+"\n"), 0o444); err != nil { //nolint:gosec // read by the mapped guest root
		return err
	}
	if err := h.delegateCgroup(ps.cgroup, p.UIDBase); err != nil {
		return err
	}
	gpu, err := loadGPUEdits(h.cdiPaths)
	if err != nil {
		return err
	}
	var nodes []DeviceNode
	for _, path := range gpu.DeviceNodes {
		major, minor, err := h.charDevice(path)
		if err != nil {
			return err
		}
		nodes = append(nodes, DeviceNode{Path: path, Major: major, Minor: minor})
	}
	spec := BuildSpec(p, SpecInput{RootFS: ps.rootfs, UserNS: ps.userns, NetNS: ps.netns, DMIDir: ps.dmi, GPUDevices: nodes, GPUBinds: gpu.Binds})
	data, err := json.MarshalIndent(spec, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(ps.bundle, "config.json"), data, 0o600)
}

// charDevice returns the device numbers of a character device node.
func charDevice(path string) (int64, int64, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, 0, fmt.Errorf("stat %s: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return 0, 0, fmt.Errorf("%s is not a character device", path)
	}
	return int64(unix.Major(st.Rdev)), int64(unix.Minor(st.Rdev)), nil
}

// spawnNSHolder starts a process in a new user and network namespace with
// the guest's id map. stop ends it once its namespaces are pinned.
func spawnNSHolder(base uint32) (int, func(), error) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		return 0, nil, err
	}
	holder := exec.Command(sleep, "60")
	holder.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: int(base), Size: IDMapSize}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: int(base), Size: IDMapSize}},
		GidMappingsEnableSetgroups: true,
	}
	if err := holder.Start(); err != nil {
		return 0, nil, fmt.Errorf("start namespace holder: %w", err)
	}
	return holder.Process.Pid, func() {
		_ = holder.Process.Kill()
		_ = holder.Wait()
	}, nil
}

// createNamespaces makes a user namespace with the guest's id map and a
// network namespace it owns, and pins both to files. The guest must own its
// network namespace, or the kernel refuses to mount sysfs in it.
func (h hostEnv) createNamespaces(base uint32, userFile, netFile string) error {
	for _, d := range []string{filepath.Dir(userFile), filepath.Dir(netFile)} {
		if err := h.ensurePrivateMount(d); err != nil {
			return err
		}
	}
	for _, f := range []string{userFile, netFile} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			return err
		}
	}
	pid, stop, err := h.spawnNSHolder(base)
	if err != nil {
		return err
	}
	defer stop()
	for _, ns := range []struct{ kind, file string }{{"user", userFile}, {"net", netFile}} {
		src := fmt.Sprintf("/proc/%d/ns/%s", pid, ns.kind)
		if err := h.mount(src, ns.file, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("pin %s namespace: %w", ns.kind, err)
		}
	}
	return nil
}

// ensurePrivateMount makes dir a private mount point, as `ip netns` does, so
// a namespace bind mount does not propagate to other mount namespaces.
func (h hostEnv) ensurePrivateMount(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // same mode as /run/netns
		return err
	}
	if !h.isMountpoint(dir) {
		if err := h.mount(dir, dir, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			return fmt.Errorf("bind %s: %w", dir, err)
		}
	}
	if err := h.mount("", dir, "", unix.MS_PRIVATE|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("make %s private: %w", dir, err)
	}
	return nil
}

// moveGuestLink moves the veth peer into the guest namespace as eth0.
func (h hostEnv) moveGuestLink(p Params) error {
	name := NetnsName(p.InstanceID)
	if err := h.run("ip", "link", "set", p.VethPeer, "netns", name); err != nil {
		return err
	}
	if err := h.run("ip", "-n", name, "link", "set", p.VethPeer, "name", "eth0", "address", p.MAC, "mtu", strconv.Itoa(p.MTU)); err != nil {
		return err
	}
	return h.run("ip", "-n", name, "link", "set", "lo", "up")
}

// attachNBD connects the export behind socket to the first free /dev/nbdN.
// nbd-client runs without -persist, so it never reconnects after
// viperblockd removes the export.
func (h hostEnv) attachNBD(socket string) (string, error) {
	if st, err := os.Lstat(socket); err != nil || st.Mode()&os.ModeSocket == 0 {
		return "", fmt.Errorf("NBD socket %s is not a socket", socket)
	}
	for i := range 64 {
		dev := fmt.Sprintf("nbd%d", i)
		sys := filepath.Join(h.sysBlock, dev)
		if _, err := os.Stat(sys); err != nil {
			break
		}
		if _, err := os.Stat(filepath.Join(sys, "pid")); err == nil {
			continue
		}
		if size, _ := os.ReadFile(filepath.Join(sys, "size")); strings.TrimSpace(string(size)) != "0" {
			continue
		}
		if err := h.run("nbd-client", "-u", socket, "/dev/"+dev); err != nil {
			return "", err
		}
		return "/dev/" + dev, nil
	}
	return "", errors.New("no free /dev/nbd device")
}

type partition struct {
	dev, fstype, label, partType string
	sectors                      int64
}

// rootPartition is the partition the guest boots from. identified is true when
// exactly one partition has a GPT root type or a root label, not a size guess.
type rootPartition struct {
	dev, fstype string
	identified  bool
}

func isRootMarked(p partition) bool {
	return slices.Contains(rootPartTypes, p.partType) || p.label == "cloudimg-rootfs" || p.label == "root"
}

// findRootPartition picks the partition with a GPT root type or a root label,
// else the largest ext4 or XFS partition.
func (h hostEnv) findRootPartition(dev string) (rootPartition, error) {
	base := filepath.Base(dev)
	var parts []partition
	deadline := time.Now().Add(h.partitionWait)
	for {
		entries, _ := filepath.Glob(filepath.Join(h.sysBlock, base, base+"p*"))
		if len(entries) > 0 {
			for _, e := range entries {
				name := filepath.Base(e)
				sz, _ := os.ReadFile(filepath.Join(e, "size"))
				sectors, _ := strconv.ParseInt(strings.TrimSpace(string(sz)), 10, 64)
				parts = append(parts, h.probePartition("/dev/"+name, sectors))
			}
			break
		}
		if time.Now().After(deadline) {
			return rootPartition{}, fmt.Errorf("%s has no partitions", dev)
		}
		_ = h.run("partx", "-u", dev)
		time.Sleep(h.partitionPoll)
	}
	usable := slices.DeleteFunc(parts, func(p partition) bool { return p.fstype != "ext4" && p.fstype != "xfs" })
	if marked := slices.DeleteFunc(slices.Clone(usable), func(p partition) bool { return !isRootMarked(p) }); len(marked) > 0 {
		return rootPartition{dev: marked[0].dev, fstype: marked[0].fstype, identified: len(marked) == 1}, nil
	}
	if len(usable) == 0 {
		return rootPartition{}, fmt.Errorf("%s has no ext4 or XFS partition", dev)
	}
	sort.Slice(usable, func(i, j int) bool { return usable[i].sectors > usable[j].sectors })
	return rootPartition{dev: usable[0].dev, fstype: usable[0].fstype}, nil
}

// growpart prints this, and exits 1, when no free space follows the partition.
const growpartNoChange = "NOCHANGE"

// growRootPartition does the guest's cloud-init growpart, which a container
// guest cannot do: it has no block device. Best effort, ext4 roots only.
func (h hostEnv) growRootPartition(dev string, root rootPartition) {
	if !root.identified || root.fstype != "ext4" {
		return
	}
	n := strings.TrimPrefix(filepath.Base(root.dev), filepath.Base(dev)+"p")
	if err := h.run("growpart", dev, n); err != nil && !strings.Contains(err.Error(), growpartNoChange) {
		slog.Warn("guest root partition not grown", "partition", root.dev, "err", err)
	}
}

// growRootFS grows the mounted ext4 root to its partition on every start, so a
// resize that failed on one start is done on the next.
func (h hostEnv) growRootFS(root rootPartition) {
	if !root.identified || root.fstype != "ext4" {
		return
	}
	if err := h.run("resize2fs", root.dev); err != nil {
		slog.Warn("guest root file system not grown", "partition", root.dev, "err", err)
	}
}

func (h hostEnv) probePartition(dev string, sectors int64) partition {
	p := partition{dev: dev, sectors: sectors}
	out, err := h.output("blkid", "-p", "-o", "export", dev)
	if err != nil {
		return p
	}
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		switch k {
		case "TYPE":
			p.fstype = v
		case "LABEL":
			p.label = v
		case "PART_ENTRY_TYPE":
			p.partType = strings.ToLower(v)
		}
	}
	return p
}

// guestControllers are the cgroup controllers a guest needs for its limits.
const guestControllers = "+cpuset +cpu +memory +pids +io"

// delegateCgroup creates the guest's cgroup and gives it to the guest root,
// so systemd in the guest can manage its own subtree.
func (h hostEnv) delegateCgroup(dir string, base uint32) error {
	if err := os.MkdirAll(h.cgroupParent, 0o755); err != nil { //nolint:gosec // cgroupfs directory mode
		return err
	}
	// A cgroup can enable only the controllers its parent enables, and systemd
	// enables cpuset and io at the root only when a unit needs them.
	root := filepath.Dir(h.cgroupParent)
	if err := h.writeCgroup(filepath.Join(root, "cgroup.subtree_control"), guestControllers); err != nil {
		return fmt.Errorf("enable guest cgroup controllers at %s: %w", root, err)
	}
	if err := h.writeCgroup(filepath.Join(h.cgroupParent, "cgroup.subtree_control"), guestControllers); err != nil {
		return fmt.Errorf("enable guest cgroup controllers: %w", err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil { //nolint:gosec // cgroupfs directory mode
		return err
	}
	for _, f := range []string{"", "cgroup.procs", "cgroup.subtree_control", "cgroup.threads"} {
		if err := h.chown(filepath.Join(dir, f), int(base), int(base)); err != nil {
			return err
		}
	}
	return nil
}

func (h hostEnv) isMountpoint(path string) bool {
	return h.mountsUnder(path, true) > 0
}

// mountsUnder counts mount points at path, or at or below it when exact is false.
func (h hostEnv) mountsUnder(path string, exact bool) int {
	f, err := os.Open(h.mountInfo)
	if err != nil {
		return 0
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 {
			continue
		}
		mp := fields[4]
		if mp == path || (!exact && strings.HasPrefix(mp, path+"/")) {
			n++
		}
	}
	return n
}

// Cleanup removes everything Prepare and Run made for id, in the order that
// keeps data safe: stop the container, unmount, then disconnect NBD. It is
// safe to call when nothing exists.
func Cleanup(id string) error { return hostOS().cleanup(id) }

func (h hostEnv) cleanup(id string) error {
	if !ValidInstanceID(id) {
		return fmt.Errorf("invalid instance id %q", id)
	}
	ps := h.pathsFor(id)
	var errs []error
	if _, err := os.Stat(filepath.Join(ps.runcRoot, id)); err == nil {
		if err := h.run(h.runc, "--root", ps.runcRoot, "delete", "--force", id); err != nil {
			errs = append(errs, err)
		}
	}
	for _, mp := range []string{ps.rootfs, ps.disk, ps.legacyDisk} {
		if h.isMountpoint(mp) {
			if err := h.unmount(mp, 0); err != nil {
				errs = append(errs, fmt.Errorf("unmount %s: %w", mp, err))
			}
		}
	}
	if dev, err := os.ReadFile(ps.nbdFile); err == nil && h.mountsUnder(ps.dir, false) == 0 {
		if err := h.run("nbd-client", "-d", strings.TrimSpace(string(dev))); err != nil {
			errs = append(errs, err)
		} else {
			_ = os.Remove(ps.nbdFile)
		}
	}
	for _, f := range []string{ps.netns, ps.userns} {
		if h.isMountpoint(f) {
			if err := h.unmount(f, unix.MNT_DETACH); err != nil {
				errs = append(errs, fmt.Errorf("unmount %s: %w", f, err))
			}
		}
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	if err := os.Remove(ps.cgroup); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("remove cgroup: %w", err))
	}
	if len(errs) == 0 && h.mountsUnder(ps.dir, false) == 0 {
		if err := os.RemoveAll(ps.dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Run runs the guest in the foreground under runc. runc gets a pty as its
// terminal and the guest console is copied to the console log. Signals are
// forwarded to runc, which passes them to the guest's PID 1. Run returns the
// exit code of runc, which is 128+signal when PID 1 was killed by a signal.
func Run(id string) (int, error) { return hostOS().runGuest(id) }

func (h hostEnv) runGuest(id string) (int, error) {
	if !ValidInstanceID(id) {
		return 1, fmt.Errorf("invalid instance id %q", id)
	}
	ps := h.pathsFor(id)
	logf, err := h.openConsoleLog(id)
	if err != nil {
		return 1, err
	}
	defer logf.Close()

	master, slave, err := openPTY()
	if err != nil {
		return 1, err
	}
	defer master.Close()

	cmd := exec.Command(h.runc, "--root", ps.runcRoot, "run", "--bundle", ps.bundle, id)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		slave.Close()
		return 1, err
	}
	slave.Close()

	go func() { _, _ = io.Copy(logf, master) }()

	sigs := make(chan os.Signal, 16)
	signal.Notify(sigs)
	go func() {
		for s := range sigs {
			switch s {
			case unix.SIGCHLD, unix.SIGURG, unix.SIGWINCH, unix.SIGPIPE:
				continue
			}
			if err := cmd.Process.Signal(s); err != nil {
				slog.Warn("forward signal to runc", "signal", s, "err", err)
			}
		}
	}()

	err = cmd.Wait()
	signal.Stop(sigs)
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// openConsoleLog opens the console log for append, readable by the daemon's group.
func (h hostEnv) openConsoleLog(id string) (*os.File, error) {
	path := consoleLogIn(h.daemonRuntimeDir, id)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o640) //nolint:gosec // the daemon's group reads the console log
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Stat(h.daemonRuntimeDir, &st); err == nil {
		_ = f.Chown(0, int(st.Gid))
	}
	return f, nil
}

func openPTY() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	fd := int(master.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("unlock pty: %w", err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		master.Close()
		return nil, nil, fmt.Errorf("pty number: %w", err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}
