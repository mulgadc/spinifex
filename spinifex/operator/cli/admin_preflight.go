package cli

import (
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/preflight"
	"github.com/spf13/cobra"
)

var (
	adminPreflightQuiet               bool
	adminPreflightSkipRunningBinaries bool
	adminPreflightOnlyKernel          bool
	allowUnverifiedKernel             bool
)

// Overridable so tests can see which check set the command selected.
var (
	checkHost       = preflight.CheckHost
	checkHostAssets = preflight.CheckHostAssets
	checkKernel     = preflight.CheckKernel
)

var adminPreflightCmd = &cobra.Command{
	Use:   "preflight",
	Short: "Verify this host's managed assets against what this build expects",
	Long: `spx knows its own build (spx version) but not whether this host already
has the privileged helper scripts and sudoers grants that build depends on —
setup.sh and setup-ovn.sh install them, and a binary-swap deploy (make
deploy or a manual binary copy) skips those steps.

It also reports any running service still executing a replaced binary.
Overwriting /usr/local/bin/spx while spinifex.target is up does not move the
services onto it: each keeps executing the replaced inode until it restarts,
so a node can serve a mixture of two builds indefinitely.
--skip-running-binaries leaves that check out, for a gate run before a binary
swap: make deploy uses it before installing spx, then runs the full check
after restarting spinifex.target.

It verifies the running kernel against the supported-kernel floors: spinifex
requires a host kernel carrying upstream 6785011f8b16 (SEC-021), verified
from the kernel's own release or the distro package version, since a kernel
release alone cannot prove a backport. --allow-unverified-kernel downgrades
a failed kernel check to a warning, recording the operator's decision to
proceed unsupported, and --only-kernel runs that gate alone — a deploy that
skips the asset checks still verifies the kernel.

On x86_64 it checks that the QEMU binary the daemon will run has the microvm
machine type, and that the microvm firmware is installed: load balancers boot
on both.

It runs the host network check spinifex-daemon and spinifex-vpcd run before they
start, so a failed spinifex-hostnet apply shows here.

It fails while firewalld or ufw is active: the Spinifex nftables policy is the
only supported node firewall, and a second ruleset silently drops routed NAT,
elastic IP and IMDS traffic.

It warns, without failing, when systemd-resolved is active but /etc/resolv.conf
is not its stub: lookups then bypass the route that sends Spinifex names to
northstar.

Checks compare content, not mere existence, so a present-but-stale asset is
caught too. Exits non-zero if any asset is Missing, Stale, Ungranted, Unsupported or
Failed.`,
	RunE:         runAdminPreflight,
	SilenceUsage: true,
}

func init() {
	adminCmd.AddCommand(adminPreflightCmd)
	adminPreflightCmd.Flags().BoolVar(&adminPreflightQuiet, "quiet", false, "print only non-OK rows")
	adminPreflightCmd.Flags().BoolVar(&adminPreflightSkipRunningBinaries, "skip-running-binaries", false,
		"leave out the check for services running a replaced binary (for a gate run before a binary swap)")
	adminPreflightCmd.Flags().BoolVar(&allowUnverifiedKernel, "allow-unverified-kernel", false,
		"downgrade a failed kernel check to a warning and continue (unsupported: the host kernel does not verify as carrying the SEC-021 fix)")
	adminPreflightCmd.Flags().BoolVar(&adminPreflightOnlyKernel, "only-kernel", false,
		"run only the kernel gate, skipping every host-asset check (for deploys that skip asset preflight)")
}

// RequireVerifiedKernel refuses a command when the host kernel does not
// verify against the supported-kernel floors: SEC-021's fix must be on the
// host the guests' taps terminate on. --allow-unverified-kernel records the
// operator's explicit decision to proceed unsupported and downgrades the
// refusal to a logged warning.
func RequireVerifiedKernel(cmd *cobra.Command) error {
	r := checkKernel()
	if r.Status == preflight.OK {
		return nil
	}
	if allow, _ := cmd.Flags().GetBool("allow-unverified-kernel"); allow {
		fmt.Fprintf(os.Stderr, "⚠️  Proceeding on an unverified host kernel: %s\n", r.Detail)
		return nil
	}
	return fmt.Errorf("this host's kernel does not verify against the supported-kernel floors: %s", r.Detail)
}

// downgradeUnverifiedKernel applies the operator's --allow-unverified-kernel
// decision to the kernel rows: a failed kernel check becomes a warning naming
// the recorded decision, and a warning the check could not verify at its own
// privilege records the decision too, so a run that proceeds on the override
// says so in its row either way.
func downgradeUnverifiedKernel(results []preflight.Result) {
	if !allowUnverifiedKernel {
		return
	}
	for i := range results {
		if results[i].Kind != "host-kernel" {
			continue
		}
		switch results[i].Status {
		case preflight.Failed:
			results[i].Status = preflight.Warning
			results[i].Detail += " (proceeding unsupported: --allow-unverified-kernel)"
		case preflight.Warning:
			// A warning the check could not verify at its own privilege —
			// the boot image unreadable below root — records the operator's
			// decision too: a run that proceeds on the override must say so
			// in the row, or the gate passes with nothing recording it.
			results[i].Detail += " (proceeding on the operator's override: --allow-unverified-kernel)"
		}
	}
}

func runAdminPreflight(_ *cobra.Command, _ []string) error {
	var results []preflight.Result
	if adminPreflightOnlyKernel {
		results = []preflight.Result{checkKernel()}
	} else {
		check := checkHost
		if adminPreflightSkipRunningBinaries {
			check = checkHostAssets
		}
		results = check()
	}
	downgradeUnverifiedKernel(results)

	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PATH\tKIND\tSTATUS\tDETAIL")
	for _, r := range results {
		if adminPreflightQuiet && r.Status == preflight.OK {
			continue
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", r.Path, r.Kind, r.Status, r.Detail)
	}
	w.Flush()

	if preflight.HasProblem(results) {
		if adminPreflightOnlyKernel {
			return fmt.Errorf("the kernel gate failed — see the row above")
		}
		return fmt.Errorf("host-asset preflight found problems — see table above")
	}
	// The kernel gate is strict even where the row is only a warning: a
	// kernel the check could not verify at this privilege — the boot image
	// unreadable below root — must not pass a gate run without the
	// operator's override, because this run did not establish the
	// requirement. The daemon's startup loop reports the same row as a
	// warning, which is the honest status there; a gate refuses.
	for _, r := range results {
		if r.Kind == "host-kernel" && r.Status == preflight.Warning && !allowUnverifiedKernel {
			return fmt.Errorf("the kernel gate could not verify this host's kernel at this privilege — see the row above; run with root, or pass --allow-unverified-kernel")
		}
	}
	return nil
}
