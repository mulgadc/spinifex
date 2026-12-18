package cli

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker/worker"
	"github.com/spf13/cobra"
)

// migrationCmd holds the steps of the migration worker unit
// (spinifex-migration-worker@.service). Operators do not run these by hand.
var migrationCmd = &cobra.Command{
	Use:    "migration",
	Short:  "Steps of the migration worker unit (run by systemd)",
	Hidden: true,
}

var migrationWorkerCmd = &cobra.Command{
	Use:    "worker",
	Short:  "Run one OpenTofu command of a migration in the worker unit",
	Hidden: true,
}

var migrationWorkerRunCmd = &cobra.Command{
	Use:          "run <run-id>",
	Short:        "Take the command from the daemon, run OpenTofu and report its exit",
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		return worker.Run(ctx, args[0], worker.Options{})
	},
}

var migrationWorkerCredentialsCmd = &cobra.Command{
	Use:          "credentials",
	Short:        "Print the run's session in the credential_process format",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return worker.Credentials(cmd.OutOrStdout(), "")
	},
}

func init() {
	rootCmd.AddCommand(migrationCmd)
	migrationCmd.AddCommand(migrationWorkerCmd)
	migrationWorkerCmd.AddCommand(migrationWorkerRunCmd, migrationWorkerCredentialsCmd)
}
