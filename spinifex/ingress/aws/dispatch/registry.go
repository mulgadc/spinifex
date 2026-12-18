// Package dispatch is the AWS ingress registration contract. Each signed AWS
// service registers one dispatcher during role startup, and generic ingress
// selects it by SigV4 credential-scope service once the caller is authenticated.
package dispatch

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"

	"github.com/mulgadc/bluebottle/pkg/auth"
	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/envelope"
)

// ErrorEnvelope selects which generic error rendering a service's errors use.
type ErrorEnvelope int

const (
	// ErrorEnvelopeUnset is invalid; a registration must choose an envelope.
	ErrorEnvelopeUnset ErrorEnvelope = iota
	// ErrorEnvelopeXML is the AWS Query/XML error body.
	ErrorEnvelopeXML
	// ErrorEnvelopeJSON is the AWS JSON 1.1 error body with X-Amzn-Errortype.
	ErrorEnvelopeJSON
	// ErrorEnvelopeRESTJSON is the REST-JSON error body: application/json,
	// x-amzn-ErrorType, Type and message keys and any service-supplied fields.
	ErrorEnvelopeRESTJSON
	// ErrorEnvelopeJSON10Query is the AWS JSON 1.0 error body with the
	// awsQueryCompatible x-amzn-query-error header.
	ErrorEnvelopeJSON10Query
)

// IsJSON reports whether the envelope is one of the JSON protocols.
func (e ErrorEnvelope) IsJSON() bool {
	return e == ErrorEnvelopeJSON || e == ErrorEnvelopeRESTJSON || e == ErrorEnvelopeJSON10Query
}

// Protocol returns the JSON wire format for a JSON envelope; ok is false for
// XML and for an unset envelope.
func (e ErrorEnvelope) Protocol() (p envelope.Protocol, ok bool) {
	switch e {
	case ErrorEnvelopeJSON:
		return envelope.ProtocolJSON11, true
	case ErrorEnvelopeRESTJSON:
		return envelope.ProtocolRESTJSON, true
	case ErrorEnvelopeJSON10Query:
		return envelope.ProtocolJSON10Query, true
	case ErrorEnvelopeUnset, ErrorEnvelopeXML:
		// Not a JSON envelope: ok is false below.
	}
	return envelope.ProtocolJSON11, false
}

// ErrorSpec is an error a registration defines for ingress to raise before its
// dispatcher runs. The code is sent as the wire error type unchanged.
type ErrorSpec struct {
	Code    string
	Message string
	Status  int
	// Fields are extra top-level body keys on protocols that carry them.
	Fields map[string]string
}

// Inventory classifies a service's dispatched operations. Registered minus
// Stubbed and Unsupported are implemented; Stubbed and Unsupported are
// disjoint subsets of Registered.
type Inventory struct {
	Registered  []string
	Stubbed     []string
	Unsupported []string
}

// PrincipalTypeAssumedRole is Actor.PrincipalType for an assumed-role session.
const PrincipalTypeAssumedRole = "assumed-role"

// Actor is the verified caller as ingress authenticated it. It carries only
// the facts a service needs to act for the caller, never credentials.
type Actor struct {
	AccountID     string
	CallerARN     string
	PrincipalType string
	AccessKeyID   string
	// PrincipalARN is the user ARN, the account root ARN, or for a role
	// session the ARN of the role behind it. CallerARN is the session ARN.
	PrincipalARN string
	// UserID is aws:userid.
	UserID string
	// UserName is set for user principals only, GetSessionToken sessions included.
	UserName string
	// SessionName is set for assumed-role sessions only. The caller chose it.
	SessionName string
}

// RoleName is the name of the role behind an assumed-role session. It is empty
// for any other principal and when the role is not in the caller's own account.
func (a Actor) RoleName() string {
	if a.PrincipalType != PrincipalTypeAssumedRole {
		return ""
	}
	roleAccount, roleName, err := auth.ParseRoleARN(a.PrincipalARN)
	if err != nil || roleAccount != a.AccountID {
		return ""
	}
	return roleName
}

// Caller is the actor projected for a principal gate that has to tell an
// instance role's session apart from a user and one instance from another.
type Caller struct {
	AccountID     string
	PrincipalType string
	RoleName      string
	// The RoleSessionName of an assumed-role session, the user name otherwise.
	// For IMDS instance-role credentials it is the internal EC2 instance ID.
	SessionName string
}

// Caller projects the actor for a principal gate. The role name comes from the
// role ARN, never the session name, which the caller picks at AssumeRole time
// and could name its way past the gate.
func (a Actor) Caller() Caller {
	name := a.UserName
	if a.PrincipalType == PrincipalTypeAssumedRole {
		name = a.SessionName
	}
	return Caller{
		AccountID:     a.AccountID,
		PrincipalType: a.PrincipalType,
		SessionName:   name,
		RoleName:      a.RoleName(),
	}
}

// AuthorizeFunc asks ingress for an IAM decision on the authenticated caller.
// A nil error permits the operation; otherwise the error is the AWS result.
type AuthorizeFunc func(service, action string, resources []string, keys iampolicy.ConditionKeys) error

// PolicyDenialError is the error an AuthorizeFunc wraps when the caller's identity
// policy denies the action. It reads as a bare AccessDenied; a service whose
// resource is safe to name may match it with errors.As and answer in detail.
type PolicyDenialError struct {
	Action   string
	Resource string
}

func (d *PolicyDenialError) Error() string { return awserrors.ErrorAccessDenied }

// ActorFunc resolves the verified caller on demand, so a request that never
// needs it cannot fail on it.
type ActorFunc func() (Actor, error)

// Invocation is an authenticated request handed to a service dispatcher.
// Request's body is bounded and rewindable; its context carries the trace.
type Invocation struct {
	Request   *http.Request
	AccountID string
	// Service is the service the request's SigV4 credential scope names.
	Service   string
	Region    string
	Authorize AuthorizeFunc
	Actor     ActorFunc
}

// Dispatcher parses, authorizes and runs one request. It writes the success
// response itself; a returned error is rendered in the registration's envelope.
type Dispatcher func(w http.ResponseWriter, inv Invocation) error

// ActionResolver labels a request with its AWS action for throttling, tracing
// and audit. It is advisory: "" means unknown, and dispatch stays authoritative.
type ActionResolver func(r *http.Request) string

// Registration declares one signed AWS service.
type Registration struct {
	// Service is the SigV4 credential-scope name; Aliases are further names
	// served by the same dispatcher.
	Service string
	Aliases []string
	// InventoryName keys the operation inventory; it defaults to Service.
	InventoryName string
	ResolveAction ActionResolver
	Dispatch      Dispatcher
	Errors        ErrorEnvelope
	// Throttle replaces the error returned when a request is rate limited.
	// Unset, a REST-JSON or JSON 1.0 registration gets the protocol's own
	// throttle error and any other keeps the gateway default. JSON only.
	Throttle *ErrorSpec
	// Traits are the per-service behaviours the pipeline reads by scope.
	Traits ServiceTraits
	// QueryErrorCodes maps an error code to the legacy query code sent in
	// x-amzn-query-error; a code absent from it is sent as itself. JSON 1.0
	// only.
	QueryErrorCodes map[string]string
	// InternalErrorCode is the wire code sent for an error with no registered
	// code. Unset, a REST-JSON registration sends ServiceException, a JSON 1.0
	// one InternalFailure and a JSON 1.1 one InternalError. XML always keeps
	// InternalError.
	InternalErrorCode string
	// ErrorNamespace is the Smithy shape namespace (e.g. "com.amazonaws.sqs")
	// prefixed to the __type of service-defined errors as "<namespace>#<code>".
	// Unset, __type is the bare code. JSON 1.0 only.
	ErrorNamespace string
	// ErrorNamespaces overrides ErrorNamespace for individual codes, e.g. to
	// send a framework error under "com.amazon.coral.service". JSON 1.0 only.
	ErrorNamespaces map[string]string
	// ModelErrorCodes are the error codes the service's model defines, sent as
	// the JSON 1.1 error type exactly as given, as AWS does for a code such as
	// SSM's ParameterNotFound. A code absent from it is a framework error and
	// takes the Exception suffix when it lacks one. JSON 1.1 only.
	ModelErrorCodes []string
	Inventory       Inventory
}

// UnknownService returns the client-visible code and message for a credential
// scope no registration serves. Nothing was wrong with the credentials, so it
// is an action error rather than an authentication one.
func UnknownService(service string) (code, message string) {
	return awserrors.ErrorInvalidAction, fmt.Sprintf("Service %q is not served by this gateway.", service)
}

// ErrSealed is returned by Register once Build has produced the registry.
var ErrSealed = errors.New("dispatch: registry already built")

var serviceNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Builder collects registrations during startup. It is not safe for
// concurrent use; Build returns the immutable registry the server reads.
type Builder struct {
	entries   map[string]*Entry
	scopes    map[string]ServiceTraits
	inventory map[string]Inventory
	sealed    bool
}

// NewBuilder returns an empty Builder.
func NewBuilder() *Builder {
	return &Builder{
		entries:   make(map[string]*Entry),
		scopes:    make(map[string]ServiceTraits),
		inventory: make(map[string]Inventory),
	}
}

// Register validates reg and adds it, failing on any invalid field or on a
// service, alias or inventory name another registration already claims.
func (b *Builder) Register(reg Registration) error {
	if b.sealed {
		return ErrSealed
	}
	names, err := validate(reg)
	if err != nil {
		return err
	}
	for _, n := range names {
		if other, ok := b.entries[n]; ok {
			return fmt.Errorf("dispatch: service %q is already registered by %q", n, other.service)
		}
	}
	invName := reg.InventoryName
	if invName == "" {
		invName = reg.Service
	}
	if _, ok := b.inventory[invName]; ok {
		return fmt.Errorf("dispatch: inventory %q is already registered", invName)
	}

	e := &Entry{
		service:    reg.Service,
		resolve:    reg.ResolveAction,
		handle:     reg.Dispatch,
		errors:     reg.Errors,
		throttle:   reg.Throttle,
		traits:     reg.Traits,
		queryCodes: maps.Clone(reg.QueryErrorCodes),
		internal:   reg.InternalErrorCode,
		namespace:  reg.ErrorNamespace,
		namespaces: maps.Clone(reg.ErrorNamespaces),
		modelCodes: make(map[string]bool, len(reg.ModelErrorCodes)),
	}
	for _, c := range reg.ModelErrorCodes {
		e.modelCodes[c] = true
	}
	for _, n := range names {
		b.entries[n] = e
	}
	b.inventory[invName] = sortedInventory(reg.Inventory)
	return nil
}

// DeclareScope declares the traits of a credential scope this gateway knows
// but does not serve, so a rejection for it still renders as its clients
// expect. It fails on an invalid name or a scope a registration serves.
func (b *Builder) DeclareScope(scope string, traits ServiceTraits) error {
	if b.sealed {
		return ErrSealed
	}
	if !serviceNamePattern.MatchString(scope) {
		return fmt.Errorf("dispatch: invalid scope name %q", scope)
	}
	if _, ok := b.entries[scope]; ok {
		return fmt.Errorf("dispatch: scope %q is served by a registration", scope)
	}
	if _, ok := b.scopes[scope]; ok {
		return fmt.Errorf("dispatch: scope %q is already declared", scope)
	}
	b.scopes[scope] = traits
	return nil
}

// Build seals the builder and returns the registry. Further Register calls fail.
func (b *Builder) Build() *Registry {
	b.sealed = true
	return &Registry{
		entries:   maps.Clone(b.entries),
		scopes:    maps.Clone(b.scopes),
		inventory: maps.Clone(b.inventory),
	}
}

func validate(reg Registration) ([]string, error) {
	if !serviceNamePattern.MatchString(reg.Service) {
		return nil, fmt.Errorf("dispatch: invalid service name %q", reg.Service)
	}
	names := []string{reg.Service}
	for _, a := range reg.Aliases {
		if !serviceNamePattern.MatchString(a) {
			return nil, fmt.Errorf("dispatch: %s: invalid alias %q", reg.Service, a)
		}
		if slices.Contains(names, a) {
			return nil, fmt.Errorf("dispatch: %s: alias %q repeats a name", reg.Service, a)
		}
		names = append(names, a)
	}
	if reg.InventoryName != "" && !serviceNamePattern.MatchString(reg.InventoryName) {
		return nil, fmt.Errorf("dispatch: %s: invalid inventory name %q", reg.Service, reg.InventoryName)
	}
	if reg.Dispatch == nil {
		return nil, fmt.Errorf("dispatch: %s: nil dispatcher", reg.Service)
	}
	if reg.Errors != ErrorEnvelopeXML && !reg.Errors.IsJSON() {
		return nil, fmt.Errorf("dispatch: %s: error envelope not set", reg.Service)
	}
	if err := validateErrorSpecs(reg); err != nil {
		return nil, fmt.Errorf("dispatch: %s: %w", reg.Service, err)
	}
	if err := validateInventory(reg.Inventory); err != nil {
		return nil, fmt.Errorf("dispatch: %s: %w", reg.Service, err)
	}
	return names, nil
}

func validateErrorSpecs(reg Registration) error {
	if reg.Traits.XMLThrottleCode != "" && reg.Errors != ErrorEnvelopeXML {
		return errors.New("XML throttle code needs the XML error envelope")
	}
	if t := reg.Throttle; t != nil {
		if !reg.Errors.IsJSON() {
			return errors.New("throttle error needs a JSON error envelope")
		}
		if t.Code == "" || t.Status < 400 || t.Status > 599 {
			return fmt.Errorf("throttle error needs a code and a 4xx or 5xx status, got %q and %d", t.Code, t.Status)
		}
	}
	if len(reg.QueryErrorCodes) > 0 && reg.Errors != ErrorEnvelopeJSON10Query {
		return errors.New("query error codes need the JSON 1.0 error envelope")
	}
	if reg.InternalErrorCode != "" && !reg.Errors.IsJSON() {
		return errors.New("internal error code needs a JSON error envelope")
	}
	if len(reg.ModelErrorCodes) > 0 && reg.Errors != ErrorEnvelopeJSON {
		return errors.New("model error codes need the JSON 1.1 error envelope")
	}
	if slices.Contains(reg.ModelErrorCodes, "") {
		return errors.New("model error codes must not be empty")
	}
	if (reg.ErrorNamespace != "" || len(reg.ErrorNamespaces) > 0) && reg.Errors != ErrorEnvelopeJSON10Query {
		return errors.New("error namespace needs the JSON 1.0 error envelope")
	}
	for code, legacy := range reg.QueryErrorCodes {
		if code == "" || legacy == "" {
			return errors.New("query error codes must not be empty")
		}
	}
	return nil
}

func validateInventory(inv Inventory) error {
	if len(inv.Registered) == 0 {
		return errors.New("inventory has no registered operations")
	}
	registered := make(map[string]bool, len(inv.Registered))
	for _, op := range inv.Registered {
		if op == "" || registered[op] {
			return fmt.Errorf("registered operation %q is empty or repeated", op)
		}
		registered[op] = true
	}
	stubbed := make(map[string]bool, len(inv.Stubbed))
	for _, op := range inv.Stubbed {
		if !registered[op] || stubbed[op] {
			return fmt.Errorf("stubbed operation %q is unregistered or repeated", op)
		}
		stubbed[op] = true
	}
	unsupported := make(map[string]bool, len(inv.Unsupported))
	for _, op := range inv.Unsupported {
		if !registered[op] || unsupported[op] || stubbed[op] {
			return fmt.Errorf("unsupported operation %q is unregistered, repeated or also stubbed", op)
		}
		unsupported[op] = true
	}
	return nil
}

func sortedInventory(inv Inventory) Inventory {
	return Inventory{
		Registered:  sortedClone(inv.Registered),
		Stubbed:     sortedClone(inv.Stubbed),
		Unsupported: sortedClone(inv.Unsupported),
	}
}

func sortedClone(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	c := slices.Clone(s)
	slices.Sort(c)
	return c
}

// Registry is the immutable set of signed-service registrations. It is safe
// for concurrent use because nothing mutates it after Build.
type Registry struct {
	entries   map[string]*Entry
	scopes    map[string]ServiceTraits
	inventory map[string]Inventory
}

// Lookup returns the registration serving the credential-scope service.
func (r *Registry) Lookup(service string) (*Entry, bool) {
	e, ok := r.entries[service]
	return e, ok
}

// Traits returns the traits of a scope: a registration's own, else those
// declared for a scope the gateway does not serve.
func (r *Registry) Traits(scope string) (ServiceTraits, bool) {
	if e, ok := r.entries[scope]; ok {
		return e.traits, true
	}
	t, ok := r.scopes[scope]
	return t, ok
}

// Inventory returns a fresh copy of every registration's operation inventory,
// keyed by inventory name with each list sorted.
func (r *Registry) Inventory() map[string]Inventory {
	out := make(map[string]Inventory, len(r.inventory))
	for name, inv := range r.inventory {
		out[name] = Inventory{
			Registered:  slices.Clone(inv.Registered),
			Stubbed:     slices.Clone(inv.Stubbed),
			Unsupported: slices.Clone(inv.Unsupported),
		}
	}
	return out
}

// Entry is one registration as the server reads it.
type Entry struct {
	service string
	resolve ActionResolver
	handle  Dispatcher
	errors  ErrorEnvelope

	throttle   *ErrorSpec
	traits     ServiceTraits
	queryCodes map[string]string
	internal   string
	namespace  string
	namespaces map[string]string
	modelCodes map[string]bool
}

// Traits returns the registration's declared service traits.
func (e *Entry) Traits() ServiceTraits { return e.traits }

// Service returns the registration's primary credential-scope name.
func (e *Entry) Service() string { return e.service }

// ErrorEnvelope returns the envelope the service's errors render in.
func (e *Entry) ErrorEnvelope() ErrorEnvelope { return e.errors }

// ThrottleError returns the error to send when a request to this service is
// rate limited; ok is false when the gateway default applies.
func (e *Entry) ThrottleError() (spec ErrorSpec, ok bool) {
	if e.throttle != nil {
		return cloneSpec(*e.throttle), true
	}
	switch e.errors {
	case ErrorEnvelopeRESTJSON:
		return ErrorSpec{
			Code:    "TooManyRequestsException",
			Message: "Rate Exceeded.",
			Status:  http.StatusTooManyRequests,
			Fields:  map[string]string{"Reason": "CallerRateLimitExceeded"},
		}, true
	case ErrorEnvelopeJSON10Query:
		return ErrorSpec{Code: "RequestThrottled", Message: "Rate exceeded.", Status: http.StatusBadRequest}, true
	case ErrorEnvelopeUnset, ErrorEnvelopeXML, ErrorEnvelopeJSON:
		// These envelopes define no default throttle error.
	}
	return ErrorSpec{}, false
}

func cloneSpec(s ErrorSpec) ErrorSpec {
	s.Fields = maps.Clone(s.Fields)
	return s
}

// InternalErrorCode returns the wire code for an error carrying no registered
// code; ok is false when the gateway's InternalError applies.
func (e *Entry) InternalErrorCode() (code string, ok bool) {
	if e.internal != "" {
		return e.internal, true
	}
	switch e.errors {
	case ErrorEnvelopeRESTJSON:
		return "ServiceException", true
	case ErrorEnvelopeJSON10Query:
		return "InternalFailure", true
	case ErrorEnvelopeUnset, ErrorEnvelopeXML, ErrorEnvelopeJSON:
		// These envelopes define no default internal error code.
	}
	return "", false
}

// ModelErrorCode reports whether code is one the service's model defines, sent
// as its JSON 1.1 error type unchanged.
func (e *Entry) ModelErrorCode(code string) bool { return e.modelCodes[code] }

// ErrorNamespace returns the Smithy namespace prefixed to code's error type,
// or "" when none is declared.
func (e *Entry) ErrorNamespace(code string) string {
	if ns, ok := e.namespaces[code]; ok {
		return ns
	}
	return e.namespace
}

// QueryErrorCode returns the legacy query code sent in x-amzn-query-error for
// code, which is code itself unless the registration maps it.
func (e *Entry) QueryErrorCode(code string) string {
	if q, ok := e.queryCodes[code]; ok {
		return q
	}
	return code
}

// ResolveAction returns the advisory action label for r, or "" when the
// registration has no resolver or cannot name the action.
func (e *Entry) ResolveAction(r *http.Request) string {
	if e.resolve == nil {
		return ""
	}
	return e.resolve(r)
}

// Dispatch hands an authenticated invocation to the service.
func (e *Entry) Dispatch(w http.ResponseWriter, inv Invocation) error {
	return e.handle(w, inv)
}
