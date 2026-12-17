package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"

	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	"github.com/mulgadc/spinifex/spinifex/providers/object/predastore"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var s3DumpCmd = &cobra.Command{
	Use:   "dump [s3://[bucket[/prefix]]]",
	Short: "Write objects from the object store to an archive",
	Long: `Write the objects of the source to an archive. The source is s3:// (every
bucket of the account, the default), s3://bucket or s3://bucket/prefix.
--include and --exclude are the aws s3 sync filters, applied in order. The archive
goes to stdout, or to a new file with -o. A dump never replaces a file.`,
	Args:          cobra.MaximumNArgs(1),
	RunE:          runS3Dump,
	SilenceUsage:  true,
	SilenceErrors: true,
}

var s3LoadCmd = &cobra.Command{
	Use:   "load [<file>|-]",
	Short: "Write the objects of an archive into the object store",
	Long: `Write the objects of an archive, from a file or stdin, into the object store.
Load creates missing buckets and never deletes an object. It replaces an object
only in the multipart window below. It checks every target key before the first write. On failure it writes a JSON report of the
buckets it created, the objects it wrote and the multipart uploads it left open.

Load writes an object above 5 GiB with a multipart upload. It checks the target key
again just before the complete. If another client writes that key after this check
and before the store publishes the completed object, load replaces that client's
object. The store can take minutes to complete a large object.`,
	Args:          cobra.MaximumNArgs(1),
	RunE:          runS3Load,
	SilenceUsage:  true,
	SilenceErrors: true,
}

// The --include and --exclude rules of each command, in command-line order.
var dumpFilters, loadFilters []s3dump.FilterRule

func init() {
	s3Cmd.AddCommand(s3DumpCmd, s3LoadCmd)

	addFilterFlags(s3DumpCmd.Flags(), &dumpFilters)
	s3DumpCmd.Flags().StringP("output", "o", "-", "Archive file to create, or - for stdout")
	s3DumpCmd.Flags().Bool("no-compress", false, "Write the archive without zstd compression")
	s3DumpCmd.Flags().Bool("dry-run", false, "List what the dump selects and check the output, then stop")

	addFilterFlags(s3LoadCmd.Flags(), &loadFilters)
	s3LoadCmd.Flags().StringArray("rename", nil, "Load bucket src into bucket dest, as src:dest (repeatable)")
	s3LoadCmd.Flags().Bool("skip-existing", false, "Leave target objects that exist as they are, and load the rest")
	s3LoadCmd.Flags().Bool("dry-run", false, "List the buckets to create and the objects to write and skip, then stop")
	s3LoadCmd.Flags().Bool("endpoint-keeps-trailing-slash", false, "Load keys that end in / to --endpoint-url, after you confirm that it keeps the final /")
}

// filterFlag appends each value to a list that both filter flags share, so
// that the rules keep their command-line order.
type filterFlag struct {
	rules  *[]s3dump.FilterRule
	action s3dump.FilterAction
}

func (f *filterFlag) String() string { return "" }
func (f *filterFlag) Type() string   { return "pattern" }

func (f *filterFlag) Set(v string) error {
	*f.rules = append(*f.rules, s3dump.FilterRule{Action: f.action, Pattern: v})
	return nil
}

func addFilterFlags(fs *pflag.FlagSet, rules *[]s3dump.FilterRule) {
	fs.Var(&filterFlag{rules: rules, action: s3dump.FilterExclude}, "exclude", "Leave out the paths that match the pattern (repeatable, in order)")
	fs.Var(&filterFlag{rules: rules, action: s3dump.FilterInclude}, "include", "Keep the paths that match the pattern (repeatable, in order)")
}

// takeFilters returns the parsed rules and clears the list for the next run.
func takeFilters(rules *[]s3dump.FilterRule) []s3dump.FilterRule {
	out := *rules
	*rules = nil
	return out
}

// runS3Dump and runS3Load hide the endpoint path in errors because it can
// hold a token.
func runS3Dump(cmd *cobra.Command, args []string) error {
	return s3dump.RedactError(s3Dump(cmd, args))
}

func runS3Load(cmd *cobra.Command, args []string) error {
	return s3dump.RedactError(s3Load(cmd, args))
}

func s3Dump(cmd *cobra.Command, args []string) error {
	filters := takeFilters(&dumpFilters)
	output, _ := cmd.Flags().GetString("output")
	toStdout := output == "-"
	// Only a file dump has a temporary file to remove on a signal. A dump to
	// stdout keeps the default handling, so a signal stops it on a blocked pipe.
	ctx := cmd.Context()
	if !toStdout {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
		defer stop()
	}

	uri := "s3://"
	if len(args) == 1 {
		uri = args[0]
	}
	source, err := s3dump.ParseSource(uri)
	if err != nil {
		return err
	}
	noCompress, _ := cmd.Flags().GetBool("no-compress")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	stdout := cmd.OutOrStdout()
	if toStdout && !dryRun && isTerminal(stdout) {
		return errors.New("stdout is a terminal; write the archive with -o <file> or a pipe")
	}

	store, region, _, err := openObjectStore(ctx, cmd)
	if err != nil {
		return err
	}
	plan, err := s3dump.PlanDump(ctx, store, s3dump.DumpOptions{Source: source, Filters: filters, Region: region, ToolVersion: Version})
	if err != nil {
		return err
	}

	// The summary must not mix with an archive on stdout.
	report := stdout
	if toStdout && !dryRun {
		report = cmd.ErrOrStderr()
	}
	if err := printDumpPlan(report, plan); err != nil {
		return err
	}
	if dryRun {
		if !toStdout {
			if err := s3dump.CheckOutput(plan, output, nil); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintln(report, "Dry run: nothing was written.")
		return err
	}

	var res *s3dump.DumpResult
	if toStdout {
		res, err = s3dump.WriteDump(ctx, store, plan, stdout, !noCompress)
	} else {
		res, err = s3dump.DumpToFile(ctx, store, plan, output, !noCompress, nil)
	}
	if err != nil {
		return err
	}
	for _, s := range res.Skipped {
		fmt.Fprintf(report, "Skipped s3://%s/%s: %s\n", s.Bucket, s.Key, s.Reason)
	}
	dest := "stdout"
	if !toStdout {
		dest = output
	}
	_, err = fmt.Fprintf(report, "Dumped %d objects (%d bytes) to %s, skipped %d.\n", res.Written, res.Bytes, dest, len(res.Skipped))
	return err
}

func printDumpPlan(w io.Writer, plan *s3dump.DumpPlan) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "BUCKET\tOBJECTS\tBYTES")
	for _, b := range plan.Buckets {
		fmt.Fprintf(tw, "%s\t%d\t%d\n", b.Name, b.Objects, b.Bytes)
	}
	fmt.Fprintf(tw, "Total\t%d\t%d\n", plan.Objects, plan.Bytes)
	return tw.Flush()
}

func s3Load(cmd *cobra.Command, args []string) error {
	filters := takeFilters(&loadFilters)
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	renameArgs, _ := cmd.Flags().GetStringArray("rename")
	renames, err := s3dump.ParseRenames(renameArgs)
	if err != nil {
		return err
	}
	skipExisting, _ := cmd.Flags().GetBool("skip-existing")
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	keepsSlash, _ := cmd.Flags().GetBool("endpoint-keeps-trailing-slash")
	if endpoint, _ := cmd.Flags().GetString("endpoint-url"); keepsSlash && endpoint == "" {
		return errors.New("--endpoint-keeps-trailing-slash applies only with --endpoint-url; this cluster's Predastore drops the final /")
	}

	in := cmd.InOrStdin()
	if len(args) == 1 && args[0] != "-" {
		f, err := os.Open(args[0])
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	} else if f, ok := in.(*os.File); ok && isTerminal(f) {
		return errors.New("stdin is a terminal; give the archive as a file or a pipe")
	}

	// A read of a pipe does not stop on a signal, so the read must watch ctx.
	ar, err := s3dump.NewReader(s3dump.NewContextReader(ctx, in))
	if err != nil {
		return err
	}
	defer ar.Close()
	store, _, _, err := openObjectStore(ctx, cmd)
	if err != nil {
		return err
	}

	// Predastore drops the final / of a key, and another endpoint can be a
	// Predastore, so only the operator can allow such keys there.
	_, isPredastore := store.(*predastore.Store)
	opts := s3dump.LoadOptions{Filters: filters, Renames: renames, SkipExisting: skipExisting, ReportDir: os.TempDir(), DropsTrailingSlash: isPredastore || !keepsSlash}
	plan, err := s3dump.PlanLoad(ctx, store, ar, opts)
	if errors.Is(err, s3dump.ErrTrailingSlash) && !isPredastore {
		return fmt.Errorf("%w; if the endpoint keeps the final /, add --endpoint-keeps-trailing-slash", err)
	}
	if err != nil {
		return err
	}
	stdout := cmd.OutOrStdout()
	if dryRun {
		return printLoadPlan(stdout, plan)
	}

	rep, err := s3dump.RunLoad(ctx, store, ar, plan, opts)
	if err != nil {
		stderr := cmd.ErrOrStderr()
		fmt.Fprintf(stderr, "Load stopped: %d objects written, %d skipped, %d buckets created. Nothing was deleted.\n",
			len(rep.Written), len(rep.Skipped), len(rep.CreatedBuckets))
		if len(rep.Uncertain) > 0 {
			fmt.Fprintf(stderr, "%d writes failed with no answer from the store; the report lists them, so check each one.\n", len(rep.Uncertain))
		}
		if len(rep.OpenUploads) > 0 {
			fmt.Fprintf(stderr, "%d multipart uploads can still hold parts; the report lists them, so abort each one after you check it.\n", len(rep.OpenUploads))
		}
		if rep.ReportPath != "" {
			fmt.Fprintf(stderr, "Report: %s\n", rep.ReportPath)
		}
		return err
	}
	_, err = fmt.Fprintf(stdout, "Loaded %d objects, skipped %d, created %d buckets.\n",
		len(rep.Written), len(rep.Skipped), len(rep.CreatedBuckets))
	return err
}

func printLoadPlan(w io.Writer, plan *s3dump.LoadPlan) error {
	for _, b := range plan.CreateBuckets {
		fmt.Fprintf(w, "Create bucket: %s\n", b)
	}
	for _, o := range plan.Write {
		multipart := ""
		if o.Size > s3dump.MaxSinglePut {
			multipart = " (multipart)"
		}
		fmt.Fprintf(w, "Write: s3://%s/%s (%d bytes)%s\n", o.Bucket, o.Key, o.Size, multipart)
	}
	for _, o := range plan.Skip {
		fmt.Fprintf(w, "Skip: s3://%s/%s (the target object exists)\n", o.Bucket, o.Key)
	}
	_, err := fmt.Fprintf(w, "Dry run: %d buckets to create, %d objects to write, %d to skip. Nothing was written.\n",
		len(plan.CreateBuckets), len(plan.Write), len(plan.Skip))
	return err
}

var _ pflag.Value = (*filterFlag)(nil)
