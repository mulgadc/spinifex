//test:in-package — the file exists to expose unexported identifiers to the
// external cmd_test package, which it can only do from inside cmd.

package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/preflight"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/mulgadc/spinifex/spinifex/providers/object/predastore"
	"github.com/spf13/pflag"
)

// Test hooks for the external cmd_test package.

// OpenFormationPort exposes openFormationPort for testing.
var OpenFormationPort = openFormationPort

// SetFirewallApplyHelper points the firewall helper at a stub and returns the
// function that restores it.
func SetFirewallApplyHelper(path string) func() {
	orig := firewallApplyHelper
	firewallApplyHelper = path
	return func() { firewallApplyHelper = orig }
}

// InitCLILogger exposes initCLILogger for testing.
var InitCLILogger = initCLILogger

// OutputStylingEnabled, IsTerminal and SetOutputStyling expose the spx colour guard.
var (
	OutputStylingEnabled = outputStylingEnabled
	IsTerminal           = isTerminal
	SetOutputStyling     = setOutputStyling
)

// CLILogLevel exposes the CLI logger's level var for testing.
var CLILogLevel = cliLogLevel

// SetVerboseFlag sets the root --verbose flag and returns the function that
// restores it.
func SetVerboseFlag(v bool) func() {
	flag := rootCmd.PersistentFlags().Lookup("verbose")
	orig := flag.Value.String()
	_ = flag.Value.Set(strconv.FormatBool(v))
	return func() { _ = flag.Value.Set(orig) }
}

// TrustsWholeAccount exposes trustsWholeAccount for testing.
var TrustsWholeAccount = trustsWholeAccount

// LocalGatewayEndpoint exposes localGatewayEndpoint for testing.
var LocalGatewayEndpoint = localGatewayEndpoint

// NewClientToken exposes newClientToken for testing.
var NewClientToken = newClientToken

// AdminHTTPClient exposes adminHTTPClient for testing.
var AdminHTTPClient = adminHTTPClient

// CreateAccountRemote exposes createAccountRemote for testing.
var CreateAccountRemote = createAccountRemote

// AdminTarget builds the unexported target struct for testing.
func AdminTarget(endpoint, region, caBundle string) adminTarget {
	return adminTarget{endpoint: endpoint, region: region, caBundle: caBundle}
}

// DecodeAdminError exposes decodeAdminError for testing.
var DecodeAdminError = decodeAdminError

// RetryableAdminError reports whether the CLI would suggest retrying err.
func RetryableAdminError(err error) bool {
	var adminErr *adminError
	return errors.As(err, &adminErr) && retryableAdminErrors[adminErr.Code]
}

// ConsoleRegion exposes consoleRegion for testing.
var ConsoleRegion = consoleRegion

// ConsoleMigrationEnabled exposes consoleMigrationEnabled for testing.
var ConsoleMigrationEnabled = consoleMigrationEnabled

// DeleteAccountRemote exposes deleteAccountRemote for testing.
var DeleteAccountRemote = deleteAccountRemote

// DescribeAccountDeletionRemote exposes describeAccountDeletionRemote for testing.
var DescribeAccountDeletionRemote = describeAccountDeletionRemote

// FollowAccountDeletion exposes followAccountDeletion for testing.
var FollowAccountDeletion = followAccountDeletion

// SetAccountDeletePollInterval shortens the follow loop's poll and returns the
// function that restores it, so a test does not wait an operator's interval.
func SetAccountDeletePollInterval(d time.Duration) func() {
	orig := accountDeletePollInterval
	accountDeletePollInterval = d
	return func() { accountDeletePollInterval = orig }
}

// PrintTeardownPlan exposes printTeardownPlan for testing.
var PrintTeardownPlan = printTeardownPlan

// PrintTeardownStage exposes printTeardownStage for testing.
var PrintTeardownStage = printTeardownStage

// PromptAccountName exposes promptAccountName for testing.
var PromptAccountName = promptAccountName

// ResolvePrincipalGrants exposes resolvePrincipalGrants for testing.
var ResolvePrincipalGrants = resolvePrincipalGrants

// PrincipalPolicyDocument exposes principalPolicyDocument for testing.
var PrincipalPolicyDocument = principalPolicyDocument

// PrincipalPolicyActions exposes principalPolicyActions for testing.
var PrincipalPolicyActions = principalPolicyActions

// ValidatePrincipalName exposes validatePrincipalName for testing.
var ValidatePrincipalName = validatePrincipalName

// AdminPrincipalPolicyName exposes the inline policy name for testing.
const AdminPrincipalPolicyName = adminPrincipalPolicyName

// PrincipalRowSpec mirrors the unexported listing row so the external test
// package can build one.
type PrincipalRowSpec struct {
	UserName string
	Grants   []string
	Keys     int
}

// DropStalePrincipalPolicies exposes dropStalePrincipalPolicies for testing.
var DropStalePrincipalPolicies = dropStalePrincipalPolicies

// RevokePrincipalKeys exposes revokePrincipalKeys for testing.
var RevokePrincipalKeys = revokePrincipalKeys

// DescribePrincipal exposes describePrincipal for testing.
func DescribePrincipal(svc iamdomain.IAMService, accountID, userName string) (PrincipalRowSpec, error) {
	row, err := describePrincipal(svc, accountID, userName)
	return PrincipalRowSpec(row), err
}

// PrintPrincipalTable exposes printPrincipalTable for testing.
func PrintPrincipalTable(accountID string, specs []PrincipalRowSpec) {
	rows := make([]principalRow, 0, len(specs))
	for _, spec := range specs {
		rows = append(rows, principalRow(spec))
	}
	printPrincipalTable(accountID, rows)
}

// PrintAccountTable exposes printAccountTable for testing.
var PrintAccountTable = printAccountTable

// AccountSummaries exposes accountSummaries for testing.
var AccountSummaries = accountSummaries

// CompareKVDigests runs "kv compare" over digest JSON documents and returns
// whether any stream diverged, plus the printed report.
func CompareKVDigests(docs ...string) (bool, string, error) {
	var nodes []nodeDigest
	for i, doc := range docs {
		got, err := loadNodeDigests(strings.NewReader(doc), "doc"+strconv.Itoa(i))
		if err != nil {
			return false, "", err
		}
		nodes = append(nodes, got...)
	}
	res, err := compareNodeDigests(nodes)
	if err != nil {
		return false, "", err
	}
	var buf bytes.Buffer
	writeCompareResult(&buf, nodes, res)
	return res.divergent(), buf.String(), nil
}

// AdminInitFlagDefault returns the registered default of an admin init flag.
func AdminInitFlagDefault(name string) string {
	return adminInitCmd.Flags().Lookup(name).DefValue
}

// S3StatusRemote prints spx admin s3 status for a Predastore store whose status
// comes from the gateway at target.
func S3StatusRemote(ctx context.Context, target adminTarget, w io.Writer) error {
	read, readErr := recordStatusError(gatewayStatusSource(target))
	store, err := predastore.New(ctx, predastore.Config{
		Host: "https://predastore.invalid", Region: target.region, AccessKey: "AKIATEST", SecretKey: "test", StatusSource: read,
	})
	if err != nil {
		return err
	}
	return s3Status(ctx, store, readErr, w)
}

// S3Status exposes s3Status for testing, with no status source error.
func S3Status(ctx context.Context, store objectprovider.ObjectStore, w io.Writer) error {
	return s3Status(ctx, store, nil, w)
}

// ExecuteRoot runs spx with args through cobra, sending cobra's own stderr
// output to stderr, and returns the command's error.
func ExecuteRoot(args []string, stderr io.Writer) error {
	rootCmd.SetArgs(args)
	rootCmd.SetErr(stderr)
	defer func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetErr(nil)
	}()
	_, err := rootCmd.ExecuteC()
	return err
}

// ExecuteRootIO runs spx with args, sends stdout and stderr to the writers,
// and puts back the default of each flag that the run set.
func ExecuteRootIO(args []string, stdout, stderr io.Writer) error {
	rootCmd.SetArgs(args)
	rootCmd.SetOut(stdout)
	rootCmd.SetErr(stderr)
	cmd, err := rootCmd.ExecuteC()
	rootCmd.SetArgs(nil)
	rootCmd.SetOut(nil)
	rootCmd.SetErr(nil)
	if cmd != nil {
		cmd.Flags().VisitAll(func(f *pflag.Flag) {
			if f.Changed {
				_ = f.Value.Set(f.DefValue)
				f.Changed = false
			}
		})
	}
	return err
}

// EnsureSQSWorkerRemote exposes ensureSQSWorkerRemote for testing, rendering
// the result as spx admin sqs ensure-worker prints it.
func EnsureSQSWorkerRemote(ctx context.Context, target adminTarget, node, instanceType string, sizeGiB int, w io.Writer) error {
	out, err := ensureSQSWorkerRemote(ctx, target, node, instanceType, sizeGiB)
	if err != nil {
		return err
	}
	renderSQSWorkerEnsure(w, out)
	return nil
}

// EnableSQSRemote exposes enableSQSRemote for testing, rendering the reply to w.
func EnableSQSRemote(ctx context.Context, target adminTarget, node, instanceType string, sizeGiB int, w io.Writer) error {
	out, err := enableSQSRemote(ctx, target, node, instanceType, sizeGiB)
	if err != nil {
		return err
	}
	renderSQSStatus(w, out)
	return nil
}

// AccountDeleteCmd exposes the delete command so a test can run it end to end.
var AccountDeleteCmd = accountDeleteCmd

// AdminPreflightCmd and RunAdminPreflight expose spx admin preflight for testing.
var (
	AdminPreflightCmd = adminPreflightCmd
	RunAdminPreflight = runAdminPreflight
)

// StubPreflightChecks replaces the full and asset-only host checks and returns
// the function that restores them.
func StubPreflightChecks(full, assets func() []preflight.Result) func() {
	origFull, origAssets := checkHost, checkHostAssets
	checkHost, checkHostAssets = full, assets
	return func() { checkHost, checkHostAssets = origFull, origAssets }
}

var PrintLoadPlan = printLoadPlan
