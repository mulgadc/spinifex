// Package selinux runs guest QEMU processes under sVirt: each guest gets the
// svirt_t domain with its own MCS category pair, and only that guest's files
// carry the pair. Every call does nothing on a host where sVirt is inactive.
package selinux

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"

	goselinux "github.com/opencontainers/selinux/go-selinux"
)

// Types from the targeted policy that svirt_t already has rules for.
const (
	ProcessType = "svirt_t"
	ImageType   = "svirt_image_t"
	RunDirType  = "qemu_var_run_t"
)

// NBDKitLabel is the label nbdkit runs with. Guests may connect only to
// sockets of this domain, which the Spinifex policy module defines.
const NBDKitLabel = "system_u:system_r:spinifex_nbd_t:s0-s0:c0.c1023"

// UEFIDirLabel is the label of the UEFI store directories, which svirt_t may
// search but not write.
const UEFIDirLabel = "system_u:object_r:virt_image_t:s0"

// ClosedLevel is the full category range. A guest holds two categories, so no
// guest dominates it, and a file at this level is open to no guest.
const ClosedLevel = "s0:c0.c1023"

// maxCategory is the highest MCS category in the targeted policy.
const maxCategory = 1023

// Pair is a guest's MCS category pair, with Lo < Hi.
type Pair struct {
	Lo, Hi uint16
}

// Level is the MLS level of the pair, in the form the kernel prints it.
func (p Pair) Level() string { return fmt.Sprintf("s0:c%d,c%d", p.Lo, p.Hi) }

func (p Pair) valid() bool { return p.Lo < p.Hi && p.Hi <= maxCategory }

// ProcessLabel is the label a guest QEMU runs with.
func ProcessLabel(p Pair) string { return "system_u:system_r:" + ProcessType + ":" + p.Level() }

// ImageLabel is the label of a guest's disk, firmware, console and fw_cfg files.
func ImageLabel(p Pair) string { return "system_u:object_r:" + ImageType + ":" + p.Level() }

// RunDirLabel is the label of a guest's runtime directory. The files QEMU
// creates in it take its type and level.
func RunDirLabel(p Pair) string { return "system_u:object_r:" + RunDirType + ":" + p.Level() }

// ParseLabel returns the type and the category pair of a context. ok is false
// when the level is not exactly two categories in s0.
func ParseLabel(label string) (typ string, p Pair, ok bool) {
	parts := strings.SplitN(strings.TrimRight(strings.TrimSpace(label), "\x00"), ":", 4)
	if len(parts) != 4 {
		return "", Pair{}, false
	}
	p, ok = parseLevel(parts[3])
	return parts[2], p, ok
}

func parseLevel(level string) (Pair, bool) {
	cats, found := strings.CutPrefix(level, "s0:")
	if !found {
		return Pair{}, false
	}
	lo, hi, found := strings.Cut(cats, ",")
	if !found {
		return Pair{}, false
	}
	l, lerr := parseCategory(lo)
	h, herr := parseCategory(hi)
	p := Pair{Lo: l, Hi: h}
	if lerr != nil || herr != nil || !p.valid() {
		return Pair{}, false
	}
	return p, true
}

func parseCategory(s string) (uint16, error) {
	n, found := strings.CutPrefix(s, "c")
	if !found {
		return 0, fmt.Errorf("category %q has no c prefix", s)
	}
	v, err := strconv.ParseUint(n, 10, 16)
	return uint16(v), err
}

// Closed returns label with its level replaced by ClosedLevel.
func Closed(label string) (string, error) {
	parts := strings.SplitN(strings.TrimRight(strings.TrimSpace(label), "\x00"), ":", 4)
	if len(parts) < 3 {
		return "", fmt.Errorf("label %q is not user:role:type[:level]", label)
	}
	return strings.Join(parts[:3], ":") + ":" + ClosedLevel, nil
}

// Labeler is the kernel interface for labels. Host is the real one; tests use
// a fake that records calls.
type Labeler interface {
	// Active reports whether guests run under sVirt on this host.
	Active() bool
	FileLabel(path string) (string, error)
	SetFileLabel(path, label string) error
	// StartLabelled starts cmd with the process label. An empty label starts
	// cmd with no change. On error, no process is left running.
	StartLabelled(cmd *exec.Cmd, label string) error
}

// Host is the Labeler for the running kernel.
type Host struct{}

var _ Labeler = Host{}

// osReleaseID is a variable so tests can run on any build host.
var osReleaseID = sync.OnceValue(func() string { return readOSReleaseID("/etc/os-release") })

// Active is true when SELinux is enabled on Oracle Linux, the hosts the
// installer loads the Spinifex policy module on.
func (Host) Active() bool { return goselinux.GetEnabled() && osReleaseID() == "ol" }

func (Host) FileLabel(path string) (string, error) { return goselinux.FileLabel(path) }

// SetFileLabel follows a symlink, so a by-path link labels the device node.
func (Host) SetFileLabel(path, label string) error { return goselinux.SetFileLabel(path, label) }

// StartLabelled sets the exec label on a locked thread and forks from it. The
// thread is never unlocked, so it exits and the label reaches no other exec.
// The child's label is read back, and a child with another label is killed.
func (Host) StartLabelled(cmd *exec.Cmd, label string) error {
	if label == "" {
		return cmd.Start()
	}
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := goselinux.SetExecLabel(label); err != nil {
			errc <- fmt.Errorf("set exec label %s: %w", label, err)
			return
		}
		errc <- cmd.Start()
	}()
	if err := <-errc; err != nil {
		return err
	}
	got, err := goselinux.PidLabel(cmd.Process.Pid)
	if err == nil && got != label {
		err = fmt.Errorf("process runs as %q, want %q", got, label)
	}
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("check label of pid %d: %w", cmd.Process.Pid, err)
	}
	return nil
}

// readOSReleaseID returns ID from an os-release file, or "" when absent.
func readOSReleaseID(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	id := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "ID="); ok {
			id = strings.Trim(v, `"'`)
		}
	}
	return id
}

// ErrNoFreePair is returned when every category pair is in use on the node.
var ErrNoFreePair = errors.New("no free SELinux category pair on this node")

// PidPair reads the pair of a live process under procRoot. ok is false when
// the process is gone or runs with no pair.
func PidPair(procRoot string, pid int) (Pair, bool) {
	data, err := os.ReadFile(fmt.Sprintf("%s/%d/attr/current", procRoot, pid))
	if err != nil {
		return Pair{}, false
	}
	_, p, ok := ParseLabel(string(data))
	return p, ok
}
