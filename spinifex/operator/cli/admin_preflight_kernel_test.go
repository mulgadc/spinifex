package cli_test

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/preflight"
	"github.com/mulgadc/spinifex/spinifex/operator/cli"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The kernel requirement gates cluster formation: init and join carry the
// flag and refuse on a kernel that does not verify; preflight downgrades the
// refusal to a warning under the same flag.
func TestAllowUnverifiedKernelFlagRegistered(t *testing.T) {
	for _, cmd := range []*cobra.Command{cli.AdminInitCmd, cli.AdminJoinCmd, cli.AdminPreflightCmd} {
		flag := cmd.Flags().Lookup("allow-unverified-kernel")
		require.NotNil(t, flag, "%s does not carry the flag", cmd.Name())
		assert.Equal(t, "false", flag.DefValue)
	}
}

func TestRequireVerifiedKernel(t *testing.T) {
	failed := func() preflight.Result {
		return preflight.Result{
			Path: "/proc/sys/kernel/osrelease", Kind: "host-kernel", Status: preflight.Failed,
			Detail: "kernel 6.8.0-51-generic: predates the ubuntu 6.8 floor 6.8.0-52.53",
		}
	}

	t.Run("refuses an unverified kernel", func(t *testing.T) {
		restore := cli.StubKernelCheck(failed)
		defer restore()
		err := cli.RequireVerifiedKernel(cli.AdminInitCmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "6.8.0-52.53")
		assert.Contains(t, err.Error(), "supported-kernel floors")
	})

	t.Run("the flag records the operator's decision", func(t *testing.T) {
		restore := cli.StubKernelCheck(failed)
		defer restore()
		require.NoError(t, cli.AdminInitCmd.Flags().Set("allow-unverified-kernel", "true"))
		t.Cleanup(func() { _ = cli.AdminInitCmd.Flags().Set("allow-unverified-kernel", "false") })
		assert.NoError(t, cli.RequireVerifiedKernel(cli.AdminInitCmd))
	})

	t.Run("a verified kernel passes without the flag", func(t *testing.T) {
		restore := cli.StubKernelCheck(func() preflight.Result {
			return preflight.Result{
				Path: "/proc/sys/kernel/osrelease", Kind: "host-kernel", Status: preflight.OK,
				Detail: "upstream 6.12.113 is at or after the 6.12-series fix floor 6.12.113",
			}
		})
		defer restore()
		assert.NoError(t, cli.RequireVerifiedKernel(cli.AdminJoinCmd))
	})
}

func TestAdminPreflight_KernelDowngradedUnderFlag(t *testing.T) {
	failed := preflight.Result{
		Path: "/proc/sys/kernel/osrelease", Kind: "host-kernel", Status: preflight.Failed,
		Detail: "kernel 6.8.0-51-generic: predates the ubuntu 6.8 floor 6.8.0-52.53",
	}
	restoreChecks := cli.StubPreflightChecks(
		func() []preflight.Result { return []preflight.Result{failed} },
		func() []preflight.Result { return []preflight.Result{failed} },
	)
	defer restoreChecks()

	// Without the flag the failed kernel check fails the run.
	require.Error(t, cli.RunAdminPreflight(cli.AdminPreflightCmd, nil))

	// With it the row prints as a Warning naming the recorded decision.
	require.NoError(t, cli.AdminPreflightCmd.Flags().Set("allow-unverified-kernel", "true"))
	t.Cleanup(func() { _ = cli.AdminPreflightCmd.Flags().Set("allow-unverified-kernel", "false") })
	require.NoError(t, cli.RunAdminPreflight(cli.AdminPreflightCmd, nil))
}

// TestAdminPreflight_UnverifiableKernelFailsTheGate pins the gate's strictness
// on a kernel the run could not verify at its own privilege — the boot image
// unreadable below root: the row is a Warning (the honest status for the
// daemon's startup log), but a gate run fails on it without the operator's
// override, because the run did not establish the requirement.
func TestAdminPreflight_UnverifiableKernelFailsTheGate(t *testing.T) {
	unverifiable := preflight.Result{
		Path: "/proc/sys/kernel/osrelease", Kind: "host-kernel", Status: preflight.Warning,
		Detail: "kernel 6.8.0-52-generic: the boot binary is root-only, so the booted-build identity could not be verified at this privilege",
	}
	restore := cli.StubKernelCheck(func() preflight.Result { return unverifiable })
	defer restore()
	// The gate-only mode is what a deploy's asset-skip branch runs, and it
	// reads the focused kernel check this test stubs.
	require.NoError(t, cli.AdminPreflightCmd.Flags().Set("only-kernel", "true"))
	t.Cleanup(func() { _ = cli.AdminPreflightCmd.Flags().Set("only-kernel", "false") })

	require.Error(t, cli.RunAdminPreflight(cli.AdminPreflightCmd, nil))

	require.NoError(t, cli.AdminPreflightCmd.Flags().Set("allow-unverified-kernel", "true"))
	t.Cleanup(func() { _ = cli.AdminPreflightCmd.Flags().Set("allow-unverified-kernel", "false") })
	require.NoError(t, cli.RunAdminPreflight(cli.AdminPreflightCmd, nil))
}

// TestAdminPreflight_WarningRecordsTheOverride pins that a warning the check
// could not verify at its own privilege records the operator's decision when
// the override lets the run pass: the row names the override, so a gate that
// passes never does so with nothing recording it. Without the override the
// same row fails the gate and records nothing.
func TestAdminPreflight_WarningRecordsTheOverride(t *testing.T) {
	unverifiable := preflight.Result{
		Path: "/proc/sys/kernel/osrelease", Kind: "host-kernel", Status: preflight.Warning,
		Detail: "kernel 6.8.0-52-generic: the boot binary is root-only, so the booted-build identity could not be verified at this privilege",
	}
	restore := cli.StubKernelCheck(func() preflight.Result { return unverifiable })
	defer restore()
	// The gate-only mode is what a deploy's asset-skip branch runs, and it
	// reads the focused kernel check this test stubs.
	require.NoError(t, cli.AdminPreflightCmd.Flags().Set("only-kernel", "true"))
	t.Cleanup(func() { _ = cli.AdminPreflightCmd.Flags().Set("only-kernel", "false") })

	require.Error(t, cli.RunAdminPreflight(cli.AdminPreflightCmd, nil))

	require.NoError(t, cli.AdminPreflightCmd.Flags().Set("allow-unverified-kernel", "true"))
	t.Cleanup(func() { _ = cli.AdminPreflightCmd.Flags().Set("allow-unverified-kernel", "false") })
	out := captureTestStdout(t, func() {
		require.NoError(t, cli.RunAdminPreflight(cli.AdminPreflightCmd, nil))
	})
	assert.Contains(t, out, "proceeding on the operator's override")
}

// captureTestStdout runs fn with os.Stdout captured and returns what it
// wrote: the preflight table is the row's record.
func captureTestStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stdout
	os.Stdout = w //nolint:reassign // test-local stdout capture, restored below before this func returns

	fn()

	require.NoError(t, w.Close())
	os.Stdout = orig //nolint:reassign // restoring the real os.Stdout captured above
	var buf bytes.Buffer
	_, err = io.Copy(&buf, r)
	require.NoError(t, err)
	return buf.String()
}
