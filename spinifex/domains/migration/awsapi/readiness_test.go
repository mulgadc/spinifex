package awsapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dispatchWith runs one CreateConnection with the readiness given, nil included.
func dispatchWith(t *testing.T, f *fakeConnections, ready func(context.Context, string) error) (*httptest.ResponseRecorder, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"Name":"aws-account"}`))
	r.Header.Set("X-Amz-Target", "SpinifexMigration.CreateConnection")
	w := httptest.NewRecorder()
	err := awsapi.NewRegistration(awsapi.Deps{Connections: f, Ready: ready}).Dispatch(w, dispatch.Invocation{
		Request: r, AccountID: "000000000001", Service: awsapi.ServiceName, Region: "ap-southeast-2",
		Authorize: func(string, string, []string, iampolicy.ConditionKeys) error { return nil },
	})
	return w, err
}

// A gateway with no readiness check, or a cluster that is not ready, refuses
// before the handler runs, so nothing is written.
func TestDispatchRefusesWorkUnlessTheClusterIsReady(t *testing.T) {
	notReady := func(context.Context, string) error {
		return awserrors.WithRetryAfter(awserrors.Errorf(awserrors.ErrorServiceUnavailable, "not ready"), 0)
	}
	for name, ready := range map[string]func(context.Context, string) error{"no readiness check": nil, "not ready": notReady} {
		t.Run(name, func(t *testing.T) {
			f := &fakeConnections{}
			w, err := dispatchWith(t, f, ready)
			require.Error(t, err)
			code, _ := awserrors.ResolveErrorCode(err)
			assert.Equal(t, awserrors.ErrorServiceUnavailable, code)
			assert.Empty(t, f.account, "the handler must not run")
			assert.Zero(t, w.Body.Len())
		})
	}

	f := &fakeConnections{}
	_, err := dispatchWith(t, f, readyNow)
	require.NoError(t, err)
	assert.Equal(t, "000000000001", f.account)
}

// Readiness is asked on every request, so a cluster that stops being ready
// refuses the next request.
func TestDispatchAsksReadinessOnEveryRequest(t *testing.T) {
	ready, calls := true, 0
	check := func(context.Context, string) error {
		calls++
		if ready {
			return nil
		}
		return awserrors.Errorf(awserrors.ErrorServiceUnavailable, "not ready")
	}
	_, err := dispatchWith(t, &fakeConnections{}, check)
	require.NoError(t, err)
	ready = false
	f := &fakeConnections{}
	_, err = dispatchWith(t, f, check)
	require.Error(t, err)
	assert.Empty(t, f.account)
	assert.Equal(t, 2, calls)
}

// A gateway without the job service refuses each job action before its
// handler runs, so no handler reads the missing service.
func TestJobActionsWithoutTheJobServiceAreRefused(t *testing.T) {
	for action, body := range map[string]string{
		"StartMigration": `{"AssessmentId":"asmt-1"}`,
		"RetryMigration": `{"MigrationId":"mig-1"}`,
	} {
		t.Run(action, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			r.Header.Set("X-Amz-Target", "SpinifexMigration."+action)
			err := awsapi.NewRegistration(awsapi.Deps{Connections: &fakeConnections{}, Ready: readyNow}).Dispatch(httptest.NewRecorder(), dispatch.Invocation{
				Request: r, AccountID: "000000000001", Service: awsapi.ServiceName, Region: "ap-southeast-2",
				Authorize: func(string, string, []string, iampolicy.ConditionKeys) error { return nil },
				Actor:     func() (dispatch.Actor, error) { return dispatch.Actor{PrincipalType: "user", UserName: "u"}, nil },
			})
			code, _ := awserrors.ResolveErrorCode(err)
			assert.Equal(t, awserrors.ErrorServiceUnavailable, code)
		})
	}
}
