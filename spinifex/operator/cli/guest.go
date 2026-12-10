package cli

import (
	"os"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/guestctr"
	"github.com/spf13/cobra"
)

// guestCmd holds the root-run steps of the GB10 container guest unit
// (spinifex-guest@.service). Operators do not run these by hand.
var guestCmd = &cobra.Command{
	Use:    "guest",
	Short:  "Steps of the GB10 container guest unit (run by systemd as root)",
	Hidden: true,
}

var guestPrepareCmd = &cobra.Command{
	Use:          "prepare <instance-id>",
	Short:        "Check the guest parameters and build its namespaces, root mount and bundle",
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(_ *cobra.Command, args []string) error {
		return guestctr.Prepare(args[0])
	},
}

var guestRunCmd = &cobra.Command{
	Use:          "run <instance-id>",
	Short:        "Run the guest in the foreground under runc",
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(_ *cobra.Command, args []string) error {
		code, err := guestctr.Run(args[0])
		if err != nil {
			return err
		}
		os.Exit(code)
		return nil
	},
}

var guestCleanupCmd = &cobra.Command{
	Use:          "cleanup <instance-id>",
	Short:        "Stop the guest, unmount its root volume and disconnect NBD",
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(_ *cobra.Command, args []string) error {
		return guestctr.Cleanup(args[0])
	},
}

func init() {
	rootCmd.AddCommand(guestCmd)
	guestCmd.AddCommand(guestPrepareCmd, guestRunCmd, guestCleanupCmd)
}
