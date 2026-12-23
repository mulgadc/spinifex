package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mulgadc/spinifex/spinifex/operator/activation"
	"github.com/spf13/cobra"
)

const activateTimeout = time.Minute

var adminActivateCmd = &cobra.Command{
	Use:   "activate [code]",
	Short: "Show or complete the activation of this cluster",
	Long: `Activation confirms the admin email of the cluster. The confirmed address
receives security advisories, critical patch notices and release notices.
The console does not accept sign-in until the cluster is activated; the AWS
API and the CLI do not depend on it.

With no argument, show the activation status. With a 6-digit code from the
activation email, activate the cluster. --resend sends a new code and link.
--email changes the email of this cluster only and sends a code to it.`,
	Example: `  spx admin activate
  spx admin activate 123456
  spx admin activate --resend
  spx admin activate --email ops@example.com`,
	Args:          cobra.MaximumNArgs(1),
	RunE:          runAdminActivate,
	SilenceUsage:  true,
	SilenceErrors: true,
}

func init() {
	adminCmd.AddCommand(adminActivateCmd)
	adminActivateCmd.Flags().Bool("resend", false, "Send a new activation code and link to the cluster email")
	adminActivateCmd.Flags().String("email", "", "Change the cluster email and send a code to it")
	adminActivateCmd.Flags().String("endpoint", "", "Gateway endpoint (default: this node's AWS gateway)")
	adminActivateCmd.Flags().String("region", "", "SigV4 region (default: this node's region)")
	adminActivateCmd.Flags().String("ca-bundle", "", "CA certificate (default: this node's CA)")
}

// activateRequest builds the admin action for the command line, or an error
// for a combination that has no meaning.
func activateRequest(args []string, resend bool, email string) (url.Values, error) {
	email = strings.TrimSpace(email)
	set := 0
	for _, b := range []bool{len(args) == 1, resend, email != ""} {
		if b {
			set++
		}
	}
	if set > 1 {
		return nil, errors.New("give a code, --resend or --email, not more than one")
	}
	switch {
	case len(args) == 1:
		return url.Values{"Action": {"ActivateCluster"}, "Code": {strings.TrimSpace(args[0])}}, nil
	case resend:
		return url.Values{"Action": {"ActivateCluster"}, "Resend": {"true"}}, nil
	case email != "":
		if err := activation.ValidateEmail(email); err != nil {
			return nil, fmt.Errorf("--email: %w", err)
		}
		return url.Values{"Action": {"SetActivationEmail"}, "Email": {email}}, nil
	default:
		return url.Values{"Action": {"GetActivationStatus"}}, nil
	}
}

func runAdminActivate(cmd *cobra.Command, args []string) error {
	resend, _ := cmd.Flags().GetBool("resend")
	email, _ := cmd.Flags().GetString("email")
	form, err := activateRequest(args, resend, email)
	if err != nil {
		return err
	}
	target, err := resolveAdminTarget(cmd)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), activateTimeout)
	defer cancel()
	var out activation.AdminStatus
	if err := callSpinifexAction(ctx, target, form, &out); err != nil {
		return err
	}
	switch {
	case len(args) == 1:
		fmt.Fprintln(os.Stdout, "Code accepted.")
	case resend:
		fmt.Fprintf(os.Stdout, "A new code and link were sent to %s.\n", cmp.Or(out.PendingEmail, out.Email))
	case strings.TrimSpace(email) != "":
		fmt.Fprintf(os.Stdout, "A code and link were sent to %s.\n", strings.TrimSpace(email))
	}
	renderActivation(os.Stdout, out)
	return nil
}

func renderActivation(w io.Writer, s activation.AdminStatus) {
	email := s.Email
	if email == "" {
		email = "(none)"
	}
	_, _ = fmt.Fprintf(w, "Cluster ID:  %s\nMode:        %s\nState:       %s\nEmail:       %s\n", s.ClusterID, s.Mode, s.State, email)
	if s.PendingEmail != "" {
		_, _ = fmt.Fprintf(w, "Pending:     %s (the email above stays the contact until this one is confirmed)\n", s.PendingEmail)
		_, _ = fmt.Fprintln(w, "\nEnter the code sent to the pending email: spx admin activate <code>")
	}
	if !s.Reachable {
		_, _ = fmt.Fprintln(w, "The activation service cannot be reached. The state shown is the last one recorded.")
	}
	if s.Mode != activation.ModeRequired || s.State == activation.StateActivated {
		return
	}
	switch s.State {
	case activation.StateNoEmail:
		_, _ = fmt.Fprintln(w, "\nSet an email: spx admin activate --email <address>")
	default:
		_, _ = fmt.Fprintln(w, "\nEnter the code from the email: spx admin activate <code>")
	}
}
