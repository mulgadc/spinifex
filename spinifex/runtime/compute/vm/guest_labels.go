package vm

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/nbd"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/mulgadc/spinifex/spinifex/runtime/host/selinux"
)

// guestDirMode matches RuntimeDir, so the services that read guest sockets
// there keep their access. The guest's pair, not the mode, keeps guests out.
const guestDirMode = 0o770

// assignGuestPair gives the instance a new pair before its volumes mount, and
// puts the guest's image label on each mount request so the export owner
// labels the export.
func (m *Manager) assignGuestPair(instance *VM) error {
	labels := m.deps.GuestLabels
	if !labels.Active() {
		return nil
	}
	p, err := labels.Allocate(instance.ID)
	if err != nil {
		return fmt.Errorf("allocate SELinux pair: %w", err)
	}
	label := selinux.ImageLabel(p)
	instance.EBSRequests.Mu.Lock()
	for i := range instance.EBSRequests.Requests {
		instance.EBSRequests.Requests[i].ExportLabel = label
	}
	instance.EBSRequests.Mu.Unlock()
	return nil
}

// guestPair returns the pair the guest runs with. ok is false where sVirt is
// inactive, and for a live guest found running with no pair.
func (m *Manager) guestPair(id string) (selinux.Pair, bool) {
	labels := m.deps.GuestLabels
	if !labels.Active() {
		return selinux.Pair{}, false
	}
	return labels.Held(id)
}

// exportLabel is the label a new export for the running guest must carry, or
// "" when the guest has no pair.
func (m *Manager) exportLabel(id string) string {
	if p, ok := m.guestPair(id); ok {
		return selinux.ImageLabel(p)
	}
	return ""
}

// prepareGuestDir makes an empty runtime directory for the guest. With a pair,
// the directory carries it, so each file QEMU creates in it carries it too.
func (m *Manager) prepareGuestDir(id string, p selinux.Pair, labelled bool) error {
	dir, err := hostprocess.GuestDir(id)
	if err != nil {
		return err
	}
	if err := previousQEMUGone(id); err != nil {
		return fmt.Errorf("clear guest directory: %w", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clear guest directory: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), guestDirMode); err != nil {
		return fmt.Errorf("create guest directory root: %w", err)
	}
	if err := os.Mkdir(dir, guestDirMode); err != nil {
		return fmt.Errorf("create guest directory: %w", err)
	}
	if !labelled {
		return nil
	}
	if err := m.deps.GuestLabels.Labeler().SetFileLabel(dir, selinux.RunDirLabel(p)); err != nil {
		return fmt.Errorf("label guest directory %s: %w", dir, err)
	}
	return nil
}

// labelGuestFiles gives the guest's pair to each file QEMU opens that QEMU
// does not create, and confirms each EBS export carries it. It creates the
// console log, so the log carries the pair before QEMU opens it.
func (m *Manager) labelGuestFiles(cfg *Config, requests []EBSRequest, p selinux.Pair) error {
	l := m.deps.GuestLabels.Labeler()
	image := selinux.ImageLabel(p)
	set := func(path, label string) error {
		if err := l.SetFileLabel(path, label); err != nil {
			return fmt.Errorf("label %s: %w", path, err)
		}
		return nil
	}

	if cfg.ConsoleLogPath != "" {
		f, err := os.OpenFile(cfg.ConsoleLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return fmt.Errorf("create console log: %w", err)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("create console log: %w", err)
		}
		if err := set(cfg.ConsoleLogPath, image); err != nil {
			return err
		}
	}
	for _, fw := range cfg.FwCfg {
		if err := set(fw.File, image); err != nil {
			return err
		}
	}
	for _, d := range cfg.Drives {
		if d.File == "" {
			continue
		}
		// The UEFI store directories are created at runtime, so no relabel
		// gives them the type that lets svirt_t reach the store.
		if d.If == "pflash" {
			instanceDir := filepath.Dir(d.File)
			for _, dir := range []string{filepath.Dir(instanceDir), instanceDir} {
				if err := set(dir, selinux.UEFIDirLabel); err != nil {
					return err
				}
			}
		}
		if err := set(d.File, image); err != nil {
			return err
		}
	}
	for _, req := range requests {
		path, err := exportPath(req)
		if err != nil {
			return err
		}
		if err := selinux.CheckExport(l, path, p); err != nil {
			return fmt.Errorf("volume %s: %w", req.Name, err)
		}
	}
	return nil
}

// exportPath is the socket or device a guest opens for req. A TCP export has
// no file to carry a label, so no guest under sVirt can use one.
func exportPath(req EBSRequest) (string, error) {
	kind, err := classifyVolumeExport(req)
	if err != nil {
		return "", err
	}
	if kind == volumeExportBlock {
		return req.BlockDevice, nil
	}
	serverType, path, _, _, err := nbd.ParseNBDURI(req.NBDURI)
	if err != nil {
		return "", err
	}
	if serverType != "unix" {
		return "", fmt.Errorf("volume %s: a TCP NBD export cannot carry an SELinux label; use the socket transport", req.Name)
	}
	return path, nil
}

// checkHotAttachExport confirms a hot-attached export carries the running
// guest's pair before QEMU opens it.
func (m *Manager) checkHotAttachExport(instanceID string, req EBSRequest) error {
	p, ok := m.guestPair(instanceID)
	if !ok {
		return nil
	}
	path, err := exportPath(req)
	if err != nil {
		return err
	}
	return selinux.CheckExport(m.deps.GuestLabels.Labeler(), path, p)
}

// startCommand starts QEMU with the process label, or with no change when the
// label is empty.
func (m *Manager) startCommand(cmd *exec.Cmd, label string) error {
	if label == "" {
		return cmd.Start()
	}
	return m.deps.GuestLabels.Labeler().StartLabelled(cmd, label)
}

// adoptGuestPair records the pair of a live guest found after a daemon
// restart, so the pair stays held after the guest's process ends.
func (m *Manager) adoptGuestPair(id string, pid int) {
	labels := m.deps.GuestLabels
	if !labels.Active() || pid <= 0 {
		return
	}
	p, ok := selinux.PidPair(labels.ProcRoot(), pid)
	if !ok {
		slog.Warn("Live guest runs with no SELinux pair; it gets one at its next start",
			"instanceId", id, "pid", pid)
		return
	}
	if err := labels.Adopt(id, p); err != nil {
		slog.Error("Failed to record the SELinux pair of a live guest", "instanceId", id, "pid", pid, "err", err)
	}
}

// retireGuest gives up the guest's pair and removes its runtime directory.
// The directory holds the pidfile that teardown takes as evidence of a live
// QEMU, so it goes only when there is no pidfile or its process is gone.
func (m *Manager) retireGuest(id string) {
	if err := m.deps.GuestLabels.Release(id); err != nil {
		slog.Warn("Failed to close the files of a released SELinux pair", "instanceId", id, "err", err)
	}
	if err := previousQEMUGone(id); err != nil {
		slog.Warn("Keeping the guest runtime directory", "instanceId", id, "err", err)
		return
	}
	dir, err := hostprocess.GuestDir(id)
	if err == nil {
		err = os.RemoveAll(dir)
	}
	if err != nil {
		slog.Warn("Failed to remove guest runtime directory", "instanceId", id, "err", err)
	}
}

// previousQEMUGone returns nil only when each of the guest's pidfiles, in its
// directory and at the flat path, is absent or names an exited QEMU. A launch
// removes both, and a pidfile is the only proof of exit.
func previousQEMUGone(id string) error {
	dir, err := hostprocess.GuestDir(id)
	if err != nil {
		return err
	}
	reads := []func() (int, error){
		func() (int, error) { return hostprocess.ReadPidFileFrom(dir, id) },
		func() (int, error) { return hostprocess.ReadPidFile(id) },
	}
	for _, read := range reads {
		pid, err := read()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("cannot read the QEMU pidfile: %w", err)
		}
		if !hostprocess.ProcessExited(pid) {
			return fmt.Errorf("QEMU pid %d may still run", pid)
		}
	}
	return nil
}

// iscsiByPath matches the by-path links of iSCSI block exports.
const iscsiByPath = "/dev/disk/by-path/*-iscsi-*"

// NewGuestLabels returns the pair allocator for the guests on this node. Its
// lock file is in runtimeDir, and dataDir holds the UEFI stores.
func NewGuestLabels(l selinux.Labeler, runtimeDir, dataDir string) *selinux.Allocator {
	return newGuestLabels(l, runtimeDir, dataDir, qemuProcRoot, nbd.NBDSocketDir(), iscsiByPath)
}

// newGuestLabels builds the allocator. A guest pidfile that names a live
// process the scan did not see fails the scan, so the files of a QEMU hidden
// from /proc are never taken as free.
func newGuestLabels(l selinux.Labeler, runtimeDir, dataDir, procRoot, nbdDir, iscsiGlob string) *selinux.Allocator {
	a := selinux.NewAllocator(l, filepath.Join(runtimeDir, "svirt.lock"), procRoot, func() ([]selinux.Object, error) {
		return guestLabelObjects(runtimeDir, dataDir, nbdDir, iscsiGlob)
	})
	a.SetScanCheck(func(seen map[int]bool) error {
		return checkPidFilesVisible(runtimeDir, slices.Collect(maps.Keys(seen)))
	})
	return a
}

// guestLabelObjects lists every file that can carry a guest's pair. The daemon
// owns the guest directories, console logs, fw_cfg blobs and UEFI stores; the
// EBS providers own the volume exports. A directory it cannot read is an error.
func guestLabelObjects(runtimeDir, dataDir, nbdDir, blockGlob string) ([]selinux.Object, error) {
	var objects []selinux.Object
	guests := filepath.Join(runtimeDir, hostprocess.GuestDirName)
	for _, g := range []struct {
		pattern string
		owned   bool
	}{
		{filepath.Join(guests, "*"), true},
		{filepath.Join(guests, "*", "*"), true},
		{filepath.Join(runtimeDir, "console-*"), true},
		{filepath.Join(runtimeDir, "fwcfg-*"), true},
		{filepath.Join(dataDir, uefiStoreDirName, "*", uefiVarsFileName), true},
		{filepath.Join(nbdDir, "nbd-*.sock"), false},
		{blockGlob, false},
	} {
		matches, err := strictGlob(g.pattern)
		if err != nil {
			return nil, err
		}
		for _, path := range matches {
			objects = append(objects, selinux.Object{Path: path, Owned: g.owned})
		}
	}
	return objects, nil
}

// strictGlob is filepath.Glob that returns the error of a directory it cannot
// read. A directory that does not exist, or a match that is not a directory
// where the pattern goes deeper, has no matches.
func strictGlob(pattern string) ([]string, error) {
	dir, base := filepath.Split(pattern)
	dir = filepath.Clean(dir)
	dirs := []string{dir}
	if hasMeta(dir) {
		var err error
		if dirs, err = strictGlob(dir); err != nil {
			return nil, err
		}
	}
	var matches []string
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", d, err)
		}
		for _, e := range entries {
			ok, err := filepath.Match(base, e.Name())
			if err != nil {
				return nil, err
			}
			if ok {
				matches = append(matches, filepath.Join(d, e.Name()))
			}
		}
	}
	return matches, nil
}

// hasMeta reports whether path holds a glob character.
func hasMeta(path string) bool { return strings.ContainsAny(path, `*?[\`) }
