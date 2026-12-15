package awsapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
)

// A function that activation failed reports the failure as its last update,
// with the stored reason; Pending and Active functions still report success.
func TestFunctionResponses_RenderTheActivationOutcome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		readiness  error
		state      string
		lastUpdate string
		reasonCode string
		reason     string
	}{
		{"pending", errors.New("The function is waiting."), function.StatePending, lambda.LastUpdateStatusSuccessful, "", ""},
		{"active", nil, function.StateActive, lambda.LastUpdateStatusSuccessful, "", ""},
		{"role lost", &function.ActivationFailedError{
			ReasonCode: function.ReasonCodeInsufficientRolePermissions,
			Reason:     function.ReasonRoleCannotBeAssumed,
		}, function.StateFailed, lambda.LastUpdateStatusFailed,
			function.ReasonCodeInsufficientRolePermissions, function.ReasonRoleCannotBeAssumed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			_, err := e.do(http.MethodPost, "/2015-03-31/functions", createBody("hello", nil))
			require.NoError(t, err)
			e.meta.svc.SetReadiness(func(context.Context, function.Record) error { return tc.readiness })
			require.NoError(t, e.meta.svc.ActivatePending(t.Context()))

			rec, err := e.do(http.MethodGet, "/2015-03-31/functions/hello/configuration", nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var cfg lambda.FunctionConfiguration
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cfg))

			rec, err = e.do(http.MethodGet, "/2015-03-31/functions/hello", nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var full lambda.GetFunctionOutput
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &full))
			require.NotNil(t, full.Configuration)

			for view, got := range map[string]*lambda.FunctionConfiguration{"configuration": &cfg, "function": full.Configuration} {
				assert.Equal(t, tc.state, *got.State, view)
				assert.Equal(t, tc.lastUpdate, *got.LastUpdateStatus, view)
				if tc.reasonCode == "" {
					assert.Nil(t, got.LastUpdateStatusReason, view)
					assert.Nil(t, got.LastUpdateStatusReasonCode, view)
					continue
				}
				assert.Equal(t, tc.reasonCode, *got.LastUpdateStatusReasonCode, view)
				assert.Equal(t, tc.reason, *got.LastUpdateStatusReason, view)
				assert.Equal(t, tc.reasonCode, *got.StateReasonCode, view)
				assert.Equal(t, tc.reason, *got.StateReason, view)
			}
		})
	}
}
