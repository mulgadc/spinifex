package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/mulgadc/spinifex/spinifex/providers/object/predastore"
	"github.com/mulgadc/spinifex/spinifex/providers/object/s3compat"
	"github.com/spf13/cobra"
)

// objectStatusTimeout bounds one GetStatus call. The gateway caps its own meta
// node round at a few seconds, so this only guards a hung endpoint.
const objectStatusTimeout = 30 * time.Second

var s3Cmd = &cobra.Command{
	Use:   "s3",
	Short: "Inspect an object store through the provider contract",
	Long: `Inspect an object store. With no --endpoint-url, the store is this cluster's
Predastore, read from this node's config. With --endpoint-url, the store is any
S3-compatible endpoint, with credentials from --profile or the AWS credential chain.`,
}

var s3StatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the health of the object store",
	Long: `Show the provider, endpoint, health and probe latency of the object store,
then the provider's own sections. For this cluster, the Predastore section shows
the encoding, the meta node Raft state and the blob nodes. The command exits 0
only when the health is healthy.`,
	Args:          cobra.NoArgs,
	RunE:          runS3Status,
	SilenceUsage:  true,
	SilenceErrors: true,
}

func init() {
	adminCmd.AddCommand(s3Cmd)
	s3Cmd.AddCommand(s3StatusCmd)

	s3Cmd.PersistentFlags().String("endpoint-url", "", "S3 endpoint URL (default: this cluster's Predastore)")
	s3Cmd.PersistentFlags().String("region", "", "Region of the store (default: this node's Predastore region, or the AWS config)")
	s3Cmd.PersistentFlags().String("ca-bundle", "", "CA certificate to trust (default: this node's CA for this cluster; the AWS config or the system CAs with --endpoint-url)")
	s3Cmd.PersistentFlags().String("profile", "", "AWS profile for --endpoint-url credentials (default: the AWS credential chain)")
}

func runS3Status(cmd *cobra.Command, _ []string) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), objectStatusTimeout)
	defer cancel()

	store, _, readErr, err := openObjectStore(ctx, cmd)
	if err != nil {
		return err
	}
	return s3Status(ctx, store, readErr, cmd.OutOrStdout())
}

// s3Status prints the status of store and returns an error when its health is
// not healthy, so that a script can use the command as a check. readErr, when
// set, gives the error that the status replaced with a fixed message.
func s3Status(ctx context.Context, store objectprovider.ObjectStore, readErr func() error, w io.Writer) error {
	status, err := store.GetStatus(ctx, objectprovider.GetStatusRequest{})
	if err != nil {
		return fmt.Errorf("get object store status: %w", err)
	}
	if err := renderObjectStatus(w, status); err != nil {
		return err
	}
	if status.Health == objectprovider.HealthHealthy {
		return nil
	}
	if readErr != nil {
		if code, httpStatus, ok := gatewayErrorCode(readErr()); ok {
			return fmt.Errorf("object store health is %s: the gateway refused the status request with %s (HTTP %d)", status.Health, code, httpStatus)
		}
		if profileErr, ok := errors.AsType[awsconfig.SharedConfigProfileNotExistError](readErr()); ok {
			return fmt.Errorf("object store health is %s: AWS profile %q is not in the AWS config or credentials file", status.Health, profileErr.Profile)
		}
	}
	return fmt.Errorf("object store health is %s", status.Health)
}

// gatewayErrorCode gives only the code and HTTP status of a gateway error. Its
// message and any other error text can hold a URL, so they are not shown.
func gatewayErrorCode(err error) (string, int, bool) {
	var adminErr *adminError
	if !errors.As(err, &adminErr) || !errorCodePattern.MatchString(adminErr.Code) {
		return "", 0, false
	}
	return adminErr.Code, adminErr.StatusCode, true
}

var errorCodePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.]{0,63}$`)

// displayEndpoint is the scheme and host of endpoint. The path can hold a
// proxy token, so it is not shown.
func displayEndpoint(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "endpoint"
	}
	return u.Scheme + "://" + u.Host
}

// openObjectStore builds the store that the s3 persistent flags select, with
// the Region that it resolved. For this cluster, it also returns the last
// error of the status source.
func openObjectStore(ctx context.Context, cmd *cobra.Command) (objectprovider.ObjectStore, string, func() error, error) {
	endpointURL, _ := cmd.Flags().GetString("endpoint-url")
	region, _ := cmd.Flags().GetString("region")
	caBundle, _ := cmd.Flags().GetString("ca-bundle")
	profile, _ := cmd.Flags().GetString("profile")

	if endpointURL != "" {
		if region == "" {
			var err error
			if region, err = profileRegion(ctx, profile); err != nil {
				return nil, "", nil, err
			}
		}
		store, err := s3compat.New(ctx, s3compat.Config{Endpoint: endpointURL, Region: region, CABundle: caBundle, Profile: profile})
		return store, region, nil, err
	}

	if profile != "" {
		return nil, "", nil, errors.New("--profile applies only with --endpoint-url; this cluster's store uses the node's Predastore credentials")
	}
	cfg, err := loadLocalConfig()
	if err != nil {
		return nil, "", nil, fmt.Errorf("no local node config (%w); pass --endpoint-url to use another store", err)
	}
	node := cfg.Nodes[cfg.Node]
	if !predastoreConfigured(node) {
		return nil, "", nil, errors.New("this node's config sets no Predastore store; pass --endpoint-url to use another store")
	}
	if region == "" {
		region = node.Predastore.Region
	}
	if caBundle == "" {
		caBundle = nodeCABundle(cfg)
	}
	target := adminTarget{endpoint: localGatewayEndpoint(node), region: node.Region, caBundle: caBundle}
	read, readErr := recordStatusError(gatewayStatusSource(target))
	store, err := clusterObjectStore(ctx, node, region, caBundle, read)
	return store, region, readErr, err
}

// clusterObjectStore is this cluster's Predastore, as the node config sets it,
// with its status from read.
func clusterObjectStore(ctx context.Context, node config.Config, region, caBundle string, read predastore.StatusSource) (*predastore.Store, error) {
	if region == "" {
		region = node.Predastore.Region
	}
	return predastore.New(ctx, predastore.Config{
		Host:         node.Predastore.Host,
		Region:       region,
		AccessKey:    node.Predastore.AccessKey,
		SecretKey:    node.Predastore.SecretKey,
		CABundle:     caBundle,
		StatusSource: read,
	})
}

// recordStatusError returns read and a function that gives the last error of
// read. A status shows a fixed message in place of that error.
func recordStatusError(read predastore.StatusSource) (predastore.StatusSource, func() error) {
	var last error
	return func(ctx context.Context) (*predastore.ClusterStatus, error) {
		cluster, err := read(ctx)
		last = err
		return cluster, err
	}, func() error { return last }
}

// gatewayStatusSource reads the cluster state with the signed spinifex
// GetStorageStatus action, the same request that the web console makes.
func gatewayStatusSource(target adminTarget) predastore.StatusSource {
	return func(ctx context.Context) (*predastore.ClusterStatus, error) {
		var out predastore.ClusterStatus
		if err := callSpinifexAction(ctx, target, url.Values{"Action": {"GetStorageStatus"}}, &out); err != nil {
			return nil, err
		}
		return &out, nil
	}
}

// predastoreConfigured reports whether the node config sets a Predastore store.
func predastoreConfigured(node config.Config) bool {
	p := node.Predastore
	return p.Host != "" && p.Region != "" && p.AccessKey != "" && p.SecretKey != ""
}

func nodeCABundle(cfg *config.ClusterConfig) string {
	return filepath.Join(cfg.NodeBaseDir(), "config", "ca.pem")
}

// profileRegion is the Region that the AWS config gives for profile, as the
// AWS CLI resolves it when --region is not set.
func profileRegion(ctx context.Context, profile string) (string, error) {
	var opts []func(*awsconfig.LoadOptions) error
	if profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(profile))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return "", fmt.Errorf("load AWS configuration: %w", err)
	}
	if awsCfg.Region == "" {
		return "", errors.New("--region is required with --endpoint-url when the AWS config sets no Region")
	}
	return awsCfg.Region, nil
}

// renderObjectStatus prints the generic status lines, then each section with
// its title.
func renderObjectStatus(w io.Writer, status *objectprovider.Status) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "Provider:\t%s\n", status.Provider)
	fmt.Fprintf(tw, "Endpoint:\t%s\n", displayEndpoint(status.Endpoint))
	fmt.Fprintf(tw, "Health:\t%s\n", status.Health)
	fmt.Fprintf(tw, "Latency:\t%d ms\n", status.Latency.Milliseconds())
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, section := range status.Details {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
		if err := renderStatusSection(w, section, true); err != nil {
			return err
		}
	}
	return nil
}

// emptyTableText replaces the header of a table with no rows with a sentence,
// as scripts that parse the output expect.
var emptyTableText = map[string]string{"Blob Nodes": "No blob nodes configured."}

// renderStatusSection prints the title when withTitle is set, then the fields
// as aligned "Name: value" lines, then the table.
func renderStatusSection(w io.Writer, section objectprovider.StatusSection, withTitle bool) error {
	if withTitle {
		if _, err := fmt.Fprintln(w, section.Title); err != nil {
			return err
		}
	}
	if len(section.Fields) > 0 {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, f := range section.Fields {
			fmt.Fprintf(tw, "%s:\t%s\n", f.Name, f.Value)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	table := section.Table
	if table == nil {
		return nil
	}
	if text, ok := emptyTableText[section.Title]; ok && len(table.Rows) == 0 {
		_, err := fmt.Fprintln(w, text)
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(table.Columns, "\t"))
	for _, row := range table.Rows {
		fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	return tw.Flush()
}
