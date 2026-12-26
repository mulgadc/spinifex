package awsapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	"github.com/mulgadc/spinifex/spinifex/domains/servicequotas/awsapi"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	account    = "111122223333"
	region     = "ap-southeast-2"
	vpcRequest = `{"ServiceCode":"vpc","QuotaCode":"L-F678F1CE"}`
)

func invoke(t *testing.T, deps awsapi.Deps, action, body string, authorize dispatch.AuthorizeFunc) (string, error) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
	r.Header.Set("X-Amz-Target", "ServiceQuotasV20190624."+action)
	w := httptest.NewRecorder()
	if authorize == nil {
		authorize = func(string, string, []string, iampolicy.ConditionKeys) error { return nil }
	}
	err := awsapi.NewRegistration(deps).Dispatch(w, dispatch.Invocation{
		Request: r, AccountID: account, Region: region, Authorize: authorize,
	})
	return w.Body.String(), err
}

func TestQuotaAuthorizationPrecedesRead(t *testing.T) {
	t.Parallel()
	deps := awsapi.Deps{Limits: func(context.Context, string) (*awsapi.Limits, error) {
		t.Fatal("read limits after denial")
		return nil, nil
	}}
	denied := errors.New(awserrors.ErrorAccessDenied)
	for _, tc := range []struct{ action, body, resource string }{
		{"GetServiceQuota", vpcRequest, "arn:aws:servicequotas:ap-southeast-2:111122223333:vpc/L-F678F1CE"},
		{"GetAWSDefaultServiceQuota", vpcRequest, "*"},
		{"ListServices", "{}", "*"},
		{"ListServiceQuotas", `{"ServiceCode":"ec2"}`, "*"},
		{"ListAWSDefaultServiceQuotas", `{"ServiceCode":"vpc"}`, "*"},
	} {
		body, err := invoke(t, deps, tc.action, tc.body, func(service, action string, resources []string, _ iampolicy.ConditionKeys) error {
			assert.Equal(t, "servicequotas", service)
			assert.Equal(t, tc.action, action)
			assert.Equal(t, []string{tc.resource}, resources)
			return denied
		})
		require.ErrorIs(t, err, denied)
		require.Empty(t, body)
	}
}

func TestInvalidRequests(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ action, body, code string }{
		{"ListServiceQuotas", `{"ServiceCode":"vpc","QuotaCode":""}`, "ValidationException"},
		{"GetServiceQuota", `{"ServiceCode":"vpc"}`, "ValidationException"},
		{"GetServiceQuota", `{"ServiceCode":"vpc","QuotaCode":"L-F678F1CE","ContextId":"resource"}`, "IllegalArgumentException"},
		{"ListServices", `{"MaxResults":0}`, "ValidationException"},
		{"ListServices", `{"MaxResults":101}`, "ValidationException"},
		{"ListServices", `{"NextToken":"invalid"}`, "InvalidPaginationTokenException"},
		{"ListServices", `{"NextToken":"!"}`, "ValidationException"},
		{"ListServices", "{", "SerializationException"},
		{"RequestServiceQuotaIncrease", "{}", "UnknownOperationException"},
	} {
		body, err := invoke(t, awsapi.Deps{}, tc.action, tc.body, nil)
		code, ok := awserrors.ResolveErrorCode(err)
		require.True(t, ok, "%s: %v", tc.body, err)
		require.Equal(t, tc.code, code, tc.body)
		require.Empty(t, body)
	}
}
