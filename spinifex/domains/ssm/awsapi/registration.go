// Package awsapi is the public SSM Parameter Store adapter: AWS JSON 1.1,
// served under the ssm signing service. It parses and validates each request,
// authorizes it on the parameter ARN, then runs the parameter store.
package awsapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mulgadc/bluebottle/pkg/sigv4"
	"github.com/mulgadc/spinifex/spinifex/domains/ssm"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/arn"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/audit"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/envelope"
)

// ServiceName is the SigV4 credential-scope service SSM clients sign for.
const ServiceName = "ssm"

// TargetPrefix is the X-Amz-Target prefix of every SSM JSON 1.1 operation.
//
// See https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_PutParameter.html.
const TargetPrefix = "AmazonSSM."

// Operation names the registration dispatches.
const (
	OpPutParameter     = "PutParameter"
	OpGetParameter     = "GetParameter"
	OpGetParameters    = "GetParameters"
	OpDeleteParameter  = "DeleteParameter"
	OpDeleteParameters = "DeleteParameters"

	OpGetParametersByPath = "GetParametersByPath"
	OpGetParameterHistory = "GetParameterHistory"
	OpDescribeParameters  = "DescribeParameters"

	OpLabelParameterVersion   = "LabelParameterVersion"
	OpUnlabelParameterVersion = "UnlabelParameterVersion"

	OpAddTagsToResource      = "AddTagsToResource"
	OpRemoveTagsFromResource = "RemoveTagsFromResource"
	OpListTagsForResource    = "ListTagsForResource"
)

// Parameters is the parameter store capability the actions run against.
type Parameters interface {
	Put(ctx context.Context, req ssm.PutRequest) (ssm.Parameter, error)
	Get(ctx context.Context, account, region, name string, sel ssm.Selector) (ssm.Parameter, error)
	Decrypt(account, region string, p ssm.Parameter) (ssm.Parameter, error)
	Delete(ctx context.Context, account, region, name string) error
	History(ctx context.Context, account, region, name string, from int64, limit int) ([]ssm.Parameter, int64, error)
	List(ctx context.Context, account, region string) ([]ssm.Parameter, error)
	ListPath(ctx context.Context, account, region, path string, recursive bool) ([]ssm.Parameter, error)
	Label(ctx context.Context, account, region, name string, version int64, labels []string) (int64, error)
	Unlabel(ctx context.Context, account, region, name string, version int64, labels []string) (removed, invalid []string, err error)
	ListTags(ctx context.Context, account, region, name string) (map[string]string, error)
	AddTags(ctx context.Context, account, region, name string, tags []ssm.Tag) error
	RemoveTags(ctx context.Context, account, region, name string, keys []string) error
}

var _ Parameters = (*ssm.Store)(nil)

// Deps are the capabilities the adapter dispatches to. A nil Parameters
// answers every valid, authorized request with InternalServerError.
type Deps struct {
	Parameters Parameters
}

type handler func(d Deps, w http.ResponseWriter, inv dispatch.Invocation, body []byte) error

var operations = map[string]handler{
	OpPutParameter:     putParameter,
	OpGetParameter:     getParameter,
	OpGetParameters:    getParameters,
	OpDeleteParameter:  deleteParameter,
	OpDeleteParameters: deleteParameters,

	OpGetParametersByPath: getParametersByPath,
	OpGetParameterHistory: getParameterHistory,
	OpDescribeParameters:  describeParameters,

	OpLabelParameterVersion:   labelParameterVersion,
	OpUnlabelParameterVersion: unlabelParameterVersion,

	OpAddTagsToResource:      addTagsToResource,
	OpRemoveTagsFromResource: removeTagsFromResource,
	OpListTagsForResource:    listTagsForResource,
}

// OperationNames lists every operation the registration dispatches, sorted.
func OperationNames() []string {
	return slices.Sorted(maps.Keys(operations))
}

// OperationInventory classifies the operations for the AWS model coverage.
func OperationInventory() dispatch.Inventory {
	return dispatch.Inventory{Registered: OperationNames()}
}

// modelErrorCodes are the codes the SSM model defines, sent unchanged as the
// error type rather than given the Exception suffix framework errors take.
var modelErrorCodes = []string{
	awserrors.ErrorSSMParameterNotFound,
	awserrors.ErrorSSMParameterAlreadyExists,
	awserrors.ErrorSSMParameterVersionNotFound,
	awserrors.ErrorSSMParameterMaxVersionLimitExceeded,
	awserrors.ErrorSSMParameterVersionLabelLimitExceeded,
	awserrors.ErrorSSMParameterPatternMismatchException,
	awserrors.ErrorSSMHierarchyLevelLimitExceeded,
	awserrors.ErrorSSMHierarchyTypeMismatch,
	awserrors.ErrorSSMInvalidAllowedPatternException,
	awserrors.ErrorSSMTooManyUpdates,
	awserrors.ErrorSSMInternalServerError,
	awserrors.ErrorSSMTooManyTagsError,
	awserrors.ErrorSSMInvalidResourceID,
	awserrors.ErrorSSMInvalidKeyID,
	awserrors.ErrorSSMInvalidNextToken,
	awserrors.ErrorSSMInvalidFilterKey,
	awserrors.ErrorSSMInvalidFilterOption,
	awserrors.ErrorSSMInvalidFilterValue,
	awserrors.ErrorSSMInvalidPolicyTypeException,
}

// NewRegistration returns the public SSM JSON 1.1 registration.
func NewRegistration(deps Deps) dispatch.Registration {
	return dispatch.Registration{
		Service:           ServiceName,
		ResolveAction:     resolveAction,
		Dispatch:          deps.dispatch,
		Errors:            dispatch.ErrorEnvelopeJSON,
		InternalErrorCode: awserrors.ErrorSSMInternalServerError,
		ModelErrorCodes:   modelErrorCodes,
		Inventory:         OperationInventory(),
	}
}

// resolveAction accepts only "AmazonSSM.<Operation>".
func resolveAction(r *http.Request) string {
	op, ok := strings.CutPrefix(r.Header.Get("X-Amz-Target"), TargetPrefix)
	if !ok || strings.Contains(op, ".") {
		return ""
	}
	return op
}

func (d Deps) dispatch(w http.ResponseWriter, inv dispatch.Invocation) error {
	r := inv.Request
	h, ok := operations[resolveAction(r)]
	if !ok {
		return errors.New(awserrors.ErrorUnknownOperationException)
	}
	if inv.AccountID == "" || inv.Region == "" {
		slog.ErrorContext(r.Context(), "SSM dispatch: no account or region in the invocation")
		return errors.New(awserrors.ErrorSSMInternalServerError)
	}
	if d.Parameters == nil {
		return errors.New(awserrors.ErrorSSMInternalServerError)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, sigv4.MaxPayloadLen+1))
	if err != nil {
		return errors.New(awserrors.ErrorSerializationException)
	}
	if int64(len(body)) > sigv4.MaxPayloadLen {
		return errors.New(awserrors.ErrorRequestEntityTooLarge)
	}
	return h(d, w, inv, body)
}

// decode reads exactly one JSON object into v: null, any other value, or
// anything but whitespace after the object is a SerializationException.
// Unknown members are ignored, provisionally until compared against AWS.
func decode(body []byte, v any) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	if trimmed[0] != '{' {
		return errors.New(awserrors.ErrorSerializationException)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(v); err != nil {
		return errors.New(awserrors.ErrorSerializationException)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New(awserrors.ErrorSerializationException)
	}
	return nil
}

// authorize reports a denial as AccessDeniedException, bare provisionally
// until the message AWS sends is characterised.
func authorize(inv dispatch.Invocation, action, resource string) error {
	return authorizeAll(inv, action, []string{resource})
}

// authorizeAll authorizes action on every resource at once, refusing the
// whole request if any is denied, provisionally until characterised against
// AWS.
func authorizeAll(inv dispatch.Invocation, action string, resources []string) error {
	err := inv.Authorize(ServiceName, action, resources, nil)
	if err == nil {
		return nil
	}
	if code, ok := awserrors.ResolveErrorCode(err); ok && code == awserrors.ErrorAccessDenied {
		return errors.New(awserrors.ErrorAccessDeniedException)
	}
	return err
}

// decrypt opens a SecureString and names it, its version and the caller in the
// audit record, which never holds the value. Any other type is returned as it is.
func (d Deps) decrypt(inv dispatch.Invocation, p ssm.Parameter) (ssm.Parameter, error) {
	out, err := d.Parameters.Decrypt(inv.AccountID, inv.Region, p)
	if err != nil {
		return ssm.Parameter{}, storeError(err)
	}
	if p.Type == ssm.TypeSecureString {
		actor, err := inv.Actor()
		if err != nil {
			return ssm.Parameter{}, errors.New(awserrors.ErrorSSMInternalServerError)
		}
		audit.From(inv.Request.Context()).AddSecretARN(actor.CallerARN, parameterARN(inv, p.Name)+":"+strconv.FormatInt(p.Version, 10))
	}
	return out, nil
}

func parameterARN(inv dispatch.Invocation, name string) string {
	return arn.FormatSSMParameter(inv.Region, inv.AccountID, name)
}

// storeError maps a parameter store or name error to its SSM wire code. The
// messages sent with the codes AWS documents without one are provisional
// until characterised against AWS, except where a constant records the run.
func storeError(err error) error {
	if ve, ok := errors.AsType[*ssm.ValidationError](err); ok {
		return validation(ve.Error())
	}
	if ne, ok := errors.AsType[*ssm.NameError](err); ok {
		switch {
		case !ne.Denied:
			return validation(ne.Message)
		case ne.Message == "":
			return errors.New(awserrors.ErrorAccessDeniedException)
		}
		return awserrors.Errorf(awserrors.ErrorAccessDeniedException, "%s", ne.Message)
	}
	if pe, ok := errors.AsType[*ssm.PatternMismatchError](err); ok {
		return awserrors.Errorf(awserrors.ErrorSSMParameterPatternMismatchException, "%s", pe.Error())
	}
	switch {
	case errors.Is(err, ssm.ErrParameterNotFound):
		return errors.New(awserrors.ErrorSSMParameterNotFound)
	case errors.Is(err, ssm.ErrParameterAlreadyExists):
		return errors.New(awserrors.ErrorSSMParameterAlreadyExists)
	case errors.Is(err, ssm.ErrParameterVersionNotFound):
		return errors.New(awserrors.ErrorSSMParameterVersionNotFound)
	case errors.Is(err, ssm.ErrParameterMaxVersionLimitExceeded):
		return errors.New(awserrors.ErrorSSMParameterMaxVersionLimitExceeded)
	case errors.Is(err, ssm.ErrParameterVersionLabelLimitExceeded):
		return errors.New(awserrors.ErrorSSMParameterVersionLabelLimitExceeded)
	case errors.Is(err, ssm.ErrHierarchyTypeMismatch):
		return errors.New(awserrors.ErrorSSMHierarchyTypeMismatch)
	case errors.Is(err, ssm.ErrInvalidAllowedPattern):
		return errors.New(awserrors.ErrorSSMInvalidAllowedPatternException)
	case errors.Is(err, ssm.ErrTooManyTags):
		return validation(ssm.TooManyTagsOnPutMessage)
	case errors.Is(err, ssm.ErrSystemTag):
		return validation("Caller is an end user and not allowed to mutate system tags")
	case errors.Is(err, ssm.ErrSecureValueTooLong):
		return validation(valueTooLongMessage)
	case errors.Is(err, ssm.ErrTagsWithOverwrite):
		return validation(ssm.TagsWithOverwriteMessage)
	case errors.Is(err, ssm.ErrKeyIDWithoutSecureString):
		return validation(ssm.KeyIDWithoutSecureStringMessage)
	case errors.Is(err, ssm.ErrParameterTypeRequired):
		return validation(ssm.TypeRequiredMessage)
	case errors.Is(err, ssm.ErrNameHasSpaces), errors.Is(err, ssm.ErrInvalidName):
		return validation(ssm.InvalidNameMessage)
	case errors.Is(err, ssm.ErrNameNotFullyQualified):
		return validation(ssm.NotFullyQualifiedMessage)
	case errors.Is(err, ssm.ErrHierarchyLevelLimitExceeded):
		return errors.New(awserrors.ErrorSSMHierarchyLevelLimitExceeded)
	case errors.Is(err, ssm.ErrTooManyUpdates):
		return errors.New(awserrors.ErrorSSMTooManyUpdates)
	}
	return errors.New(awserrors.ErrorSSMInternalServerError)
}

func validation(message string) error {
	return awserrors.Errorf(awserrors.ErrorValidationException, "%s", message)
}

// lengthViolations appends the violations of a string member's length
// constraint, counted in characters.
func lengthViolations(vs []ssm.Violation, value, location string, minLen, maxLen int) []ssm.Violation {
	switch n := utf8.RuneCountInString(value); {
	case n < minLen:
		return append(vs, ssm.Violation{Value: value, Location: location, Constraint: "have length greater than or equal to " + strconv.Itoa(minLen)})
	case n > maxLen:
		return append(vs, ssm.Violation{Value: value, Location: location, Constraint: "have length less than or equal to " + strconv.Itoa(maxLen)})
	}
	return vs
}

// enumViolations appends a violation when value, if given, is not one of
// allowed, listed as AWS lists the set; see putParameterInput.check.
func enumViolations(vs []ssm.Violation, value, location string, allowed ...string) []ssm.Violation {
	if value == "" || slices.Contains(allowed, value) {
		return vs
	}
	return append(vs, ssm.Violation{Value: value, Location: location, Constraint: "satisfy enum value set: [" + strings.Join(allowed, ", ") + "]"})
}

// namesViolations appends the violations of a Names list of one to ten
// parameter names.
func namesViolations(vs []ssm.Violation, names []string, present bool) []ssm.Violation {
	if !present {
		return append(vs, nullViolation("names"))
	}
	if len(names) < 1 || len(names) > 10 {
		limit := "less than or equal to 10"
		if len(names) < 1 {
			limit = "greater than or equal to 1"
		}
		vs = append(vs, ssm.Violation{Value: "[" + strings.Join(names, ", ") + "]", Location: "names", Constraint: "have length " + limit})
	}
	for _, n := range names {
		if c := utf8.RuneCountInString(n); c < 1 || c > 2048 {
			return append(vs, ssm.Violation{Location: "names", OmitValue: true,
				Constraint: "satisfy constraint: [Member must have length less than or equal to 2048, Member must have length greater than or equal to 1]"})
		}
	}
	return vs
}

func nullViolation(location string) ssm.Violation {
	return ssm.Violation{Location: location, Constraint: "not be null", Null: true}
}

func validationErr(vs []ssm.Violation) error {
	if len(vs) == 0 {
		return nil
	}
	return validation((&ssm.ValidationError{Violations: vs}).Error())
}

func writeJSON(w http.ResponseWriter, v any) error {
	out, err := json.Marshal(v)
	if err != nil {
		return errors.New(awserrors.ErrorSSMInternalServerError)
	}
	w.Header().Set("Content-Type", envelope.JSONContentType)
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(out); err != nil {
		slog.Error("SSM: failed to write response", "err", err)
	}
	return nil
}
