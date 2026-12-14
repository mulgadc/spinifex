package vm

import (
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/runtime/host/hostos"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
)

// qemuProcRoot is the /proc mount scanned for live QEMU processes.
// Overridden in tests to avoid depending on the real host process table.
var qemuProcRoot = "/proc"

// scanLiveQEMUPIDs walks procRoot for processes whose comm names a QEMU
// guest. procRoot is a parameter so tests point it at a fabricated directory
// instead of spawning a real QEMU binary.
func scanLiveQEMUPIDs(procRoot string) ([]int, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}

	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(procRoot, entry.Name(), "comm"))
		if err != nil {
			continue
		}
		if hostos.IsQEMUProcess(string(comm)) {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// pidFileOwners reads every "<instance-id>.pid" file in runtimeDir and in
// each guest directory under it, and returns the PID -> instance ID it names, regardless of whether that
// instance still exists in Snapshot(). QEMU itself writes these via
// -pidfile, so an entry here is a claim this daemon made at some point --
// not necessarily one it still stands behind.
func pidFileOwners(runtimeDir string) map[int]string {
	owners := make(map[int]string)
	addPidFiles(owners, runtimeDir)
	guests, err := os.ReadDir(filepath.Join(runtimeDir, hostprocess.GuestDirName))
	if err != nil {
		return owners
	}
	for _, guest := range guests {
		if guest.IsDir() {
			addPidFiles(owners, filepath.Join(runtimeDir, hostprocess.GuestDirName, guest.Name()))
		}
	}
	return owners
}

// addPidFiles records the owner of each <id>.pid file directly in dir.
func addPidFiles(owners map[int]string, dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".pid")
		if !ok {
			continue
		}
		if pid, err := hostprocess.ReadPidFileFrom(dir, id); err == nil {
			owners[pid] = id
		}
	}
}

// qemuOrphan is a live QEMU PID with no matching instance in
// Snapshot(). hasPidFile distinguishes two very different situations: a
// pidfile this daemon itself wrote (instanceID is that pidfile's claim,
// positively this daemon's process) versus no pidfile at all (could be
// another tenant's process on a shared host).
type qemuOrphan struct {
	pid        int
	instanceID string
	hasPidFile bool
}

// classifyQEMUOrphans returns every live QEMU PID not vouched for by
// a pidfile naming a known instance. This is the gap classifyRestoredInstances
// cannot see, since it only walks Snapshot(). It refuses to answer when a
// pidfile names a live pid the scan missed, since the view is then partial.
func classifyQEMUOrphans(procRoot, runtimeDir string, known map[string]bool) ([]qemuOrphan, error) {
	live, err := scanLiveQEMUPIDs(procRoot)
	if err != nil {
		return nil, err
	}
	if err := checkPidFilesVisible(runtimeDir, live); err != nil {
		return nil, err
	}
	if len(live) == 0 {
		return nil, nil
	}

	owners := pidFileOwners(runtimeDir)
	var orphans []qemuOrphan
	for _, pid := range live {
		id, hasPidFile := owners[pid]
		if hasPidFile && known[id] {
			continue // legitimate, tracked instance
		}
		orphans = append(orphans, qemuOrphan{pid: pid, instanceID: id, hasPidFile: hasPidFile})
	}
	return orphans, nil
}

// reportRecordlessQEMUOrphans logs, but never kills, a QEMU process
// with no instance record. A pidfile in runtimeDir naming an unknown
// instance positively identifies the process as this daemon's own stale
// orphan (logged distinctly, safe for an operator to reap by hand); no
// pidfile at all could belong to another tenant/daemon on a shared host, so
// it is logged as unowned. Neither case signals the process automatically:
// a false positive here would destroy a running customer VM. Call only
// after Restore has finished loading and relaunching every known instance.
func (m *Manager) reportRecordlessQEMUOrphans() {
	known := make(map[string]bool)
	for _, instance := range m.Snapshot() {
		known[instance.ID] = true
	}

	orphans, err := classifyQEMUOrphans(qemuProcRoot, hostprocess.RuntimeDir(), known)
	if err != nil {
		slog.Warn("recordless QEMU orphan scan failed", "error", err)
		return
	}
	for _, o := range orphans {
		if o.hasPidFile {
			slog.Warn("QEMU process has a stale spinifex pidfile with no matching instance record; not killing, safe to reap manually",
				"pid", o.pid, "instanceId", o.instanceID)
			continue
		}
		slog.Warn("QEMU process has no spinifex pidfile at all; not killing, ownership unconfirmed",
			"pid", o.pid)
	}
}
