package cli

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/mulgadc/spinifex/spinifex/providers/object/predastore"
	"github.com/spf13/cobra"
)

// storageDeprecation is printed to stderr only, so that a script that reads
// stdout sees the same lines as before.
const storageDeprecation = "spx admin storage status is deprecated; use spx admin s3 status"

var storageCmd = &cobra.Command{
	Use:    "storage",
	Short:  "Inspect predastore (S3) storage (deprecated: use spx admin s3)",
	Hidden: true,
}

var storageStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show predastore meta node raft state and blob nodes (deprecated: use spx admin s3 status)",
	Long: `Deprecated: use spx admin s3 status.

Show the predastore encoding, each meta node's raft state and the blob nodes,
as the web console's Service Metrics page does. The request goes to the AWS
gateway signed with the standard AWS credential chain (e.g. AWS_PROFILE=spinifex).
The command exits 0 when it reads the status, whatever the cluster health.`,
	Hidden:        true,
	Args:          cobra.NoArgs,
	RunE:          runStorageStatus,
	SilenceUsage:  true,
	SilenceErrors: true,
}

func init() {
	adminCmd.AddCommand(storageCmd)
	storageCmd.AddCommand(storageStatusCmd)

	storageStatusCmd.Flags().String("endpoint", "", "Gateway endpoint (default: this node's AWS gateway)")
	storageStatusCmd.Flags().String("region", "", "SigV4 region (default: this node's region)")
	storageStatusCmd.Flags().String("ca-bundle", "", "CA certificate (default: this node's CA)")
}

func runStorageStatus(cmd *cobra.Command, _ []string) error {
	fmt.Fprintln(cmd.ErrOrStderr(), storageDeprecation)

	target, err := resolveAdminTarget(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), objectStatusTimeout)
	defer cancel()
	return storageStatus(ctx, target.endpoint, gatewayStatusSource(target), cmd.OutOrStdout())
}

// storageStatus prints the Predastore sections that spx admin s3 status prints,
// without the generic status lines. Only a status that cannot be read is an
// error: a degraded cluster prints and returns nil.
func storageStatus(ctx context.Context, endpoint string, read predastore.StatusSource, w io.Writer) error {
	read, readErr := recordStatusError(read)
	status := predastore.ReadStatus(ctx, endpoint, read)
	if status.Health == objectprovider.HealthUnavailable {
		if err := readErr(); err != nil {
			return err
		}
		return fmt.Errorf("object store health is %s", status.Health)
	}
	for i, section := range status.Details {
		if i > 0 {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		if err := renderStatusSection(w, section, i > 0); err != nil {
			return err
		}
	}
	return nil
}

// decodeQueryError reads the EC2-shaped XML error envelope the gateway returns
// for spinifex actions. Any other body is reported verbatim.
func decodeQueryError(statusCode int, payload []byte) error {
	var body struct {
		Errors struct {
			Error struct {
				Code    string `xml:"Code"`
				Message string `xml:"Message"`
			} `xml:"Error"`
		} `xml:"Errors"`
		RequestID string `xml:"RequestID"`
	}
	if err := xml.Unmarshal(payload, &body); err != nil || body.Errors.Error.Code == "" {
		return fmt.Errorf("gateway returned HTTP %d: %s", statusCode, payload)
	}
	return &adminError{
		Code:       body.Errors.Error.Code,
		Message:    body.Errors.Error.Message,
		RequestID:  body.RequestID,
		StatusCode: statusCode,
	}
}
