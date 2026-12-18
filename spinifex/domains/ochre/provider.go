package ochre

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"
	"uuid"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/bedrockruntime"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// providerHTTPTimeout bounds outbound calls to both provider backends. It is
// long because Phase 1 is synchronous (no streaming) and matches the
// platform's tolerance for a single Converse call.
const providerHTTPTimeout = 15 * time.Minute

// Provider translates a Converse request into a backend's native wire format
// and back. vllmProvider serves self-hosted models over OpenAI chat
// completions; anthropicProvider (via newAnthropicProvider) serves Claude
// over the Anthropic Messages API with a per-call API key baked in.
type Provider interface {
	Converse(ctx context.Context, modelID string, input *bedrockruntime.ConverseInput) (*bedrockruntime.ConverseOutput, error)
}

// Router resolves a modelId to its catalog entry and dispatches Converse,
// ConverseStream, InvokeModel and InvokeModelWithResponseStream to the
// matching backend, resolving self-host endpoints and provider credentials.
type Router struct {
	resolver         CredentialResolver
	endpointResolver EndpointResolver
	recorder         Recorder
	access           AccessResolver
	// provisioned resolves a provisioned-throughput ARN's commitment.
	// Nil (a Router built without one) means every operation rejects any PT
	// ARN as ResourceNotFoundException rather than a bare modelId's denial.
	provisioned *ProvisionedStore
	// guardrails resolves a request's GuardrailConfig or guardrail header.
	// Nil fails closed on any guardrail (ResourceNotFoundException) rather
	// than proceeding unguarded; a request with none is unaffected.
	guardrails *GuardrailStore
	// embedder drives topicPolicy's semantic match. Nil falls back to the
	// guardrail engine's literal matcher (see assessTopicPolicy).
	embedder Embedder
}

// NewRouter constructs a Router. A nil resolver, endpointResolver, or
// recorder falls back to a no-op, and a nil access denies every model, so a
// Router is always safe to use even before the real stores are wired in. A
// nil embedder leaves topicPolicy on the literal matcher alone.
func NewRouter(resolver CredentialResolver, endpointResolver EndpointResolver, recorder Recorder, access AccessResolver, provisioned *ProvisionedStore, guardrails *GuardrailStore, embedder Embedder) *Router {
	if resolver == nil {
		resolver = NoopCredentialResolver
	}
	if endpointResolver == nil {
		endpointResolver = NewStaticEndpointResolver(nil)
	}
	if recorder == nil {
		recorder = NoopRecorder
	}
	if access == nil {
		access = DenyAllAccessResolver
	}
	return &Router{resolver: resolver, endpointResolver: endpointResolver, recorder: recorder, access: access, provisioned: provisioned, guardrails: guardrails, embedder: embedder}
}

// vendorKey resolves the API key for a "provider:<vendor>" catalog tier. Any
// tier other than Anthropic is ResourceNotFoundException; an Anthropic tier
// with no resolvable credential is AccessDeniedException.
func (rt *Router) vendorKey(ctx context.Context, accountID, provider string) (string, error) {
	vendor, ok := strings.CutPrefix(provider, providerPrefix)
	if !ok || vendor != vendorAnthropic {
		return "", errors.New(awserrors.ErrorResourceNotFoundException)
	}
	key, resolvable, err := rt.resolver.Resolve(ctx, accountID, vendor)
	if err != nil {
		return "", err
	}
	if !resolvable {
		return "", errors.New(awserrors.ErrorAccessDeniedException)
	}
	return key, nil
}

// refuseConverseRoles fails a message whose role is not user or assistant, the
// only Converse roles, before a guardrail, admission or a provider sees it.
func refuseConverseRoles(messages []*bedrockruntime.Message) error {
	for _, m := range messages {
		if m == nil {
			return errors.New(awserrors.ErrorValidationException)
		}
		switch aws.StringValue(m.Role) {
		case bedrockruntime.ConversationRoleUser, bedrockruntime.ConversationRoleAssistant:
		default:
			return errors.New(awserrors.ErrorValidationException)
		}
	}
	return nil
}

// Converse routes modelID to its provider via the catalog. Unknown modelIds
// and unresolvable vendors return ResourceNotFoundException; an ungranted
// model, or a vendor with no resolvable credential, returns
// AccessDeniedException. Every exit records an InvocationRecord via the
// deferred closure, matching pumpConverseStream's treatment of the streaming
// path.
func (rt *Router) Converse(ctx context.Context, accountID, modelID string, input *bedrockruntime.ConverseInput) (out *bedrockruntime.ConverseOutput, err error) {
	requestID := uuid.NewV4().String()
	start := time.Now()
	var backend string
	defer func() {
		httpStatus, code := recordOutcome(err)
		var inputTokens, outputTokens int64
		if out != nil && out.Usage != nil {
			inputTokens = aws.Int64Value(out.Usage.InputTokens)
			outputTokens = aws.Int64Value(out.Usage.OutputTokens)
		}
		inputText, ierr := json.Marshal(input)
		if ierr != nil {
			slog.Error("bedrock converse: failed to marshal input for recording", "model", modelID, "err", ierr)
		}
		var outputText []byte
		if out != nil {
			var oerr error
			outputText, oerr = json.Marshal(out)
			if oerr != nil {
				slog.Error("bedrock converse: failed to marshal output for recording", "model", modelID, "err", oerr)
			}
		}
		rt.recorder.Record(ctx, InvocationRecord{
			RequestID:    requestID,
			AccountID:    accountID,
			ModelID:      modelID,
			Operation:    OperationConverse,
			Backend:      backend,
			LatencyMs:    time.Since(start).Milliseconds(),
			HTTPStatus:   httpStatus,
			ErrorCode:    code,
			InputTokens:  inputTokens,
			OutputTokens: outputTokens,
			InputText:    string(inputText),
			OutputText:   string(outputText),
		})
	}()

	// Translate before resolve: a PT ARN is swapped for the commitment's own
	// (account, foundation model) here, before catalog lookup, access grant,
	// and endpoint resolution all act on it. Assigns the named err, so the
	// deferred closure records a rejected PT ARN the same as any other
	// failed invocation.
	if err = refuseConverseRoles(input.Messages); err != nil {
		return nil, err
	}
	var ptAccountID string
	ptAccountID, modelID, err = resolveInferenceTarget(ctx, accountID, modelID, rt.provisioned)
	if err != nil {
		return nil, err
	}
	// Assigns the named err, so the deferred closure records a denied
	// invocation the same as any other failed one.
	entry, err := grantedCatalogEntry(ctx, accountID, modelID, rt.access)
	if err != nil {
		return nil, err
	}
	if err = refuseSystemEmbeddingCommitment(ptAccountID, modelID); err != nil {
		return nil, err
	}

	backend = entry.Provider
	// An embedding model has no chat endpoint; refused before admission.
	if err = refuseEmbeddingOperation(entry); err != nil {
		return nil, err
	}
	if input.GuardrailConfig != nil {
		if err = refuseGuardContentSelectors(input.System, input.Messages); err != nil {
			return nil, err
		}
	}

	var p Provider
	if entry.Provider == tierSelfHost {
		var release func()
		release, err = admitSelfHost(ctx, rt.provisioned, ptAccountID, modelID, entry)
		if err != nil {
			return nil, err
		}
		defer release()
		if ptAccountID != "" {
			p = newVLLMProviderForAccount(rt.endpointResolver, ptAccountID)
		} else {
			p = newVLLMProvider(rt.endpointResolver)
		}
	} else {
		var key string
		key, err = rt.vendorKey(ctx, accountID, entry.Provider)
		if err != nil {
			return nil, err
		}
		p = newAnthropicProvider(key)
	}

	// An INPUT block returns early with a guarded ConverseOutput, never
	// reaching p.Converse; inputAssessments survives past the INPUT branch
	// so a Trace at the end can report both INPUT and OUTPUT halves.
	var inputAssessments []*bedrockruntime.GuardrailAssessment
	modelInput := input
	gc := input.GuardrailConfig
	if gc != nil {
		ident, version := aws.StringValue(gc.GuardrailIdentifier), aws.StringValue(gc.GuardrailVersion)
		var blockedIn bool
		var messageIn string
		var maskedIn []string
		blockedIn, messageIn, maskedIn, inputAssessments, err = enforceGuardrail(ctx, rt.guardrails, rt.embedder, accountID, ident, version,
			bedrockruntime.GuardrailContentSourceInput, converseGuardrailTexts(input))
		if err != nil {
			return nil, err
		}
		if blockedIn {
			out = blockedConverseOutput(messageIn, time.Since(start))
			if aws.StringValue(gc.Trace) == bedrockruntime.GuardrailTraceEnabled {
				out.Trace = converseGuardrailTrace(ident, inputAssessments, nil)
			}
			return out, nil
		}
		// The model gets a masked copy; the recorded request stays the caller's original.
		modelInput, err = maskedConverseInput(input, maskedIn)
		if err != nil {
			return nil, err
		}
	}

	out, err = p.Converse(ctx, modelID, modelInput)
	if err != nil || gc == nil {
		return out, err
	}

	ident, version := aws.StringValue(gc.GuardrailIdentifier), aws.StringValue(gc.GuardrailVersion)
	blockedOut, messageOut, redacted, outputAssessments, gerr := enforceGuardrail(ctx, rt.guardrails, rt.embedder, accountID, ident, version,
		bedrockruntime.GuardrailContentSourceOutput, converseOutputTexts(out))
	if gerr != nil {
		err = gerr
		return nil, err
	}
	if blockedOut {
		out.Output.Message.Content = []*bedrockruntime.ContentBlock{{Text: aws.String(messageOut)}}
		out.StopReason = aws.String(bedrockruntime.StopReasonGuardrailIntervened)
	} else {
		setConverseOutputTexts(out, redacted)
	}
	if aws.StringValue(gc.Trace) == bedrockruntime.GuardrailTraceEnabled {
		out.Trace = converseGuardrailTrace(ident, inputAssessments, outputAssessments)
	}
	return out, nil
}

// Converse is the bedrock-runtime Converse entry point used by the gateway
// route table. All dependency params may be nil; NewRouter supplies safe
// fallbacks (deny-all access, PT-ARN- and GuardrailConfig-rejecting).
func Converse(ctx context.Context, accountID, modelID string, input *bedrockruntime.ConverseInput, resolver CredentialResolver, endpointResolver EndpointResolver, recorder Recorder, access AccessResolver, provisioned *ProvisionedStore, guardrails *GuardrailStore, embedder Embedder) (*bedrockruntime.ConverseOutput, error) {
	return NewRouter(resolver, endpointResolver, recorder, access, provisioned, guardrails, embedder).Converse(ctx, accountID, modelID, input)
}

// ConverseStreamProvider is the optional streaming capability a Provider may
// implement. Both shipped backends (vLLM, Anthropic) do; Router.ConverseStream
// type-asserts the resolved Provider to it rather than widening Provider
// itself, so a future non-streaming-capable backend still compiles.
type ConverseStreamProvider interface {
	ConverseStream(ctx context.Context, modelID string, input *bedrockruntime.ConverseStreamInput) (converseStreamSource, error)
}

// converseStreamToConverseInput adapts a ConverseStreamInput to a
// ConverseInput carrying only the fields buildVLLMRequest/buildAnthropicRequest
// read (Messages, System, InferenceConfig). The two generated types are
// otherwise structurally identical field-for-field; this lets the streaming
// path reuse the exact same request builders as Converse.
func converseStreamToConverseInput(input *bedrockruntime.ConverseStreamInput) *bedrockruntime.ConverseInput {
	return &bedrockruntime.ConverseInput{
		Messages:        input.Messages,
		System:          input.System,
		InferenceConfig: input.InferenceConfig,
	}
}

// ConverseStream routes modelID to its provider via the catalog, exactly like
// Converse — including the same translate-before-resolve treatment of a PT
// ARN via rt.provisioned — then requires the resolved provider to also
// implement ConverseStreamProvider.
func (rt *Router) ConverseStream(ctx context.Context, accountID, modelID string, input *bedrockruntime.ConverseStreamInput) (converseStreamSource, error) {
	// Translate before resolve, exactly like Converse: a PT ARN is swapped
	// for the commitment's own (account, foundation model) before catalog
	// lookup and endpoint resolution act on it.
	if err := refuseConverseRoles(input.Messages); err != nil {
		return nil, err
	}
	ptAccountID, modelID, err := resolveInferenceTarget(ctx, accountID, modelID, rt.provisioned)
	if err != nil {
		return nil, err
	}
	entry, err := grantedCatalogEntry(ctx, accountID, modelID, rt.access)
	if err != nil {
		return nil, err
	}
	if err := refuseSystemEmbeddingCommitment(ptAccountID, modelID); err != nil {
		return nil, err
	}

	// An embedding model has no chat endpoint; refused before admission.
	if err := refuseEmbeddingOperation(entry); err != nil {
		return nil, err
	}

	var p Provider
	// selfHostRelease is non-nil only on the self-host branch below; it gates
	// whether the eventual source gets slot-release wrapping and whether an
	// error return past this point must release the slot explicitly.
	var selfHostRelease func()
	if entry.Provider == tierSelfHost {
		selfHostRelease, err = admitSelfHost(ctx, rt.provisioned, ptAccountID, modelID, entry)
		if err != nil {
			return nil, err
		}
		if ptAccountID != "" {
			p = newVLLMProviderForAccount(rt.endpointResolver, ptAccountID)
		} else {
			p = newVLLMProvider(rt.endpointResolver)
		}
	} else {
		key, err := rt.vendorKey(ctx, accountID, entry.Provider)
		if err != nil {
			return nil, err
		}
		p = newAnthropicProvider(key)
	}

	sp, ok := p.(ConverseStreamProvider)
	if !ok {
		if selfHostRelease != nil {
			selfHostRelease()
		}
		return nil, errors.New(awserrors.ErrorValidationException)
	}

	src, err := sp.ConverseStream(ctx, modelID, input)
	if err != nil {
		if selfHostRelease != nil {
			selfHostRelease()
		}
		return nil, err
	}
	if selfHostRelease != nil {
		src = newSlotReleasingSource(src, selfHostRelease)
	}
	return src, nil
}
