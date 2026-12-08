package preflight

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/runtime/host/hostos"
	"github.com/mulgadc/spinifex/spinifex/runtime/host/selinux"
	"golang.org/x/sys/unix"
)

const (
	osRelease      = "/etc/os-release"
	selinuxEnforce = "/sys/fs/selinux/enforce"
	selinuxConfig  = "/etc/selinux/config"
	// selinuxModulesDir is the policy store semodule writes; %s is the policy
	// type. It holds <priority>/<name> per module and disabled/<name> markers.
	selinuxModulesDir = "/var/lib/selinux/%s/active/modules"
	selinuxModule     = "spinifex"
	selinuxPriority   = 300
)

// selinuxLabel is a path whose SELinux type the Spinifex module sets. A path
// that is optional is checked only where it exists.
type selinuxLabel struct {
	path     string
	wantType string
	optional bool
}

// selinuxLabels are the paths a service or swapon fails on when their type is
// wrong. systemd cannot execute a var_lib_t script under enforcing.
var selinuxLabels = []selinuxLabel{
	{path: "/var/lib/spinifex/wait-for-nats.sh", wantType: "bin_t"},
	{path: "/var/lib/spinifex/nats-js-watchdog.sh", wantType: "bin_t"},
	{path: "/swapfile", wantType: "swapfile_t", optional: true},
	{path: "/etc/ipsec.secrets", wantType: "ipsec_key_file_t", optional: true},
}

// fileLabel is a variable so tests never need a host that stores SELinux labels.
var fileLabel = func(path string) (string, error) {
	buf := make([]byte, 256)
	n, err := unix.Lgetxattr(path, "security.selinux", buf)
	if err != nil {
		return "", err
	}
	return string(bytes.TrimRight(buf[:n], "\x00")), nil
}

// checkSELinux reports the SELinux mode, the Spinifex module and the labels it
// sets. The installer loads the module only on Oracle Linux, so another OS, or
// a host with no SELinux at all, gets no result.
func checkSELinux(root string) []Result {
	if osReleaseID(root) != "ol" {
		return nil
	}
	mode, err := os.ReadFile(filepath.Join(root, selinuxEnforce))
	if errors.Is(err, fs.ErrNotExist) {
		if _, cerr := os.Stat(filepath.Join(root, selinuxConfig)); cerr != nil {
			return nil
		}
		return []Result{{Path: selinuxConfig, Kind: "selinux", Status: Warning,
			Detail: "SELinux is disabled, so it confines nothing on this host"}}
	}
	if err != nil {
		return []Result{{Path: selinuxEnforce, Kind: "selinux", Status: Failed,
			Detail: fmt.Sprintf("cannot read the SELinux mode: %v", err)}}
	}

	results := []Result{checkSELinuxMode(strings.TrimSpace(string(mode)))}
	results = append(results, checkSELinuxModule(root))
	for _, l := range selinuxLabels {
		if r, ok := checkSELinuxLabel(root, l); ok {
			results = append(results, r)
		}
	}
	return append(results, checkGuestDomains(root))
}

// guestProcDir is the process table that checkGuestDomains reads.
const guestProcDir = "/proc"

// checkGuestDomains fails when a guest QEMU runs outside svirt_t, or shares
// its category pair with another guest. Either one means guests are not
// isolated from each other.
func checkGuestDomains(root string) Result {
	fail := func(detail string) Result {
		return Result{Path: guestProcDir, Kind: "selinux", Status: Failed, Detail: detail}
	}
	entries, err := os.ReadDir(filepath.Join(root, guestProcDir))
	if err != nil {
		return fail(fmt.Sprintf("cannot list processes: %v", err))
	}
	owner := map[selinux.Pair]int{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join(root, guestProcDir, e.Name())
		comm, err := os.ReadFile(filepath.Join(dir, "comm"))
		if err != nil || !hostos.IsQEMUProcess(string(comm)) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, "attr", "current"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fail(fmt.Sprintf("cannot read the label of QEMU pid %d: %v", pid, err))
		}
		label := strings.TrimRight(string(raw), "\x00\n")
		typ, p, ok := selinux.ParseLabel(label)
		if !ok || typ != selinux.ProcessType {
			return fail(fmt.Sprintf("guest QEMU pid %d runs as %q, not %s with a category pair; restart the instance with this release", pid, label, selinux.ProcessType))
		}
		if other, dup := owner[p]; dup {
			return fail(fmt.Sprintf("guest QEMU pids %d and %d share the category pair %s", other, pid, p.Level()))
		}
		owner[p] = pid
	}
	return Result{Path: guestProcDir, Kind: "selinux", Status: OK,
		Detail: fmt.Sprintf("%d guest QEMU processes in %s, each with its own category pair", len(owner), selinux.ProcessType)}
}

func checkSELinuxMode(mode string) Result {
	switch mode {
	case "1":
		return Result{Path: selinuxEnforce, Kind: "selinux", Status: OK, Detail: "enforcing"}
	case "0":
		return Result{Path: selinuxEnforce, Kind: "selinux", Status: Warning,
			Detail: "SELinux is permissive and enforces nothing; when every selinux check is OK, run 'setenforce 1' and set SELINUX=enforcing in " + selinuxConfig}
	default:
		return Result{Path: selinuxEnforce, Kind: "selinux", Status: Failed,
			Detail: fmt.Sprintf("unknown SELinux mode %q", mode)}
	}
}

// checkSELinuxModule passes only when the priority-300 spinifex module is the
// one in effect: present, not disabled, and not overridden at a higher priority.
func checkSELinuxModule(root string) Result {
	dir := fmt.Sprintf(selinuxModulesDir, selinuxPolicyType(root))
	fail := func(detail string) Result {
		return Result{Path: dir, Kind: "selinux", Status: Failed, Detail: detail}
	}
	entries, err := os.ReadDir(filepath.Join(root, dir))
	switch {
	case errors.Is(err, fs.ErrPermission):
		return Result{Path: dir, Kind: "selinux", Status: Warning,
			Detail: "cannot read the SELinux policy store; run 'sudo spx admin preflight' to check the spinifex module"}
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return fail(err.Error())
	}
	loaded, top := false, 0
	for _, e := range entries {
		prio, perr := strconv.Atoi(e.Name())
		if perr != nil || !e.IsDir() {
			continue
		}
		if _, serr := os.Stat(filepath.Join(root, dir, e.Name(), selinuxModule)); serr != nil {
			continue
		}
		loaded = loaded || prio == selinuxPriority
		top = max(top, prio)
	}
	if !loaded {
		return fail("the spinifex SELinux module is not loaded at priority 300; re-run the Spinifex installer")
	}
	if top > selinuxPriority {
		return fail(fmt.Sprintf("a spinifex module at priority %d overrides the one the installer loads; remove it with 'semodule -X %d -r spinifex'", top, top))
	}
	if _, err := os.Stat(filepath.Join(root, dir, "disabled", selinuxModule)); err == nil {
		return fail("the spinifex SELinux module is disabled; run 'semodule -e spinifex'")
	}
	return Result{Path: dir, Kind: "selinux", Status: OK}
}

// osReleaseID returns ID from os-release, or "" when the file or key is absent.
func osReleaseID(root string) string {
	return configValue(filepath.Join(root, osRelease), "ID", "")
}

// selinuxPolicyType reads SELINUXTYPE from the config, as libselinux does,
// and falls back to the targeted policy.
func selinuxPolicyType(root string) string {
	return configValue(filepath.Join(root, selinuxConfig), "SELINUXTYPE", "targeted")
}

// configValue returns the last non-empty KEY=value in a shell-style file, with
// quotes removed, or def when the file or key is absent.
func configValue(path, key, def string) string {
	f, err := os.Open(path)
	if err != nil {
		return def
	}
	defer func() { _ = f.Close() }()
	val := def
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), key+"="); ok {
			if v = strings.Trim(v, `"'`); v != "" {
				val = v
			}
		}
	}
	return val
}

func checkSELinuxLabel(root string, l selinuxLabel) (Result, bool) {
	label, err := fileLabel(filepath.Join(root, l.path))
	if errors.Is(err, fs.ErrNotExist) {
		if l.optional {
			return Result{}, false
		}
		return Result{Path: l.path, Kind: "selinux", Status: Missing, Detail: err.Error()}, true
	}
	if err != nil {
		return Result{Path: l.path, Kind: "selinux", Status: Failed,
			Detail: fmt.Sprintf("cannot read the SELinux label: %v", err)}, true
	}
	// A context is user:role:type:level, and the level can hold more colons.
	parts := strings.SplitN(label, ":", 4)
	if len(parts) >= 3 && parts[2] == l.wantType {
		return Result{Path: l.path, Kind: "selinux", Status: OK}, true
	}
	return Result{Path: l.path, Kind: "selinux", Status: Failed,
		Detail: fmt.Sprintf("labelled %q, want type %s; run 'restorecon -F %s'", label, l.wantType, l.path)}, true
}
