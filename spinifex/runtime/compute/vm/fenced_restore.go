package vm

import (
	"bytes"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"golang.org/x/sys/unix"
)

// holdSurvivingFencedQEMU handles a QEMU that a volume fence left running across
// a daemon restart: it kills it when verified, and counts the guest when the
// process cannot be shown gone, so its capacity stays charged.
func (m *Manager) holdSurvivingFencedQEMU(instance *VM) {
	verified, gone := killVerifiedQEMU(instance.ID)
	if gone {
		return
	}
	if !verified {
		names, err := liveQEMUNames(qemuProcRoot)
		if err != nil || !names[instance.ID] {
			return
		}
	}
	if m.deps.Resources == nil || instance.InstanceType == "" {
		return
	}
	if err := m.deps.Resources.AllocateAdopted(instance.InstanceType); err != nil {
		slog.Warn("Could not count a fenced instance's surviving QEMU", "instance", instance.ID, "err", err)
		return
	}
	slog.Warn("A fenced instance's QEMU survived the restart; its capacity stays charged", "instance", instance.ID)
	instance.chargeReturned.Store(false)
}

// killVerifiedQEMU kills instanceID's QEMU only when the PID in its PID file runs
// a process that names the instance in -name guest=. The signal and the exit wait
// go through a pidfd, so a PID reused after the check is never signalled.
func killVerifiedQEMU(instanceID string) (verified, gone bool) {
	pid, err := hostprocess.ReadGuestPid(instanceID)
	if err != nil || pid <= 0 {
		return false, false
	}
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return false, false
	}
	defer func() { _ = unix.Close(fd) }()
	if !processNamesInstance(qemuProcRoot, pid, instanceID) {
		slog.Warn("PID file of a fenced instance names another process; removing the stale file, not signalling it",
			"instance", instanceID, "pid", pid)
		_ = hostprocess.RemoveGuestPid(instanceID)
		return false, false
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		slog.Warn("Could not kill a fenced instance's surviving QEMU", "instance", instanceID, "pid", pid, "err", err)
		return true, false
	}
	if !pidfdExits(fd, int(fencedQEMUKillTimeout.Milliseconds())) {
		slog.Warn("A fenced instance's surviving QEMU did not exit after SIGKILL", "instance", instanceID, "pid", pid)
		return true, false
	}
	_ = hostprocess.RemoveGuestPid(instanceID)
	return true, true
}

// pidfdExits waits up to timeoutMs for the process behind fd to exit.
func pidfdExits(fd, timeoutMs int) bool {
	if fd < 0 || fd > math.MaxInt32 {
		return false
	}
	for {
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, timeoutMs)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err == nil && n > 0
	}
}

// processNamesInstance reports whether process pid under procRoot was started
// with "-name guest=<instanceID>,...", which every QEMU launch passes.
func processNamesInstance(procRoot string, pid int, instanceID string) bool {
	cmdline, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return false
	}
	return guestName(cmdline) == instanceID
}

// guestName returns the instance ID in a "-name guest=<id>,..." argument of a
// NUL-separated command line, or "".
func guestName(cmdline []byte) string {
	args := bytes.Split(bytes.TrimRight(cmdline, "\x00"), []byte{0})
	for i := 0; i+1 < len(args); i++ {
		if string(args[i]) != "-name" {
			continue
		}
		if guest, ok := strings.CutPrefix(string(args[i+1]), "guest="); ok {
			id, _, _ := strings.Cut(guest, ",")
			return id
		}
	}
	return ""
}

// liveQEMUNames returns the instance IDs that live QEMU processes under procRoot
// name in their -name argument.
func liveQEMUNames(procRoot string) (map[string]bool, error) {
	pids, err := scanLiveQEMUPIDs(procRoot)
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(pids))
	for _, pid := range pids {
		cmdline, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"))
		if err != nil {
			continue
		}
		if id := guestName(cmdline); id != "" {
			names[id] = true
		}
	}
	return names, nil
}
