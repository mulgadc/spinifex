//test:in-package — the file gives the external cli_test package a stdin for
// spx admin s3 load and a clean flag state between runs.

package cli

import (
	"io"

	"github.com/spf13/pflag"
)

// ExecuteRootStdio runs ExecuteRootIO with stdin, then clears the dump and
// load list flags, which ExecuteRootIO cannot set back to their defaults.
func ExecuteRootStdio(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	rootCmd.SetIn(stdin)
	defer rootCmd.SetIn(nil)
	err := ExecuteRootIO(args, stdout, stderr)
	dumpFilters, loadFilters = nil, nil
	s3LoadCmd.Flags().VisitAll(func(f *pflag.Flag) {
		if v, ok := f.Value.(pflag.SliceValue); ok {
			_ = v.Replace(nil)
		}
	})
	return err
}
