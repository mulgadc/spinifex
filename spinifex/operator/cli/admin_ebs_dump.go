package cli

import (
	"errors"
	"fmt"
	"io"
	"os/signal"
	"syscall"

	"github.com/mulgadc/bluebottle/pkg/masterkey"
	vbs3 "github.com/mulgadc/viperblock/viperblock/backends/s3"
	"github.com/spf13/cobra"

	"github.com/mulgadc/spinifex/spinifex/foundation/netaddr"
	"github.com/mulgadc/spinifex/spinifex/operator/ebsdump"
	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

var ebsCmd = &cobra.Command{
	Use:   "ebs",
	Short: "Back up and restore Viperblock EBS volumes",
}

var ebsDumpCmd = &cobra.Command{
	Use:   "dump <dir>",
	Short: "Copy EBS volumes, and the objects and records they need, to a backup directory",
	Long: `Copy the selected volumes to a backup directory. Each volume must be available,
with no attachment, no lease and no dirty marker. The backup also holds every
snapshot and volume prefix that a selected volume reads. --include and --exclude
are the aws s3 sync filters on <account-id>/<volume-id>, applied in order; with
no filter, every volume is selected. A later dump to the same directory copies
only the objects that changed. Every node must use the viperblockd provider.`,
	Args:          cobra.ExactArgs(1),
	RunE:          runEBSDump,
	SilenceUsage:  true,
	SilenceErrors: true,
}

var ebsDumpFilters []s3dump.FilterRule

func init() {
	adminCmd.AddCommand(ebsCmd)
	ebsCmd.AddCommand(ebsDumpCmd)
	addFilterFlags(ebsDumpCmd.Flags(), &ebsDumpFilters)
	ebsDumpCmd.Flags().Bool("prune", false, "Delete the blobs that the new manifest does not name")
	ebsDumpCmd.Flags().Bool("dry-run", false, "List the volumes and objects to copy, then stop")
}

func runEBSDump(cmd *cobra.Command, args []string) error {
	filters := takeFilters(&ebsDumpFilters)
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	prune, _ := cmd.Flags().GetBool("prune")
	dryRun, _ := cmd.Flags().GetBool("dry-run")

	cfg, err := loadLocalConfig()
	if err != nil {
		return err
	}
	// The provider check comes before any connection to the cluster.
	if err := ebsdump.CheckProvider(cfg); err != nil {
		return err
	}
	node := cfg.Nodes[cfg.Node]
	if !predastoreConfigured(node) || node.Predastore.Bucket == "" {
		return errors.New("this node's config sets no Predastore bucket")
	}
	var key *masterkey.Key
	var fingerprint string
	if path := node.Viperblock.EncryptionKeyFile; path != "" {
		if key, err = masterkey.LoadShared(path); err != nil {
			return fmt.Errorf("load the Viperblock master key: %w", err)
		}
		fingerprint = key.Fingerprint
	}

	accounts, _, nc, cleanup, err := initIAMServiceFromConfig()
	if err != nil {
		return err
	}
	defer cleanup()
	markers, err := ebsdump.NewKVMarkers(ctx, nc)
	if err != nil {
		return err
	}
	p := node.Predastore
	httpClient := vbs3.NewHTTPClient()
	cluster := ebsdump.Cluster{
		Objects: objectstore.NewS3ObjectStoreFromConfig(p.Host, p.Region, p.AccessKey, p.SecretKey),
		Bucket:  p.Bucket,
		Chain: &ebsdump.ViperblockChain{
			MasterKey: key,
			Backend: func(prefix string) (string, any) {
				return "s3", vbs3.S3Config{
					VolumeName: prefix, Bucket: p.Bucket, Region: p.Region, AccessKey: p.AccessKey, SecretKey: p.SecretKey,
					Host: netaddr.DialTarget(p.Host), HTTPClient: httpClient,
				}
			},
		},
		Markers:  markers,
		Accounts: accounts,
	}
	res, err := ebsdump.Dump(ctx, cluster, ebsdump.DumpOptions{
		Dir: args[0], Config: cfg, Filters: filters, Prune: prune, DryRun: dryRun,
		KeyFingerprint: fingerprint, ToolVersion: Version,
	})
	if err != nil {
		return err
	}
	return printEBSDump(cmd.OutOrStdout(), res, prune, dryRun)
}

func printEBSDump(w io.Writer, res *ebsdump.DumpResult, prune, dryRun bool) error {
	if dryRun {
		_, err := fmt.Fprintf(w, "Dry run: %d volumes, %d objects (%d bytes); %d objects (%d bytes) to copy. Nothing was written.\n",
			res.Volumes, res.Objects, res.Bytes, res.Copied, res.CopiedBytes)
		return err
	}
	if _, err := fmt.Fprintf(w, "Dumped %d volumes, %d objects (%d bytes); copied %d objects (%d bytes).\n",
		res.Volumes, res.Objects, res.Bytes, res.Copied, res.CopiedBytes); err != nil {
		return err
	}
	if res.Unnamed == 0 {
		return nil
	}
	verb := "Kept"
	if prune {
		verb = "Pruned"
	}
	_, err := fmt.Fprintf(w, "%s %d blobs (%d bytes) that the manifest does not name.\n", verb, res.Unnamed, res.UnnamedBytes)
	return err
}
