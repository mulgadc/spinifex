// Package awsapi serves read-only Service Quotas calls over AWS JSON 1.1.
package awsapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/paging"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/envelope"
)

const (
	// ServiceName is the SigV4 signing name for Service Quotas.
	ServiceName  = "servicequotas"
	targetPrefix = "ServiceQuotasV20190624."
	listServices = "ListServices"
	listApplied  = "ListServiceQuotas"
	listDefaults = "ListAWSDefaultServiceQuotas"
	getApplied   = "GetServiceQuota"
	getDefault   = "GetAWSDefaultServiceQuota"
)

// Limits contains only the two regional caps that admission enforces at
// the same scope as AWS. A negative cap is unlimited. Zero is a real limit.
type Limits struct {
	VPCs       int
	ElasticIPs int
}

// Deps supplies the caller's effective limits. With no reader or a (nil, nil)
// result for an exempt account, the API reports AWS defaults as ELBv2 does.
type Deps struct {
	Limits func(context.Context, string) (*Limits, error)
}

// OperationInventory lists the read-only actions used by dispatch and AWS model coverage.
func OperationInventory() dispatch.Inventory {
	return dispatch.Inventory{Registered: []string{getDefault, getApplied, listDefaults, listApplied, listServices}}
}

// NewRegistration returns the Service Quotas AWS JSON 1.1 control-plane registration.
func NewRegistration(deps Deps) dispatch.Registration {
	return dispatch.Registration{
		Service:           ServiceName,
		ResolveAction:     resolveAction,
		Dispatch:          deps.dispatch,
		Errors:            dispatch.ErrorEnvelopeJSON,
		Inventory:         OperationInventory(),
		InternalErrorCode: awserrors.ErrorServiceException,
		Throttle:          &dispatch.ErrorSpec{Code: "TooManyRequestsException", Message: "Too many requests.", Status: http.StatusTooManyRequests},
		// Preserve the admission layer's Blocked code across JSON 1.1 rendering.
		ModelErrorCodes: []string{awserrors.ErrorBlocked},
	}
}

func resolveAction(r *http.Request) string {
	op, ok := strings.CutPrefix(r.Header.Get("X-Amz-Target"), targetPrefix)
	if !ok || strings.Contains(op, ".") {
		return ""
	}
	return op
}

type request struct {
	ServiceCode         string  `json:"ServiceCode"`
	QuotaCode           *string `json:"QuotaCode"`
	QuotaAppliedAtLevel string  `json:"QuotaAppliedAtLevel"`
	ContextID           string  `json:"ContextId"`
	MaxResults          *int    `json:"MaxResults"`
	NextToken           string  `json:"NextToken"`
}

var tokenPattern = regexp.MustCompile(`^[a-zA-Z0-9/+]*={0,2}$`)
var codePattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]+$`)

func (in request) validate(action string) error {
	if action != listServices && (len(in.ServiceCode) > 63 || !codePattern.MatchString(in.ServiceCode)) {
		return errors.New(awserrors.ErrorValidationException)
	}
	if action == getApplied || action == getDefault || (action == listApplied && in.QuotaCode != nil) {
		if in.QuotaCode == nil || len(*in.QuotaCode) > 128 || !codePattern.MatchString(*in.QuotaCode) {
			return errors.New(awserrors.ErrorValidationException)
		}
	}
	if action == listApplied {
		switch in.QuotaAppliedAtLevel {
		case "", "ALL", "ACCOUNT", "RESOURCE":
		default:
			return errors.New(awserrors.ErrorValidationException)
		}
	}
	return nil
}

// dispatch validates the identifiers needed for the quota ARN, then authorizes
// the request before reading any account limits.
func (d Deps) dispatch(w http.ResponseWriter, inv dispatch.Invocation) error {
	action := resolveAction(inv.Request)
	if !slices.Contains(OperationInventory().Registered, action) {
		return errors.New(awserrors.ErrorUnknownOperationException)
	}
	if inv.AccountID == "" || inv.Region == "" {
		return errors.New(awserrors.ErrorServiceException)
	}
	body, err := dispatch.ReadBoundedBody(inv.Request)
	if err != nil {
		return err
	}
	var in request
	if len(body) > 0 && json.Unmarshal(body, &in) != nil {
		return errors.New(awserrors.ErrorSerializationException)
	}
	if err := in.validate(action); err != nil {
		return err
	}
	// GetServiceQuota alone supports resource-level permissions.
	// https://docs.aws.amazon.com/service-authorization/latest/reference/list_servicequotas.html
	resource := "*"
	if action == getApplied {
		resource = quotaARN(inv.Region, inv.AccountID, in.ServiceCode, *in.QuotaCode)
	}
	if err := inv.Authorize(ServiceName, action, []string{resource}, nil); err != nil {
		return err
	}
	result, err := d.read(inv, action, in)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(result)
	envelope.WriteJSONBody(w, payload, err)
	return nil
}

// page distinguishes malformed tokens (ValidationException) from well-formed
// tokens issued for a different operation (InvalidPaginationTokenException).
func (in request) page(action string) (paging.Request, error) {
	limit := 100
	if in.MaxResults != nil {
		limit = *in.MaxResults
		if limit < 1 || limit > 100 {
			return paging.Request{}, errors.New(awserrors.ErrorValidationException)
		}
	}
	const maxTokenLength = 2048
	const tokenError = "1 validation error detected: Value at 'nextToken' failed to satisfy constraint: Member must "
	if len(in.NextToken) > maxTokenLength {
		return paging.Request{}, awserrors.Errorf(awserrors.ErrorValidationException,
			tokenError+"have length less than or equal to %d", maxTokenLength)
	}
	if !tokenPattern.MatchString(in.NextToken) {
		return paging.Request{}, awserrors.Errorf(awserrors.ErrorValidationException,
			tokenError+"satisfy regular expression pattern: %s", tokenPattern)
	}
	req, err := paging.NewRequest(ServiceName+":"+action, limit, in.NextToken)
	// Only the service list can span pages. Each service has one quota.
	_, knownService := defaults[req.From]
	if err != nil || (in.NextToken != "" && (action != listServices || !knownService)) {
		return paging.Request{}, errors.New(awserrors.ErrorQuotaInvalidToken)
	}
	return req, nil
}
