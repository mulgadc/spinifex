package migrationworker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/runtime/host/command"
)

// Unit is what the daemon reads about a worker unit instance.
type Unit struct {
	UID          int
	ControlGroup string
	MainPID      int
	ActiveState  string
}

// Host starts, stops, cleans and reads worker units. Only Start, Stop and
// Clean need privilege.
type Host interface {
	Start(ctx context.Context, runID string) error
	Stop(ctx context.Context, runID string) error
	// Clean removes the state directory of a stopped unit. It returns nil
	// only when the directory is gone.
	Clean(ctx context.Context, runID string) error
	Unit(ctx context.Context, runID string) (Unit, error)
	// Running lists the run IDs of the worker units that systemd has loaded.
	Running(ctx context.Context) ([]string, error)
	// Populated reports whether a process is still in the cgroup. A cgroup
	// that no longer exists is empty.
	Populated(cgroup string) (bool, error)
	// InCgroup reports whether pid is a member of the cgroup itself.
	InCgroup(cgroup string, pid int) (bool, error)
}

// SystemHost is the Host of a node: the helper under sudo, systemctl for
// reads and the cgroup file system.
type SystemHost struct {
	// Helper is the root helper. Empty means HelperPath.
	Helper string
	// CgroupRoot is the cgroup2 mount. Empty means /sys/fs/cgroup.
	CgroupRoot string
	// Exec runs a command and returns its standard output. Nil runs it on the host.
	Exec func(ctx context.Context, privileged bool, name string, args ...string) ([]byte, error)
}

var _ Host = (*SystemHost)(nil)

func (h *SystemHost) exec(ctx context.Context, privileged bool, name string, args ...string) ([]byte, error) {
	if h.Exec != nil {
		return h.Exec(ctx, privileged, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if privileged {
		cmd = command.SudoCommandContext(ctx, name, args...)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (h *SystemHost) helper() string {
	if h.Helper != "" {
		return h.Helper
	}
	return HelperPath
}

func (h *SystemHost) cgroupPath(cgroup, file string) (string, error) {
	root := h.CgroupRoot
	if root == "" {
		root = "/sys/fs/cgroup"
	}
	rel := strings.TrimPrefix(cgroup, "/")
	if cgroup == "" || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("invalid control group %q", cgroup)
	}
	return filepath.Join(root, rel, file), nil
}

// Start runs the helper's start verb, which returns once the launcher runs.
func (h *SystemHost) Start(ctx context.Context, runID string) error {
	if !ValidRunID(runID) {
		return errors.New("invalid run ID")
	}
	_, err := h.exec(ctx, true, h.helper(), "start", runID)
	return err
}

// Stop runs the helper's stop verb, which returns once the unit is inactive.
func (h *SystemHost) Stop(ctx context.Context, runID string) error {
	if !ValidRunID(runID) {
		return errors.New("invalid run ID")
	}
	_, err := h.exec(ctx, true, h.helper(), "stop", runID)
	return err
}

// Clean runs the helper's clean verb, which refuses a unit that is not
// stopped and exits 0 only when the state directory is gone.
func (h *SystemHost) Clean(ctx context.Context, runID string) error {
	if !ValidRunID(runID) {
		return errors.New("invalid run ID")
	}
	_, err := h.exec(ctx, true, h.helper(), "clean", runID)
	return err
}

// Unit reads the instance's properties with an unprivileged systemctl show.
func (h *SystemHost) Unit(ctx context.Context, runID string) (Unit, error) {
	if !ValidRunID(runID) {
		return Unit{}, errors.New("invalid run ID")
	}
	out, err := h.exec(ctx, false, "systemctl", "show", "-p", "UID", "-p", "ControlGroup", "-p", "MainPID",
		"-p", "ActiveState", "--", UnitName(runID))
	if err != nil {
		return Unit{}, err
	}
	var u Unit
	for line := range strings.Lines(string(out)) {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "UID":
			// An unset UID is shown as [not set] or as the maximum value.
			if n, err := strconv.ParseUint(val, 10, 32); err == nil && n < 1<<31 {
				u.UID = int(n)
			} else {
				u.UID = -1
			}
		case "ControlGroup":
			u.ControlGroup = val
		case "MainPID":
			u.MainPID, _ = strconv.Atoi(val)
		case "ActiveState":
			u.ActiveState = val
		}
	}
	return u, nil
}

// Running lists the loaded worker instances with an unprivileged systemctl.
func (h *SystemHost) Running(ctx context.Context) ([]string, error) {
	out, err := h.exec(ctx, false, "systemctl", "list-units", "--all", "--plain", "--no-legend", "--no-pager",
		UnitPrefix+"*"+UnitSuffix)
	if err != nil {
		return nil, err
	}
	var ids []string
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		id, ok := strings.CutPrefix(f[0], UnitPrefix)
		if id, ok2 := strings.CutSuffix(id, UnitSuffix); ok && ok2 && ValidRunID(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// Populated reads cgroup.events.
func (h *SystemHost) Populated(cgroup string) (bool, error) {
	p, err := h.cgroupPath(cgroup, "cgroup.events")
	if err != nil {
		return false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "populated "); ok {
			return v != "0", nil
		}
	}
	return false, fmt.Errorf("%s has no populated line", p)
}

// InCgroup reads cgroup.procs. The daemon cannot read another UID's
// /proc/<pid>/cgroup, because its unit hides other users' processes.
func (h *SystemHost) InCgroup(cgroup string, pid int) (bool, error) {
	p, err := h.cgroupPath(cgroup, "cgroup.procs")
	if err != nil {
		return false, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	want := strconv.Itoa(pid)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == want {
			return true, nil
		}
	}
	return false, sc.Err()
}
