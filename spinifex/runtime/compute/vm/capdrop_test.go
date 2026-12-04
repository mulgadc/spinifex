package vm

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const seededCap = "net_raw"

// TestQEMULaunchDropsChildCapabilities measures the capability masks of a
// process launched the way QEMU is launched, through the same Config.Execute
// path the daemon uses.
//
// The measurement must run as a non-root identity holding a seeded ambient
// capability: root's permitted set survives exec regardless of the wrapper,
// and an unprivileged process without an ambient capability has nothing to
// drop, so neither shape can discriminate the fix. This invocation arranges
// that identity — directly under setpriv when it is root, under sudo when it
// is an unprivileged CI runner — and re-execs itself; the re-exec'd process
// is the real measurement.
func TestQEMULaunchDropsChildCapabilities(t *testing.T) {
	switch {
	case os.Geteuid() == 0:
		t.Log("root: re-executing as a non-root identity with a seeded ambient capability")
		reexecSeeded(t, "setpriv")
		return
	case ambientCaps() != 0:
		t.Log("non-root holding an ambient capability: measuring in place")
	default:
		if !passwordlessSudo() {
			t.Skip("needs a seeded ambient capability; neither root nor passwordless sudo is available here")
		}
		t.Log("unprivileged: re-executing under sudo with a seeded ambient capability")
		reexecSeeded(t, "sudo", "-n", "setpriv")
		return
	}

	// Both launch shapes measure the same property: the exec'd child holds
	// no capabilities. The QMP branch adds the exec-status shell between
	// setpriv and QEMU, so its regression covers that shell's exec too — a
	// launch that exec'd a second shell instead of the binary never signals
	// the stand-in's readiness and fails here.
	t.Run("plain", func(t *testing.T) {
		measureDroppedCaps(t, false)
	})
	t.Run("qmp", func(t *testing.T) {
		measureDroppedCaps(t, true)
	})
}

// measureDroppedCaps launches a stand-in through the same Config.Execute path
// the daemon uses — through the QMP branch's exec-status shell when withQMP —
// and asserts the exec'd child reads zero on every capability field.
func measureDroppedCaps(t *testing.T, withQMP bool) {
	t.Helper()

	// A script stands in for the QEMU binary: it signals that the exec has
	// landed, then stays alive long enough for the masks to be read. Under
	// the wrapper the pid belongs to setpriv until the exec happens, so
	// sampling before the signal would read the wrapper's inherited masks.
	dir := t.TempDir()
	target := filepath.Join(dir, "qemu-standin")
	marker := filepath.Join(dir, "execed")
	// The marker path is single-quoted into the script: a temporary directory
	// containing spaces must not break the readiness signal.
	script := "#!/bin/sh\necho ready > '" + marker + "'\nexec sleep 30\n"
	if err := os.WriteFile(target, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	old := resolveQEMUBinary
	resolveQEMUBinary = func(arch string) (string, error) { return target, nil }
	t.Cleanup(func() { resolveQEMUBinary = old })

	cfg := Config{
		Name:         "capdrop-test",
		MachineType:  "pc",
		CPUType:      "base",
		CPUCount:     1,
		Memory:       128,
		Architecture: "x86_64",
		KernelImage:  "/dev/null", // the stand-in script ignores QEMU arguments
	}
	var execMarker string
	if withQMP {
		// The exec-status marker is written beside the QMP socket before the
		// exec, so once the stand-in's own readiness signal has appeared the
		// marker must exist: its absence would mean the launch exec'd
		// something other than the shell's contract ordered.
		cfg.QMPSocket = filepath.Join(dir, "qmp.sock")
		execMarker = cfg.QMPSocket + ".execed"
	}
	cmd, err := cfg.Execute()
	if err != nil {
		t.Fatalf("build launch command: %v", err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatalf("start launch command: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stand-in never signalled the exec")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if execMarker != "" {
		if _, err := os.Stat(execMarker); err != nil {
			t.Errorf("the exec-status marker is absent after the exec landed: %v", err)
		}
	}

	masks, err := procCapabilityMasks(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("child capability masks: inh=%#x prm=%#x eff=%#x amb=%#x",
		masks["CapInh"], masks["CapPrm"], masks["CapEff"], masks["CapAmb"])

	for _, field := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
		if masks[field] != 0 {
			t.Errorf("launched child holds capabilities: %s=%#x (want 0)", field, masks[field])
		}
	}
}

// TestExecStatusScript pins the launch shell's contract by running it: the
// exec lands on the binary itself — with the binary and its arguments as the
// positional parameters, exec "$@" replaces the shell with the binary — every
// pre-exec failure exits its dedicated code with the cause on stderr, and the
// marker is written only after the binary is known executable.
func TestExecStatusScript(t *testing.T) {
	dir := t.TempDir()

	// Each case builds its own script with a fresh marker path: a marker
	// written by one case must never vouch for another.
	scriptFor := func(marker string) string { return execStatusScript(marker) }

	t.Run("exec lands on the binary", func(t *testing.T) {
		// The stand-in is /bin/sh itself, invoked with -c: exec "$@" must
		// replace the shell with that command. An exec "$0" "$@" form would
		// run a second shell with /bin/sh as a script — an ELF — and the
		// signal would never be written.
		marker := filepath.Join(dir, "qmp.sock.execed")
		sig := filepath.Join(dir, "sig")
		cmd := exec.Command("/bin/sh", "-c", scriptFor(marker), "sh", "/bin/sh", "-c", "echo ran > '"+sig+"'")
		require.NoError(t, cmd.Run())
		_, err := os.Stat(sig)
		require.NoError(t, err, "the exec did not land on the binary")
		_, err = os.Stat(marker)
		require.NoError(t, err, "the marker precedes the exec")
		_, err = os.Stat(marker + ".partial")
		assert.True(t, os.IsNotExist(err), "no partial survives a completed write")
	})

	t.Run("missing binary exits its code before the marker", func(t *testing.T) {
		marker := filepath.Join(dir, "absent-binary.execed")
		cmd := exec.Command("/bin/sh", "-c", scriptFor(marker), "sh", filepath.Join(dir, "absent"))
		err := cmd.Run()
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, execStatusQEMUBinaryInvalid, exitErr.ExitCode())
		_, statErr := os.Stat(marker)
		assert.True(t, os.IsNotExist(statErr), "no marker for a launch that never exec'd")
	})

	t.Run("a failed exec removes the marker with its cause", func(t *testing.T) {
		// An executable file whose interpreter is missing passes the -x
		// check and fails at exec: the marker must come off and the cause
		// reach stderr, on both shells the wrapper can run — dash runs the
		// EXIT trap on a failed exec, bash needs execfail to return.
		badInterp := filepath.Join(dir, "bad-interp")
		require.NoError(t, os.WriteFile(badInterp, []byte("#!/nonexistent-interpreter\n"), 0o755))
		for _, sh := range []string{"/bin/sh", "/bin/bash"} {
			if _, err := os.Stat(sh); err != nil {
				continue
			}
			marker := filepath.Join(dir, "failed-exec.execed")
			scr := execStatusScript(marker)
			cmd := exec.Command(sh, "-c", scr, "sh", badInterp)
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "%s", out)
			assert.Contains(t, []int{126, 127}, exitErr.ExitCode(), "%s: %s", sh, out)
			assert.Contains(t, string(out), "could not exec the QEMU binary", "%s: the cause reaches stderr", sh)
			_, statErr := os.Stat(marker)
			assert.True(t, os.IsNotExist(statErr), "%s: no marker survives a failed exec", sh)
		}
	})

	t.Run("unwritable marker exits its code", func(t *testing.T) {
		blocked := execStatusScript(filepath.Join(dir, "no-such-dir", "m.execed"))
		cmd := exec.Command("/bin/sh", "-c", blocked, "sh", "/bin/sh")
		err := cmd.Run()
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, execStatusMarkerWriteFailed, exitErr.ExitCode())
		_, statErr := os.Stat(filepath.Join(dir, "no-such-dir", "m.execed.partial"))
		assert.True(t, os.IsNotExist(statErr), "no partial survives a failed write")
	})
}

// TestExecute_StaleMarkerRemoval pins that a stale exec-status marker the
// launcher cannot remove fails the command build: a marker left behind would
// make a later pre-exec failure look like a launch that ran, and the pre-exec
// rollback would be skipped.
func TestExecute_StaleMarkerRemoval(t *testing.T) {
	dir := t.TempDir()
	qmp := filepath.Join(dir, "stuck.sock")
	// A non-empty directory at the marker path cannot be removed by
	// os.Remove, which is the error the build must surface.
	marker := qmp + ".execed"
	require.NoError(t, os.Mkdir(marker, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(marker, "occupied"), []byte("x"), 0o644))

	old := resolveQEMUBinary
	resolveQEMUBinary = func(arch string) (string, error) { return "/bin/true", nil }
	t.Cleanup(func() { resolveQEMUBinary = old })

	cfg := Config{
		Name:         "capdrop-test",
		MachineType:  "pc",
		CPUType:      "base",
		CPUCount:     1,
		Memory:       128,
		Architecture: "x86_64",
		KernelImage:  "/dev/null", // the marker check runs before any argv work
		QMPSocket:    qmp,
	}
	cmd, err := cfg.Execute()
	assert.Nil(t, cmd)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exec-status marker")
}

// passwordlessSudo reports whether sudo can run a command without a password
// prompt, which is what the re-exec needs on a CI runner.
func passwordlessSudo() bool {
	return exec.Command("sudo", "-n", "true").Run() == nil
}

// reexecSeeded runs this test again as a non-root identity holding the seeded
// ambient capability, via prefix ("setpriv", or "sudo -n setpriv" on a CI
// runner), and fails when the re-exec'd measurement fails. The test binary is
// copied into a unique directory first: a build-cache binary is not traversable
// by the switched identity, and a shared path would collide between concurrent
// runs. The directory is traversable without being listable, and only the
// parent writes to it.
func reexecSeeded(t *testing.T, prefix ...string) {
	t.Helper()

	// t.TempDir keeps the cleanup, and the explicit 0711 makes the directory
	// traversable without being listable: the switched identity reaches the
	// copied binary but cannot enumerate anything else in the tree.
	dir := t.TempDir()
	// The testing framework creates the base directory 0700, so the switched
	// identity could not traverse to the copied binary; both levels become
	// traversable without being listable, and t.TempDir removes both at
	// cleanup.
	if err := os.Chmod(filepath.Dir(dir), 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o711); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "test-bin")
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, data, 0o755); err != nil {
		t.Fatal(err)
	}

	args := append([]string{}, prefix...)
	args = append(args,
		"--reuid=65534", "--regid=65534", "--clear-groups",
		"--ambient-caps=+"+seededCap, "--inh-caps=+"+seededCap, "--no-new-privs", "--",
		bin, "-test.run=^TestQEMULaunchDropsChildCapabilities$", "-test.v", "-test.timeout=5m",
	)
	out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("seeded re-exec failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "--- PASS: TestQEMULaunchDropsChildCapabilities") {
		t.Fatalf("seeded re-exec did not pass:\n%s", out)
	}
}

// ambientCaps reads this process's CapAmb from /proc/self/status; 0 when the
// field is absent or unreadable.
func ambientCaps() uint64 {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if v, ok := strings.CutPrefix(scanner.Text(), "CapAmb:"); ok {
			n, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			if err != nil {
				return 0
			}
			return n
		}
	}
	return 0
}

// procCapabilityMasks reads the capability fields from /proc/<pid>/status.
// The exec race is handled by polling: the child is a sleep, so once the pid
// is readable it stays readable.
func procCapabilityMasks(pid int) (map[string]uint64, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/status")
		if err == nil {
			masks, parseErr := parseCapabilityMasks(f)
			f.Close()
			if parseErr == nil {
				return masks, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("read /proc/%d/status: %w", pid, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func parseCapabilityMasks(f *os.File) (map[string]uint64, error) {
	masks := map[string]uint64{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		for _, field := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
			if v, ok := strings.CutPrefix(line, field+":"); ok {
				n, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
				if err != nil {
					return nil, err
				}
				masks[field] = n
			}
		}
	}
	if len(masks) != 4 {
		return nil, os.ErrNotExist
	}
	return masks, nil
}
