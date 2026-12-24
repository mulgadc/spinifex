package admin

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/admission/quota"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/ochre"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	accountteardown "github.com/mulgadc/spinifex/spinifex/operator/accountlifecycle"
	"github.com/mulgadc/spinifex/spinifex/operator/activation"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// ServiceName is the SigV4 credential-scope service the operator tooling signs for.
const ServiceName = "spinifex"

// ModelAccess is the writable grant store the model-access actions drive.
type ModelAccess interface {
	Grant(ctx context.Context, accountID, modelID string) error
	Revoke(ctx context.Context, accountID, modelID string) error
	List(ctx context.Context, accountID string) ([]string, error)
}

var _ ModelAccess = (*ochre.ModelAccessStore)(nil)

// Deps are the capabilities the spinifex Query actions run against. A nil NATS
// connection or nil ModelAccess answers the actions that need it with
// ServerInternal; nil Credentials and Access resolve nothing and grant nothing.
type Deps struct {
	Version     string
	Commit      string
	NATS        *nats.Conn
	RootCAs     *x509.CertPool
	ActiveNodes func(ctx context.Context) int
	// NodeID names this gateway in a deletion job's holder field; the host
	// name stands in when it is empty.
	NodeID      string
	ModelAccess ModelAccess
	Credentials ochre.CredentialResolver
	Access      ochre.AccessResolver

	// The /admin methods run against these. A nil IAM or Quota answers the
	// methods that need it with InternalError.
	IAM iamdomain.IAMService
	// Termination is the concrete IAM service, the only holder of the capability
	// to quiesce and remove an account. DeleteAccount needs it.
	Termination accountteardown.IAMBackend
	// PlatformCleaner is the in-process EC2 platform cleanup every DeleteAccount
	// runs. Nil refuses a request that is not a dry run.
	PlatformCleaner accountteardown.PlatformCleaner
	// ComputeCleaner and StorageCleaner are the EC2 instance, spot request and
	// volume cleanup. Nil refuses a request that is not a dry run.
	ComputeCleaner accountteardown.ComputeStage
	StorageCleaner accountteardown.StorageStage
	Quota          *quota.Service
	// Branding serves the console branding methods; nil refuses them.
	Branding *ConsoleBranding
	// BrandingRoleARN is the one role whose sessions may also call the console
	// branding methods, still subject to IAM. Empty admits IAM users only.
	BrandingRoleARN   string
	ExpectedNodes     int
	NodeIDs           []string
	GatewayNodeIDs    []string
	BucketStore       accountteardown.BucketStore
	SignupMaxAccounts int
	// Region and the SQS observations serve the SQS enable and status actions.
	Region                 string
	SQSWorkerPolling       func() bool
	SQSTenantAPIRegistered func() bool

	// NetworkTests holds node-to-node throughput tests; nil refuses them.
	NetworkTests NetworkTestStore

	// Activation serves the activation and update actions; nil refuses them.
	Activation *activation.Service

	// teardownOptions tune the teardown engine in tests; nil in production.
	teardownOptions []accountteardown.ClusterOption
	// networkTestServeTimeout overrides the serve deadline in tests; zero in production.
	networkTestServeTimeout time.Duration
}

// adminActions are the actions only the super-admin account may call.
var adminActions = map[string]bool{
	"GetVersion":           true,
	"GetNodes":             true,
	"GetNodeFacts":         true,
	"StartNetworkTest":     true,
	"DescribeNetworkTests": true,
	"GetVMs":               true,
	"GetStorageStatus":     true,
	"PromoteImage":         true,
	"GrantModelAccess":     true,
	"RevokeModelAccess":    true,
	"ListModelAccess":      true,
	"ListOchreCatalog":     true,
	"EnsureSQSWorker":      true,
	"EnableSQS":            true,
	"DescribeSQS":          true,
	"GetActivationStatus":  true,
	"ActivateCluster":      true,
	"SetActivationEmail":   true,
	"GetUpdateStatus":      true,
}

// AdminActionNames lists the actions only the super-admin account may call, sorted.
func AdminActionNames() []string {
	return slices.Sorted(maps.Keys(adminActions))
}

// ActionNames lists every action the registration dispatches, sorted.
func ActionNames() []string {
	names := append(AdminActionNames(), GetInstanceMetricsAction, GetInstanceTypeCapacityAction, GetNodeMetricsAction)
	slices.Sort(names)
	return names
}

// NewRegistration returns the spinifex Query control-plane registration.
func NewRegistration(deps Deps) dispatch.Registration {
	return dispatch.Registration{
		Service:       ServiceName,
		ResolveAction: resolveAction,
		Dispatch:      deps.dispatch,
		Errors:        dispatch.ErrorEnvelopeXML,
		Traits:        dispatch.ServiceTraits{XMLErrorShape: dispatch.XMLErrorShapeEC2},
		Inventory:     dispatch.Inventory{Registered: ActionNames()},
	}
}

// resolveAction is the one Query Action parser telemetry and dispatch share.
// It leaves the body readable for the dispatcher and answers "" on any failure.
func resolveAction(r *http.Request) string {
	if method, ok := PathMethod(r.URL.Path); ok {
		return method
	}
	return dispatch.ResolveQueryAction(r)
}

// dispatch parses, authorizes and runs one request. The policy gate runs
// before the super-admin account gate, and both before an unknown action is
// refused, so a denied caller learns nothing about which actions exist.
func (d Deps) dispatch(w http.ResponseWriter, inv dispatch.Invocation) error {
	if isAdminPath(inv.Request.URL.Path) {
		return d.dispatchREST(w, inv)
	}
	r := inv.Request
	args, err := dispatch.ReadArgs(r)
	if err != nil {
		slog.DebugContext(r.Context(), "Spinifex: malformed query string", "err", err)
		return errors.New(awserrors.ErrorMalformedQueryString)
	}

	action := args["Action"]
	if action == "" {
		return errors.New(awserrors.ErrorMissingAction)
	}

	// Checked against the instance's ARN rather than "*", so a policy can grant
	// or deny it per instance.
	if action == GetInstanceMetricsAction {
		return d.getInstanceMetrics(w, inv, args)
	}

	if err := inv.Authorize(ServiceName, action, []string{"*"}, nil); err != nil {
		return err
	}

	accountID := inv.AccountID
	if accountID == "" {
		slog.ErrorContext(r.Context(), "Spinifex dispatch: no account ID in auth context")
		return errors.New(awserrors.ErrorServerInternal)
	}

	if (adminActions[action] || action == GetNodeMetricsAction) && accountID != awsidentifiers.DefaultAccountID() {
		slog.InfoContext(r.Context(), "Spinifex dispatch: non-admin access denied", "action", action, "accountID", accountID)
		return errors.New(awserrors.ErrorAccessDenied)
	}

	// Streams rather than returning one document, and only after both gates.
	if action == GetNodeMetricsAction {
		return d.getNodeMetrics(w, inv, args)
	}

	output, err := d.run(r.Context(), action, args, accountID)
	if err != nil {
		return err
	}

	jsonOutput, err := json.Marshal(output)
	if err != nil {
		slog.ErrorContext(r.Context(), "Failed to marshal spinifex response", "action", action, "err", err)
		return errors.New(awserrors.ErrorInternalError)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(jsonOutput); err != nil {
		slog.ErrorContext(r.Context(), "Failed to write spinifex response", "err", err)
	}
	return nil
}

// run executes one authorized action.
func (d Deps) run(ctx context.Context, action string, args map[string]string, accountID string) (any, error) {
	switch action {
	case "GetVersion":
		return GetVersion(d.Version, d.Commit)
	case "GetNodes":
		if d.NATS == nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		return GetNodes(ctx, d.NATS, d.activeNodes(ctx))
	case "GetNodeFacts":
		if d.NATS == nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		return GetNodeFacts(ctx, d.NATS, d.activeNodes(ctx))
	case "StartNetworkTest":
		return d.StartNetworkTest(ctx, args)
	case "DescribeNetworkTests":
		return d.DescribeNetworkTests(ctx, args)
	case GetInstanceTypeCapacityAction:
		if d.NATS == nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		return GetInstanceTypeCapacity(ctx, d.NATS, d.activeNodes(ctx), accountID)
	case "GetVMs":
		if d.NATS == nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		return GetVMs(ctx, d.NATS, d.activeNodes(ctx))
	case "GetStorageStatus":
		if d.NATS == nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		return GetStorageStatus(d.NATS, d.RootCAs)
	case "PromoteImage":
		if d.NATS == nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		imageID := args["ImageId"]
		if imageID == "" {
			return nil, errors.New(awserrors.ErrorMissingParameter)
		}
		return PromoteImage(ctx, d.NATS, imageID, accountID)
	case "GrantModelAccess", "RevokeModelAccess":
		// Grants are gateway-owned KV state, like the bedrock credential store,
		// so these need no NATS hop: the gateway writes the bucket it reads.
		if d.ModelAccess == nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		targetAccount, modelID := args["AccountId"], args["ModelId"]
		if targetAccount == "" || modelID == "" {
			return nil, errors.New(awserrors.ErrorMissingParameter)
		}
		var err error
		if action == "GrantModelAccess" {
			err = d.ModelAccess.Grant(ctx, targetAccount, modelID)
		} else {
			err = d.ModelAccess.Revoke(ctx, targetAccount, modelID)
		}
		if err != nil {
			return nil, err
		}
		return ochre.ModelAccessChange{AccountID: targetAccount, ModelID: modelID}, nil
	case "ListModelAccess":
		if d.ModelAccess == nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		targetAccount := args["AccountId"]
		if targetAccount == "" {
			return nil, errors.New(awserrors.ErrorMissingParameter)
		}
		models, err := d.ModelAccess.List(ctx, targetAccount)
		if err != nil {
			return nil, err
		}
		return ochre.ModelAccessList{AccountID: targetAccount, ModelIDs: models}, nil
	case "EnsureSQSWorker":
		if d.NATS == nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		size, err := sqsVolumeSize(args["VolumeSizeGiB"])
		if err != nil {
			return nil, err
		}
		return EnsureSQSWorker(ctx, d.NATS, d.NodeIDs, args["NodeId"], args["InstanceType"], size, accountID, sqsWorkerEnsureWait)
	case "EnableSQS", "DescribeSQS":
		if d.NATS == nil || d.Region == "" {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		js, err := jetstream.New(d.NATS)
		if err != nil {
			return nil, errors.New(awserrors.ErrorServerInternal)
		}
		obs := SQSObservers{WorkerPolling: d.SQSWorkerPolling, TenantAPIRegistered: d.SQSTenantAPIRegistered}
		if action == "DescribeSQS" {
			return DescribeSQS(ctx, js, d.Region, obs)
		}
		size, err := sqsVolumeSize(args["VolumeSizeGiB"])
		if err != nil {
			return nil, err
		}
		return EnableSQS(ctx, d.NATS, js, d.NodeIDs, d.ExpectedNodes, SQSEnableInput{
			Region: d.Region, NodeID: args["NodeId"], InstanceType: args["InstanceType"],
			VolumeSizeGiB: size, AccountID: accountID,
		}, obs, sqsWorkerEnsureWait)
	case "GetActivationStatus", "ActivateCluster", "SetActivationEmail", "GetUpdateStatus":
		return d.runActivation(ctx, action, args)
	case "ListOchreCatalog":
		entries, err := ochre.AdminCatalog(ctx, accountID, d.credentials(), d.access())
		if err != nil {
			return nil, err
		}
		return ochre.AdminCatalogList{Entries: entries}, nil
	default:
		return nil, errors.New(awserrors.ErrorInvalidAction)
	}
}

// activeNodes is the discovered node count, or zero when no discovery is wired.
func (d Deps) activeNodes(ctx context.Context) int {
	if d.ActiveNodes == nil {
		return 0
	}
	return d.ActiveNodes(ctx)
}

func (d Deps) credentials() ochre.CredentialResolver {
	if d.Credentials != nil {
		return d.Credentials
	}
	return ochre.NoopCredentialResolver
}

// access stages open access over the grant store, as the bedrock routes do.
func (d Deps) access() ochre.AccessResolver {
	if d.Access != nil {
		return ochre.NewStagedOpenAccessResolver(d.Access)
	}
	return ochre.DenyAllAccessResolver
}
