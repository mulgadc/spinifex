//test:in-package — the file gives the external cli_test package a stdin for
// spx admin s3 load and a clean flag state between runs.

package cli

import (
	"io"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// ExecuteRootStdio runs ExecuteRootIO with stdin. It clears the dump and load
// list flags before and after the run: ExecuteRootIO sets a flag back with
// Set(default), which adds a value to a list flag.
func ExecuteRootStdio(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	resetS3ListFlags()
	defer resetS3ListFlags()
	rootCmd.SetIn(stdin)
	defer rootCmd.SetIn(nil)
	return ExecuteRootIO(args, stdout, stderr)
}

func resetS3ListFlags() {
	dumpFilters, loadFilters = nil, nil
	for _, cmd := range []*cobra.Command{s3DumpCmd, s3LoadCmd} {
		cmd.Flags().VisitAll(func(f *pflag.Flag) {
			if v, ok := f.Value.(pflag.SliceValue); ok {
				_ = v.Replace(nil)
			}
			f.Changed = false
		})
	}
}
