//go:build e2e

package single

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/require"
)

// The isolation probes make the kernel deny access on purpose, so they run
// only when the workflow asks, after the zero-AVC window has closed.
const svirtIsolationEnv = "SPINIFEX_E2E_SVIRT_ISOLATION"

// svirtProbeEnv makes this binary a probe: it opens one path and exits.
const svirtProbeEnv = "SPINIFEX_SVIRT_PROBE"

const (
	svirtRuntimeDir = "/run/spinifex"
	svirtSetupSh    = "/tmp/setup.sh"
	svirtTarball    = "/tmp/spinifex.tar.gz"

	probeOpened = 0
	probeDenied = 13
)

// svirtClosedLevel is the level a stopped guest's kept files go to.
const svirtClosedLevel = "s0:c0.c1023"

var (
	svirtLevelRe  = regexp.MustCompile(`^system_u:system_r:svirt_t:(s0:c\d+,c\d+)$`)
	svirtVolumeRe = regexp.MustCompile(`server\.path=([^,\x00]*/nbd-[^,\x00/]*\.sock)`)
	svirtVarsRe   = regexp.MustCompile(`file=([^,\x00]*/vars\.fd)`)
	svirtAVCField = regexp.MustCompile(`\b(scontext|tcontext|tclass)=(\S+)`)
)

// svirtProbeMain opens one file or connects to one socket. The exit code
// carries the result, so the probe needs no output the policy might deny.
func svirtProbeMain(args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: file|sock <path>")
		return 2
	}
	var err error
	switch args[0] {
	case "file":
		var f *os.File
		if f, err = os.Open(args[1]); err == nil {
			_ = f.Close()
		}
	case "sock":
		var c net.Conn
		if c, err = net.DialTimeout("unix", args[1], 5*time.Second); err == nil {
			_ = c.Close()
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown probe kind %q\n", args[0])
		return 2
	}
	switch {
	case err == nil:
		return probeOpened
	case errors.Is(err, syscall.EACCES):
		return probeDenied
	}
	fmt.Fprintln(os.Stderr, err)
	return 1
}

// svirtGuest is one guest's QEMU label and the files the probes open.
type svirtGuest struct {
	id    string
	pid   int
	level string
	creds []string // setpriv flags for the QEMU's uid, gid and groups
	files []svirtTarget
}

type svirtTarget struct {
	name, kind, path string
}

// runSELinuxGuestIsolation shows that one guest's sVirt label cannot open the
// files of another guest, or the files a stopped guest left behind.
func runSELinuxGuestIsolation(t *testing.T, fix *Fixture) {
	if os.Getenv(svirtIsolationEnv) == "" {
		t.Skipf("%s is not set; the isolation probes run in their own audit window", svirtIsolationEnv)
	}
	harness.Phase(t, "Single — sVirt guest isolation")
	mode := strings.TrimSpace(sudoOut(t, "getenforce"))
	require.Equal(t, "Enforcing", mode, "the isolation probes need an enforcing host")

	windowStart := auditTimestamp(t)
	instType, _ := harness.DiscoverNanoInstanceType(t, fix.Harness)
	keyName, keyPath := harness.EnsureKeyPair(t, fix.Harness)
	amiID := needAMI(t, fix)
	vpc := harness.EnsureDefaultVPC(t, fix.Harness)

	harness.Step(t, "launch guests A and B")
	idA := launchBaselineInstance(t, fix, amiID, instType, keyName, vpc.SubnetID, []string{vpc.SGID})
	idB := launchBaselineInstance(t, fix, amiID, instType, keyName, vpc.SubnetID, []string{vpc.SGID})
	a, b := svirtGuestFiles(t, idA, svirtQEMUPid(t, idA)), svirtGuestFiles(t, idB, svirtQEMUPid(t, idB))
	harness.Detail(t, "guest_a", idA+" "+a.level)
	harness.Detail(t, "guest_b", idB+" "+b.level)
	require.NotEqual(t, a.level, b.level, "two guests share a category pair")

	probe := svirtProbeBinary(t)
	labelA := "system_u:system_r:svirt_t:" + a.level

	harness.Step(t, "rerun the installer's SELinux stage while A runs")
	before := svirtFileLabels(t, a)
	svirtRerunSetup(t)
	require.Equal(t, before, svirtFileLabels(t, a), "the installer changed the labels of a live guest")
	svirtDiskIO(t, fix, idA, keyPath)

	harness.Step(t, "reboot A; the new QEMU keeps A's pair and A's volume")
	_, err := fix.AWS.EC2.RebootInstances(&ec2.RebootInstancesInput{InstanceIds: []*string{aws.String(idA)}})
	require.NoError(t, err, "reboot-instances %s", idA)
	rebooted := svirtGuestFiles(t, idA, svirtWaitForNewQEMU(t, idA, a.pid))
	require.Equal(t, a.level, rebooted.level, "the reboot changed A's category pair")
	require.Equal(t, a.files[0].path, rebooted.files[0].path, "the reboot changed A's volume export")
	harness.WaitForInstanceState(t, fix.AWS, idA, "running")
	svirtDiskIO(t, fix, idA, keyPath)
	a = rebooted

	harness.Step(t, "A's label opens A's files")
	for _, f := range a.files {
		require.Equalf(t, probeOpened, runProbe(t, probe, labelA, a.creds, f), "%s %s at A's label", f.name, f.path)
	}
	harness.Step(t, "A's label cannot open B's files")
	for _, f := range b.files {
		require.Equalf(t, probeDenied, runProbe(t, probe, labelA, a.creds, f), "%s %s at A's label", f.name, f.path)
	}

	harness.Step(t, "stop A and restart the daemon; A's old pair cannot open A's kept files")
	_, err = fix.AWS.EC2.StopInstances(&ec2.StopInstancesInput{InstanceIds: []*string{aws.String(idA)}})
	require.NoError(t, err, "stop-instances %s", idA)
	harness.WaitForInstanceState(t, fix.AWS, idA, "stopped")
	restartSpinifexDaemon(t)
	waitForControlPlaneReady(t, fix.AWS, idA)
	for _, f := range a.files {
		if f.name != "console log" && f.name != "vars.fd" {
			continue
		}
		require.Equalf(t, svirtClosedLevel, svirtLevelOf(sudoOut(t, "stat", "-c", "%C", f.path)),
			"%s of stopped guest A is not at the closed level", f.name)
		require.Equalf(t, probeDenied, runProbe(t, probe, labelA, a.creds, f), "%s %s at A's old label", f.name, f.path)
	}

	harness.Step(t, "the audit log holds only the denials the probes caused")
	svirtExpectOnlyProbeDenials(t, windowStart, labelA, a.level)
}

// svirtGuestFiles reads the guest's label and the paths of its files from its
// QEMU process.
func svirtGuestFiles(t *testing.T, id string, pid int) svirtGuest {
	t.Helper()
	dir := filepath.Join(svirtRuntimeDir, "vm", id)
	pidFile := svirtPidFile(id)

	label := strings.TrimRight(sudoOut(t, "cat", fmt.Sprintf("/proc/%d/attr/current", pid)), "\x00\n")
	m := svirtLevelRe.FindStringSubmatch(label)
	require.NotNilf(t, m, "guest %s QEMU runs as %q, not svirt_t with a category pair", id, label)

	cmdline := sudoOut(t, "cat", fmt.Sprintf("/proc/%d/cmdline", pid))
	vol := svirtVolumeRe.FindStringSubmatch(cmdline)
	require.NotNilf(t, vol, "guest %s QEMU has no NBD socket volume", id)
	vars := svirtVarsRe.FindStringSubmatch(cmdline)
	require.NotNilf(t, vars, "guest %s QEMU has no UEFI vars.fd", id)

	g := svirtGuest{id: id, pid: pid, level: m[1], creds: svirtCreds(t, pid), files: []svirtTarget{
		{"volume socket", "sock", vol[1]},
		{"vars.fd", "file", vars[1]},
		{"console log", "file", filepath.Join(svirtRuntimeDir, "console-"+id+".log")},
		{"qmp socket", "sock", filepath.Join(dir, "qmp-"+id+".sock")},
		{"telemetry qmp socket", "sock", filepath.Join(dir, "qmp-telemetry-"+id+".sock")},
		{"serial socket", "sock", filepath.Join(dir, "serial-"+id+".sock")},
		{"pidfile", "file", pidFile},
	}}
	for _, f := range g.files {
		out, err := exec.Command("sudo", "-n", "test", "-e", f.path).CombinedOutput()
		require.NoErrorf(t, err, "guest %s %s %s is missing: %s", id, f.name, f.path, out)
	}
	return g
}

func svirtPidFile(id string) string {
	return filepath.Join(svirtRuntimeDir, "vm", id, id+".pid")
}

// svirtQEMUPid reads the pid of the guest's QEMU from its pidfile.
func svirtQEMUPid(t *testing.T, id string) int {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(sudoOut(t, "cat", svirtPidFile(id))))
	require.NoError(t, err, "pidfile %s", svirtPidFile(id))
	return pid
}

// svirtWaitForNewQEMU waits until the guest's pidfile names a live process
// other than old, and returns its pid.
func svirtWaitForNewQEMU(t *testing.T, id string, old int) int {
	t.Helper()
	var last string
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		out, err := exec.Command("sudo", "-n", "cat", svirtPidFile(id)).Output()
		last = strings.TrimSpace(string(out))
		if pid, perr := strconv.Atoi(last); err == nil && perr == nil && pid != old {
			if exec.Command("sudo", "-n", "test", "-e", fmt.Sprintf("/proc/%d", pid)).Run() == nil {
				return pid
			}
		}
		time.Sleep(2 * time.Second)
	}
	require.FailNowf(t, "no new QEMU", "guest %s pidfile still reads %q, old pid %d", id, last, old)
	return 0
}

// svirtProbeBinary copies this binary to a file with the QEMU executable type,
// the one file type svirt_t can be entered from.
func svirtProbeBinary(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	dst := filepath.Join("/var/tmp", fmt.Sprintf("spx-svirt-probe-%d", os.Getpid()))
	sudoOut(t, "install", "-m", "0755", self, dst)
	t.Cleanup(func() { _ = exec.Command("sudo", "-n", "rm", "-f", dst).Run() })
	sudoOut(t, "chcon", "-t", "qemu_exec_t", dst)
	return dst
}

// svirtCreds returns setpriv flags for the uid, gid and groups of a process.
func svirtCreds(t *testing.T, pid int) []string {
	t.Helper()
	ids := map[string][]string{}
	for _, line := range strings.Split(sudoOut(t, "cat", fmt.Sprintf("/proc/%d/status", pid)), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && (k == "Uid" || k == "Gid" || k == "Groups") {
			ids[k] = strings.Fields(v)
		}
	}
	require.NotEmptyf(t, ids["Uid"], "process %d has no Uid", pid)
	require.NotEmptyf(t, ids["Gid"], "process %d has no Gid", pid)
	creds := []string{"--reuid=" + ids["Uid"][0], "--regid=" + ids["Gid"][0], "--clear-groups"}
	if len(ids["Groups"]) > 0 {
		creds[2] = "--groups=" + strings.Join(ids["Groups"], ",")
	}
	return creds
}

// runProbe opens target at label with the guest QEMU's credentials, so only
// SELinux can deny it, and returns the probe's exit code. A code other than
// opened or denied means the probe itself did not run.
func runProbe(t *testing.T, probe, label string, creds []string, target svirtTarget) int {
	t.Helper()
	args := append([]string{"-n", "env", svirtProbeEnv + "=1", "setpriv"}, creds...)
	args = append(args, "runcon", label, probe, target.kind, target.path)
	cmd := exec.Command("sudo", args...)
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		require.ErrorAsf(t, err, &exitErr, "run probe: %s", out)
		code = exitErr.ExitCode()
	}
	if code != probeOpened && code != probeDenied {
		t.Fatalf("probe of %s %s at %s exited %d: %s", target.name, target.path, label, code, out)
	}
	return code
}

// svirtFileLabels returns the label of each of the guest's files and of its
// runtime and UEFI store directories.
func svirtFileLabels(t *testing.T, g svirtGuest) map[string]string {
	t.Helper()
	paths := []string{filepath.Join(svirtRuntimeDir, "vm", g.id)}
	for _, f := range g.files {
		paths = append(paths, f.path)
		if f.name == "vars.fd" {
			paths = append(paths, filepath.Dir(f.path), filepath.Dir(filepath.Dir(f.path)))
		}
	}
	labels := make(map[string]string, len(paths))
	for _, p := range paths {
		labels[p] = strings.TrimSpace(sudoOut(t, "stat", "-c", "%C", p))
	}
	return labels
}

// svirtRerunSetup runs the installer's SELinux stage again, as an upgrade does.
func svirtRerunSetup(t *testing.T) {
	t.Helper()
	for _, p := range []string{svirtSetupSh, svirtTarball} {
		_, err := os.Stat(p)
		require.NoErrorf(t, err, "the installer the cell ran is gone: %s", p)
	}
	cmd := exec.Command("bash", svirtSetupSh)
	cmd.Env = append(os.Environ(),
		"SETUP_STAGES=selinux",
		"INSTALL_SPINIFEX_TARBALL="+svirtTarball,
		"INSTALL_SPINIFEX_SKIP_APT=1",
		"INSTALL_SPINIFEX_SKIP_AWS=1",
		"INSTALL_SPINIFEX_SKIP_NEWGRP=1",
	)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "setup.sh SETUP_STAGES=selinux: %s", out)
}

// svirtDiskIO writes and syncs data on the guest's root disk, drops the guest
// page cache and reads it back, so each block goes through QEMU to the volume.
// It uses no O_DIRECT: the guest's Rust dd uses buffers that O_DIRECT refuses.
func svirtDiskIO(t *testing.T, fix *Fixture, id, keyPath string) {
	t.Helper()
	tgt := harness.SSHTarget{User: "ubuntu", Host: instancePublicIP(t, fix, id), Port: 22, KeyPath: keyPath}
	const script = "set -e; f=/var/tmp/svirt-io; " +
		"head -c 8388608 /dev/urandom >$f.src; cp $f.src $f; sync; " +
		"echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null; " +
		"cmp $f.src $f; rm -f $f $f.src; echo ok"
	out, err := harness.GuestExecRetrying(tgt, "bash -c '"+script+"'", 30*time.Second, 5*time.Minute, 5*time.Second)
	require.NoErrorf(t, err, "disk I/O in guest %s: %s", id, out)
	require.Contains(t, out, "ok")
}

// svirtExpectOnlyProbeDenials fails on any audit record since start that the
// probes did not cause: each must come from A's label and name a file at
// another level. It also fails when there is none, as then nothing was denied.
func svirtExpectOnlyProbeDenials(t *testing.T, start, labelA, levelA string) {
	t.Helper()
	args := append([]string{"-n", "env", "LC_ALL=C", "ausearch", "--input-logs", "-m", "AVC,USER_AVC,SELINUX_ERR", "-ts"}, strings.Fields(start)...)
	out, err := exec.Command("sudo", args...).CombinedOutput()
	if err != nil && strings.Contains(string(out), "<no matches>") {
		t.Fatalf("the probes caused no audit record; the denials were not logged")
	}
	require.NoErrorf(t, err, "ausearch: %s", out)
	n := 0
	for _, line := range strings.Split(string(out), "\n") {
		kind, _, _ := strings.Cut(line, " ")
		if kind != "type=AVC" && kind != "type=USER_AVC" && kind != "type=SELINUX_ERR" {
			continue
		}
		fields := map[string]string{}
		for _, m := range svirtAVCField.FindAllStringSubmatch(line, -1) {
			fields[m[1]] = m[2]
		}
		if kind != "type=AVC" || fields["scontext"] != labelA ||
			svirtLevelOf(fields["tcontext"]) == levelA || svirtLevelOf(fields["tcontext"]) == "" {
			t.Errorf("unexpected audit record: %s", line)
			continue
		}
		n++
	}
	require.Positive(t, n, "no AVC record from the probes")
	harness.Detail(t, "probe_denials", strconv.Itoa(n))
}

// svirtLevelOf returns the MLS level of a context, or "" when it has none.
func svirtLevelOf(ctx string) string {
	parts := strings.SplitN(strings.TrimSpace(ctx), ":", 4)
	if len(parts) != 4 {
		return ""
	}
	return parts[3]
}

// auditTimestamp is the node's time in the form ausearch -ts reads: the
// locale's %x date, which has a two-digit year in the C locale.
func auditTimestamp(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("env", "LC_ALL=C", "date", "+%x %T").Output()
	require.NoError(t, err, "date")
	return strings.TrimSpace(string(out))
}

func sudoOut(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("sudo", append([]string{"-n"}, args...)...).Output()
	var stderr []byte
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		stderr = exitErr.Stderr
	}
	require.NoErrorf(t, err, "sudo %s: %s", strings.Join(args, " "), stderr)
	return string(out)
}
