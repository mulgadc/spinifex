package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/mulgadc/bluebottle/pkg/masterkey"
	vbs3 "github.com/mulgadc/viperblock/viperblock/backends/s3"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/spf13/cobra"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/foundation/netaddr"
	"github.com/mulgadc/spinifex/spinifex/operator/ebsdump"
	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	ebsviperblock "github.com/mulgadc/spinifex/spinifex/providers/ebs/viperblock"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

var ebsCmd = &cobra.Command{
	Use:   "ebs",
	Short: "Back up and restore Viperblock EBS volumes",
}

var ebsDumpCmd = &cobra.Command{
	Use:   "dump <dir>",
	Short: "Copy EBS volumes, and the objects and records they need, to a backup directory",
	Long: `Copy the selected volumes to a backup directory. A volume can be attached and in
use. The backup holds each volume as its newest map head in Predastore shows it
when the dump reads that head; writes that the serving node has not yet sent to
Predastore are not in it. Each volume must be available or in-use, and a volume
with no map head is refused. The backup also holds every snapshot and volume
prefix that a selected volume reads, and the restored volume is available with
no attachment. --include and --exclude are the aws s3 sync filters on
<account-id>/<volume-id>, applied in order; with no filter, every volume is
selected. A later dump to the same directory copies only the objects that
changed. A dump that succeeds replaces the previous backup in the directory and
deletes the blobs that the new manifest does not name. Every node must use the
viperblockd provider.`,
	Args:          cobra.ExactArgs(1),
	RunE:          runEBSDump,
	SilenceUsage:  true,
	SilenceErrors: true,
}

var ebsLoadCmd = &cobra.Command{
	Use:   "load <dir>",
	Short: "Copy EBS volumes from a backup directory into this cluster",
	Long: `Copy the selected volumes of a backup into this cluster. Each volume prefix
becomes equal to the backup: load uploads changed objects and deletes the other
objects under the prefix. Load adds only absent objects under a prefix that a
volume reads. An existing volume must be available, with no attachment, no lease
and no dirty marker, and its snapshots must be in the backup. Each account must
be ACTIVE with the name in the backup. An encrypted volume needs the master key
of the backup. When the backup's epochs are above the lease revisions, no volume
on the cluster can be open. --include and --exclude are the aws s3 sync filters
on <account-id>/<volume-id>. Every node must use the viperblockd provider.`,
	Args:          cobra.ExactArgs(1),
	RunE:          runEBSLoad,
	SilenceUsage:  true,
	SilenceErrors: true,
}

var ebsDumpFilters, ebsLoadFilters []s3dump.FilterRule

func init() {
	adminCmd.AddCommand(ebsCmd)
	ebsCmd.AddCommand(ebsDumpCmd, ebsLoadCmd)
	addFilterFlags(ebsDumpCmd.Flags(), &ebsDumpFilters)
	ebsDumpCmd.Flags().Bool("dry-run", false, "List the volumes and objects to copy, then stop")
	addFilterFlags(ebsLoadCmd.Flags(), &ebsLoadFilters)
	ebsLoadCmd.Flags().Bool("dry-run", false, "Do the checks and list the writes, then stop")
}

func runEBSDump(cmd *cobra.Command, args []string) error {
	filters := takeFilters(&ebsDumpFilters)
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	dryRun, _ := cmd.Flags().GetBool("dry-run")

	env, err := openEBSCluster(ctx)
	if err != nil {
		return err
	}
	defer env.cleanup()
	var fingerprint string
	if env.key != nil {
		fingerprint = env.key.Fingerprint
	}
	res, err := ebsdump.Dump(ctx, env.cluster, ebsdump.DumpOptions{
		Dir: args[0], Config: env.cfg, Filters: filters, DryRun: dryRun,
		KeyFingerprint: fingerprint, ToolVersion: Version,
	})
	if res != nil {
		if perr := printEBSDump(cmd.OutOrStdout(), res, dryRun); err == nil {
			err = perr
		}
	}
	return err
}

func runEBSLoad(cmd *cobra.Command, args []string) error {
	filters := takeFilters(&ebsLoadFilters)
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	dryRun, _ := cmd.Flags().GetBool("dry-run")

	env, err := openEBSCluster(ctx)
	if err != nil {
		return err
	}
	defer env.cleanup()
	res, err := ebsdump.Load(ctx, env.cluster, ebsdump.LoadOptions{
		Dir: args[0], Config: env.cfg, Filters: filters, DryRun: dryRun, MasterKey: env.key,
	})
	if res != nil {
		if perr := printEBSLoad(cmd.OutOrStdout(), res, dryRun); err == nil {
			err = perr
		}
	}
	return err
}

// ebsCluster is the cluster wiring that dump and load share.
type ebsCluster struct {
	cfg     *config.ClusterConfig
	key     *masterkey.Key
	cluster ebsdump.Cluster
	cleanup func()
}

// openEBSCluster loads the local config, checks the provider before any
// connection, and connects to NATS and Predastore with the system account.
// It only binds existing JetStream buckets.
func openEBSCluster(ctx context.Context) (*ebsCluster, error) {
	cfg, err := loadLocalConfig()
	if err != nil {
		return nil, err
	}
	if err := ebsdump.CheckProvider(cfg); err != nil {
		return nil, err
	}
	node := cfg.Nodes[cfg.Node]
	if !predastoreConfigured(node) || node.Predastore.Bucket == "" {
		return nil, errors.New("this node's config sets no Predastore bucket")
	}
	var key *masterkey.Key
	if path := node.Viperblock.EncryptionKeyFile; path != "" {
		if key, err = masterkey.LoadShared(path); err != nil {
			return nil, fmt.Errorf("load the Viperblock master key: %w", err)
		}
	}

	nc, err := natsmsg.ConnectNATS(netaddr.DialTarget(node.NATS.Host), node.NATS.ACL.Token, node.NATS.CACert)
	if err != nil {
		return nil, fmt.Errorf("connect to NATS: %w", err)
	}
	cleanup := nc.Close
	markers, err := ebsdump.NewKVMarkers(ctx, nc)
	if err != nil {
		cleanup()
		return nil, err
	}
	js, err := jetstream.New(nc)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("jetstream: %w", err)
	}
	accounts, err := ebsdump.NewKVAccounts(ctx, js)
	if err != nil {
		cleanup()
		return nil, err
	}
	owner := fmt.Sprintf("spx-admin-ebs-load@%s/%d", cfg.Node, os.Getpid())
	p := node.Predastore
	httpClient := vbs3.NewHTTPClient()
	return &ebsCluster{cfg: cfg, key: key, cleanup: cleanup, cluster: ebsdump.Cluster{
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
		JS:       js,
		Hold: func(ctx context.Context, volumeID string) (ebsdump.Hold, error) {
			return ebsviperblock.HoldVolumeLease(ctx, nc, owner, volumeID)
		},
	}}, nil
}

func printEBSDump(w io.Writer, res *ebsdump.DumpResult, dryRun bool) error {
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
	_, err := fmt.Fprintf(w, "Deleted %d blobs (%d bytes) that the manifest does not name.\n", res.Unnamed, res.UnnamedBytes)
	return err
}

func printEBSLoad(w io.Writer, res *ebsdump.LoadResult, dryRun bool) error {
	var b strings.Builder
	if res.AdvanceTo > 0 {
		verb := "Advanced"
		if dryRun {
			verb = "Advance"
		}
		fmt.Fprintf(&b, "%s the lease revisions to %d.\n", verb, res.AdvanceTo)
	}
	for _, v := range res.Volumes {
		action := "created"
		if v.Replaced {
			action = "replaced"
		}
		if dryRun {
			fmt.Fprintf(&b, "%s/%s: to be %s; %d objects (%d bytes) to upload, %d objects to delete.\n",
				v.AccountID, v.VolumeID, action, v.Uploaded, v.UploadedBytes, v.Deleted)
			continue
		}
		fmt.Fprintf(&b, "%s/%s: %s; %d objects (%d bytes) uploaded, %d objects deleted.\n",
			v.AccountID, v.VolumeID, action, v.Uploaded, v.UploadedBytes, v.Deleted)
		if v.RecordChanged {
			fmt.Fprintf(&b, "%s/%s: the data is restored, but the record changed during the load, so the load did not write the record.\n", v.AccountID, v.VolumeID)
		}
		if v.HoldLost != nil {
			fmt.Fprintf(&b, "%s/%s: the lease hold was lost: %v\n", v.AccountID, v.VolumeID, v.HoldLost)
		}
	}
	if dryRun {
		fmt.Fprintf(&b, "Dependencies: %d absent objects (%d bytes) to upload.\n", res.DepUploaded, res.DepUploadedBytes)
	} else {
		fmt.Fprintf(&b, "Dependencies: %d absent objects (%d bytes) uploaded.\n", res.DepUploaded, res.DepUploadedBytes)
	}
	for _, p := range res.Orphans {
		fmt.Fprintf(&b, "Dependency prefix %s has no volume record on this cluster. Nothing deletes it.\n", p)
	}
	if dryRun {
		b.WriteString("Dry run: nothing was written.\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}
