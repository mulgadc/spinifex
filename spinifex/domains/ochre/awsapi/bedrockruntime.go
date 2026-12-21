package awsapi

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/rest"
	"log/slog"
	"net/http"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/bedrockruntime"
	"github.com/mulgadc/spinifex/spinifex/domains/ochre"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/envelope"
)

// InvokeModel/InvokeModelWithResponseStream carry their guardrail selection
// as headers rather than body fields (unlike Converse's GuardrailConfig).
const (
	bedrockGuardrailIdentifierHeader = "X-Amzn-Bedrock-Guardrailidentifier"
	bedrockGuardrailVersionHeader    = "X-Amzn-Bedrock-Guardrailversion"
)

// bedrockRuntimeRoute maps one HTTP method + chi path pattern to an AWS action and handler.
type bedrockRuntimeRoute = rest.Route[bedrockRuntimeRouteHandler]

// bedrockRuntimeRouteHandler invokes a per-action bedrock-runtime (data-plane)
// gateway function. params holds the path params, PathUnescape'd.
// resolver is d.resolver() (credential store or no-op); endpoints is
// d.endpointResolver() over the configured pinned self-host
// endpoints; recorder is d.recorder() (invocation recorder or no-op);
// access is d.accessResolver() (grant store or deny-all); provisioned
// is d.provisionedStore(inv.Region), consulted when modelId is a PT ARN;
// guardrails is d.guardrailStore(inv.Region); embedder is d.Embedder,
// driving guardrail topicPolicy's semantic match.
type bedrockRuntimeRouteHandler func(ctx context.Context, accountID string, params []string, body []byte, resolver ochre.CredentialResolver, endpoints ochre.EndpointResolver, recorder ochre.Recorder, access ochre.AccessResolver, provisioned *ochre.ProvisionedStore, guardrails *ochre.GuardrailStore, embedder ochre.Embedder) (any, error)

// bedrockRuntimeRoutes is the dispatch table. InvokeModel has no handler
// function here: BedrockRuntime_Request special-cases its action to bypass
// the JSON-marshaling dispatch below, since its response is raw bytes.
var bedrockRuntimeRoutes = []bedrockRuntimeRoute{
	{Method: "POST", Pattern: "/model/{modelId}/converse", Action: "Converse",
		Handler: func(ctx context.Context, acct string, p []string, b []byte, resolver ochre.CredentialResolver, endpoints ochre.EndpointResolver, recorder ochre.Recorder, access ochre.AccessResolver, provisioned *ochre.ProvisionedStore, guardrails *ochre.GuardrailStore, embedder ochre.Embedder) (any, error) {
			input := new(bedrockruntime.ConverseInput)
			if len(b) > 0 {
				if err := json.Unmarshal(b, input); err != nil {
					return nil, errors.New(awserrors.ErrorValidationException)
				}
			}
			return ochre.Converse(ctx, acct, p[0], input, resolver, endpoints, recorder, access, provisioned, guardrails, embedder)
		}},
	{Method: "POST", Pattern: "/model/{modelId}/invoke", Action: "InvokeModel", Handler: nil},
	{Method: "POST", Pattern: "/model/{modelId}/converse-stream", Action: "ConverseStream", Handler: nil},
	{Method: "POST", Pattern: "/model/{modelId}/invoke-with-response-stream", Action: "InvokeModelWithResponseStream", Handler: nil},
	{Method: "POST", Pattern: "/guardrail/{guardrailIdentifier}/version/{guardrailVersion}/apply", Action: "ApplyGuardrail",
		Handler: func(ctx context.Context, acct string, p []string, b []byte, _ ochre.CredentialResolver, _ ochre.EndpointResolver, _ ochre.Recorder, _ ochre.AccessResolver, _ *ochre.ProvisionedStore, guardrails *ochre.GuardrailStore, embedder ochre.Embedder) (any, error) {
			input := new(bedrockruntime.ApplyGuardrailInput)
			if len(b) > 0 {
				if err := json.Unmarshal(b, input); err != nil {
					return nil, errors.New(awserrors.ErrorValidationException)
				}
			}
			// The SDK drops members it does not model, such as image, so a
			// block without text is one the guardrail cannot check.
			for _, c := range input.Content {
				if c == nil || c.Text == nil {
					return nil, errors.New(awserrors.ErrorValidationException)
				}
			}
			input.GuardrailIdentifier = aws.String(p[0])
			input.GuardrailVersion = aws.String(p[1])
			return ochre.ApplyGuardrail(ctx, acct, guardrails, embedder, input)
		}},
}

// bedrockRuntimeRouter matches an escaped request path against bedrockRuntimeRoutes.
var bedrockRuntimeRouter = rest.NewRouter("bedrock-runtime", bedrockRuntimeRoutes)

// BedrockRuntime_Request dispatches bedrock-runtime (data-plane) REST-JSON
// requests: resolves method+path to an action, reads the body, calls the
// handler, and serialises the output as JSON.
func (d Deps) bedrockRuntime(w http.ResponseWriter, inv dispatch.Invocation) error {
	r := inv.Request
	action, params, handler, ok := bedrockRuntimeRouter.Lookup(r.Method, r.URL.EscapedPath())
	if !ok {
		slog.DebugContext(r.Context(), "bedrock-runtime: no route for request", "method", r.Method, "path", r.URL.Path)
		return errors.New(awserrors.ErrorInvalidAction)
	}
	if action != "ApplyGuardrail" && len(params[0]) > ochre.MaxModelIDLength {
		return errors.New(awserrors.ErrorValidationException)
	}

	// Hoisted above the policy check because the resolver builds ARNs from it.
	accountID := inv.AccountID
	if accountID == "" {
		slog.ErrorContext(r.Context(), "BedrockRuntime_Request: no account ID in auth context")
		// InternalError, not ServerInternal: the policy gate used to reach this
		// case first and that is the code the caller has always seen.
		return errors.New(awserrors.ErrorInternalError)
	}

	// Every bedrock-runtime action names its model or guardrail in the path, so
	// the gate resolves before the body is read at all.
	resources, err := ResourceARNs("bedrock-runtime", action, inv.Region, accountID, params, nil)
	if err != nil {
		return err
	}
	if err := inv.Authorize("bedrock-runtime", action, resources, nil); err != nil {
		return err
	}

	// Ochre metering. RPM is a local, in-memory check —
	// cheap enough to run before the body is even read. The token cap reads
	// the stream-fed usage counter, so it goes second; both are no-ops
	// (nil-safe on gw.Quota) unless their dimension is explicitly enabled.
	if err := d.checkRPM(accountID); err != nil {
		return err
	}
	if err := d.checkTokens(r.Context(), accountID); err != nil {
		return err
	}

	body, err := dispatch.ReadBoundedBody(r)
	if err != nil {
		slog.ErrorContext(r.Context(), "BedrockRuntime_Request: failed to read body", "err", err)
		return err
	}

	// InvokeModel returns provider-native bytes, not a struct WriteJSONResponse
	// could marshal, so it writes its own response body directly.
	if action == "InvokeModel" {
		guardrailIdent := r.Header.Get(bedrockGuardrailIdentifierHeader)
		guardrailVersion := r.Header.Get(bedrockGuardrailVersionHeader)
		respBody, contentType, err := ochre.InvokeModel(r.Context(), accountID, params[0], body, d.resolver(), d.endpointResolver(), d.recorder(), d.accessResolver(), d.provisionedStore(inv.Region), guardrailIdent, guardrailVersion, d.guardrailStore(inv.Region), d.Embedder)
		if err != nil {
			return err
		}
		ochre.WriteRawResponse(w, respBody, contentType)
		return nil
	}

	// ConverseStream and InvokeModelWithResponseStream own w directly and
	// write framed event-stream bytes as they arrive, rather than one
	// buffered struct/body WriteJSONResult/WriteRawResponse could send in
	// one shot. Each returns an error ONLY for a pre-first-frame failure
	// (-> ErrorHandler); once streaming starts they always return nil,
	// surfacing any further failure as an in-band exception event.
	if action == "ConverseStream" {
		return ochre.ConverseStream(r.Context(), w, accountID, params[0], body, d.resolver(), d.endpointResolver(), d.recorder(), d.accessResolver(), d.provisionedStore(inv.Region), d.guardrailStore(inv.Region), d.Embedder)
	}
	if action == "InvokeModelWithResponseStream" {
		guardrailIdent := r.Header.Get(bedrockGuardrailIdentifierHeader)
		guardrailVersion := r.Header.Get(bedrockGuardrailVersionHeader)
		return ochre.InvokeModelWithResponseStream(r.Context(), w, accountID, params[0], body, d.resolver(), d.endpointResolver(), r.Header.Get("Content-Type"), d.recorder(), d.accessResolver(), d.provisionedStore(inv.Region), guardrailIdent, guardrailVersion, d.guardrailStore(inv.Region), d.Embedder)
	}

	output, err := handler(r.Context(), accountID, params, body, d.resolver(), d.endpointResolver(), d.recorder(), d.accessResolver(), d.provisionedStore(inv.Region), d.guardrailStore(inv.Region), d.Embedder)
	if err != nil {
		return err
	}

	envelope.WriteJSONResult(w, output)
	return nil
}
