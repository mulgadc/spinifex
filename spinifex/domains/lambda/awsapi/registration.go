// Package awsapi serves the Lambda REST-JSON control plane (API version
// 2015-03-31) for the actions this build supports.
package awsapi

import (
	"context"
	"crypto/cipher"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/private/protocol/json/jsonutil"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/codestore"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/passrole"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/envelope"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/rest"
)

// ServiceName is the SigV4 credential-scope service Lambda clients sign for.
const ServiceName = "lambda"

// servicePrincipal is the service a function execution role is passed to.
const servicePrincipal = "lambda.amazonaws.com"

// CodeStore is what the handlers need of the Regional code store.
type CodeStore interface {
	Put(ctx context.Context, ref codestore.Ref, code []byte) (string, error)
	PresignGet(ctx context.Context, ref codestore.Ref, sha256Hex string, ttl time.Duration) (string, error)
}

var _ CodeStore = (*codestore.Store)(nil)

// CodeStoreFunc opens the code store on first use; it fails while the store is
// not ready.
type CodeStoreFunc func(ctx context.Context) (CodeStore, error)

// Deps are the composed capabilities the Lambda control plane dispatches to.
type Deps struct {
	Meta  function.Client
	Codes CodeStoreFunc
	Roles passrole.Resolver
	// Trusts reports whether the role's trust policy lets Lambda assume it for
	// the account; false is a refusal, an error an outage.
	Trusts func(accountID, roleARN string) (bool, error)
	// AEAD seals function environment variables; it is the master key's cipher.
	AEAD cipher.AEAD
	// Exec runs synchronous attempts; nil refuses every Invoke.
	Exec Executor
	// Mappings opens the event-source mapping store; nil refuses every
	// mapping action.
	Mappings func(ctx context.Context) (MappingStore, error)
	// Sources reads a queue as a function's execution role; nil refuses
	// CreateEventSourceMapping.
	Sources SourceChecker
	// Versions publishes and lists numbered versions; nil leaves PublishVersion
	// unrouted and lists only $LATEST.
	Versions VersionOwner
	// Aliases keeps function aliases; nil leaves the alias actions unrouted.
	Aliases AliasOwner
}

// NewRegistration returns the Lambda REST-JSON registration.
func NewRegistration(deps Deps) dispatch.Registration {
	return dispatch.Registration{
		Service:       ServiceName,
		ResolveAction: deps.resolveAction,
		Dispatch:      deps.dispatch,
		Errors:        dispatch.ErrorEnvelopeRESTJSON,
		Inventory:     dispatch.Inventory{Registered: deps.router().Actions()},
	}
}

// router is the route table for the composed capabilities; ingress and serve
// both resolve through it.
func (d Deps) router() *rest.Router[routeHandler] {
	switch {
	case d.Versions != nil && d.Aliases != nil:
		return versionAliasRouter
	case d.Versions != nil:
		return versionRouter
	case d.Aliases != nil:
		return aliasRouter
	}
	return router
}

func (d Deps) resolveAction(r *http.Request) string {
	action, _, _, _ := d.router().Lookup(r.Method, r.URL.EscapedPath())
	return action
}

func readBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return nil, errors.New(awserrors.ErrorInvalidParameterValueException)
	}
	if len(body) > maxBodyBytes {
		return nil, errors.New(awserrors.ErrorRequestEntityTooLarge)
	}
	return body, nil
}

// functionARN names the function the request is about, or "*" when the request
// does not yet name a legal one, so a malformed request stays the handler's
// validation fault rather than becoming an authorization failure.
func functionARN(region, accountID, name string) string {
	if region == "" || accountID == "" || !nameRE.MatchString(name) {
		return "*"
	}
	return arn.FormatLambdaFunction(region, accountID, name)
}

// qualifiedFunctionARN names the version or alias a validated request selects,
// since Lambda matches a qualified request only against a qualified policy
// resource.
func qualifiedFunctionARN(region, accountID, name, qualifier string) string {
	base := functionARN(region, accountID, name)
	if base == "*" || qualifier == "" {
		return base
	}
	return base + ":" + qualifier
}

// serve resolves the route, authorizes the request, then runs the action.
func (d Deps) serve(w http.ResponseWriter, inv dispatch.Invocation) error {
	r := inv.Request
	action, params, handler, ok := d.router().Lookup(r.Method, r.URL.EscapedPath())
	if !ok {
		return errors.New(awserrors.ErrorInvalidAction)
	}
	if inv.AccountID == "" {
		slog.ErrorContext(r.Context(), "Lambda dispatch: no account ID in auth context")
		return errors.New(awserrors.ErrorInternalError)
	}
	body, err := readBody(r)
	if err != nil {
		return err
	}
	c := &call{AccountID: inv.AccountID, Region: inv.Region, Params: params, Query: r.URL.Query(), Body: body, Header: r.Header}

	// The region is the gateway's own, never the caller-supplied credential
	// scope, so a caller cannot sign for another region to slide out from
	// under a Deny.
	resource := "*"
	var decodeErr error
	switch action {
	case "CreateFunction":
		c.Create, decodeErr = decodeCreate(body)
		if decodeErr == nil {
			resource = functionARN(inv.Region, inv.AccountID, aws.StringValue(c.Create.FunctionName))
		}
	case "GetFunction", "GetFunctionConfiguration":
		if name, q, err := resolveTarget(c, c.Query.Get("Qualifier")); err == nil {
			resource = qualifiedFunctionARN(inv.Region, inv.AccountID, name, q)
		}
	case "GetFunctionCodeSigningConfig", "ListVersionsByFunction":
		if name, q, err := resolveTarget(c, ""); err == nil {
			resource = qualifiedFunctionARN(inv.Region, inv.AccountID, name, q)
		}
	case "ListAliases":
		// URL.Query drops malformed pairs, so the query is parsed strictly.
		if c.Query, err = url.ParseQuery(r.URL.RawQuery); err != nil {
			return invalid("The request query string could not be parsed.")
		}
		if name, _, err := resolveFunctionName(inv.Region, inv.AccountID, params[0]); err == nil {
			resource = functionARN(inv.Region, inv.AccountID, name)
		}
	case "UpdateFunctionCode", "PublishVersion", "CreateAlias", "GetAlias", "UpdateAlias", "DeleteAlias":
		if name, _, err := resolveFunctionName(inv.Region, inv.AccountID, params[0]); err == nil {
			resource = functionARN(inv.Region, inv.AccountID, name)
		}
	case "UpdateFunctionConfiguration":
		c.UpdateConfig, decodeErr = decodeUpdateConfiguration(body)
		if name, _, err := resolveFunctionName(inv.Region, inv.AccountID, params[0]); err == nil {
			resource = functionARN(inv.Region, inv.AccountID, name)
		}
	case "GetEventSourceMapping", "DeleteEventSourceMapping":
		resource = mappingARN(inv.Region, inv.AccountID, params[0])
	case "UpdateEventSourceMapping":
		c.MappingEnabled, decodeErr = decodeMappingUpdate(body)
		resource = mappingARN(inv.Region, inv.AccountID, params[0])
	case "ListFunctions":
		if c.Query, err = url.ParseQuery(r.URL.RawQuery); err != nil {
			return invalid("The request query string could not be parsed.")
		}
	case "DeleteFunction":
		// A dropped Qualifier would widen the request to the whole function,
		// so the query is parsed strictly and the target resolved before anything else.
		if c.Query, err = url.ParseQuery(r.URL.RawQuery); err != nil {
			return invalid("The request query string could not be parsed.")
		}
		if c.Delete, err = qualifiedTarget(c); err != nil {
			return err
		}
		resource = qualifiedFunctionARN(inv.Region, inv.AccountID, c.Delete.Name, c.Delete.Qualifier)
	case "Invoke":
		// Invoke validates deterministically before authorizing, and its
		// resource comes from that same validated target. URL.Query drops
		// malformed pairs, so the raw query is parsed strictly here.
		if c.Query, err = url.ParseQuery(r.URL.RawQuery); err != nil {
			return invalid("The request query string could not be parsed.")
		}
		if c.Invoke, err = validateInvoke(c); err != nil {
			return err
		}
		resource = qualifiedFunctionARN(inv.Region, inv.AccountID, c.Invoke.Name, c.Invoke.Qualifier)
	}
	if err := inv.Authorize(ServiceName, iamAction(action), []string{resource}, nil); err != nil {
		return err
	}
	if decodeErr != nil {
		return decodeErr
	}
	if action == "CreateFunction" {
		if err := d.checkPassRole(inv, aws.StringValue(c.Create.Role)); err != nil {
			return err
		}
	}
	if action == "UpdateFunctionConfiguration" && c.UpdateConfig.Role != nil {
		if err := d.checkPassRole(inv, aws.StringValue(c.UpdateConfig.Role)); err != nil {
			return err
		}
	}
	// Only CreateFunction, GetFunction and UpdateFunctionCode touch the code store.
	needsCodes := action == "CreateFunction" || action == "GetFunction" || action == "UpdateFunctionCode"
	if d.Meta == nil || (d.Codes == nil && needsCodes) {
		return errors.New(awserrors.ErrorServiceException)
	}

	out, err := handler(r.Context(), d, c)
	if err != nil {
		return err
	}
	writeJSON(w, out)
	return nil
}

// iamAction is the IAM action an API operation is authorized as.
func iamAction(action string) string {
	if action == "Invoke" {
		return "InvokeFunction"
	}
	return action
}

func (d Deps) dispatch(w http.ResponseWriter, inv dispatch.Invocation) error {
	return d.serve(w, inv)
}

// checkPassRole enforces iam:PassRole on the execution role and that its trust
// policy admits Lambda. Only the exact stored ARN resolves, and a missing
// resolver fails closed.
func (d Deps) checkPassRole(inv dispatch.Invocation, roleARN string) error {
	if roleARN == "" {
		return nil
	}
	if d.Roles == nil || d.Trusts == nil {
		return errors.New(awserrors.ErrorServiceException)
	}
	role, err := passrole.Check(d.Roles, passrole.AuthorizeFunc(inv.Authorize), inv.AccountID, roleARN, servicePrincipal)
	switch {
	case err == nil:
		trusted, terr := d.Trusts(inv.AccountID, role.ARN)
		if terr != nil {
			return terr
		}
		if !trusted {
			return invalid("The role defined for the function cannot be assumed by Lambda.")
		}
		return nil
	case errors.Is(err, passrole.ErrMalformed), errors.Is(err, passrole.ErrForeignAccount):
		return invalid("The role defined for the function cannot be assumed by Lambda.")
	case errors.Is(err, passrole.ErrNotFound):
		return invalid("The role defined for the function cannot be assumed by Lambda.")
	default:
		return err
	}
}

func writeJSON(w http.ResponseWriter, out reply) {
	if out.Status == http.StatusNoContent {
		maps.Copy(w.Header(), out.Header)
		w.WriteHeader(out.Status)
		return
	}
	var body []byte
	var err error
	if raw, ok := out.Body.(rawJSON); ok {
		body = raw
	} else {
		body, err = jsonutil.BuildJSON(out.Body)
	}
	if err != nil {
		slog.Error("Failed to marshal Lambda response", "err", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(envelope.JSONBody(awserrors.ErrorServiceException, "failed to marshal response"))
		return
	}
	maps.Copy(w.Header(), out.Header)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(out.Status)
	if _, err := w.Write(body); err != nil {
		slog.Error("Failed to write Lambda response", "err", err)
	}
}
