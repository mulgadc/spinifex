package pipeline

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	acmawsapi "github.com/mulgadc/spinifex/spinifex/domains/acm/awsapi"
	lambdaawsapi "github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/eventsource"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/reqctx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noFunctions satisfies the Lambda dispatch; a refusal before the source
// check must not read a function.
type noFunctions struct{ function.Client }

// A resume or delete of a mapping that is still Disabling reaches the signed
// caller as Lambda's HTTP 400 ResourceInUseException, and the stop intent stays.
func TestLambdaMappingInUseIsHTTP400(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	store, err := eventsource.Open(t.Context(), js)
	require.NoError(t, err)
	const uuid = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	require.NoError(t, store.Create(t.Context(), eventsource.Mapping{
		FormatVersion: eventsource.FormatVersion, UUID: uuid, AccountID: ecrTestAccount, Region: gwfix.Region,
		FunctionName: "hello", EventSourceARN: "arn:aws:sqs:" + gwfix.Region + ":" + ecrTestAccount + ":orders",
		BatchSize: 1, State: eventsource.StateDisabling,
	}))
	_, rev, err := store.Get(t.Context(), uuid)
	require.NoError(t, err)
	_, app := dispatchSeamApp(t, allowAllECRDocs(), lambdaawsapi.NewRegistration(lambdaawsapi.Deps{
		Meta:     noFunctions{},
		Mappings: func(context.Context) (lambdaawsapi.MappingStore, error) { return store, nil },
	}))

	for name, req := range map[string]struct {
		method string
		body   []byte
	}{
		"resume": {http.MethodPut, []byte(`{"Enabled":true}`)},
		"delete": {http.MethodDelete, nil},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(req.method, "/2015-03-31/event-source-mappings/"+uuid, bytes.NewReader(req.body))
			r.Host = "localhost:9999"
			gwfix.SignRequestAs(t, r, req.body, gwfix.AccessKey, gwfix.SecretKey, lambdaawsapi.ServiceName, time.Now().UTC())
			resp := doRequest(app, r)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Equal(t, "ResourceInUseException", resp.Header.Get("X-Amzn-Errortype"))
			assert.Contains(t, decodeJSONError(t, resp).Message, "because it is in use. Its state is Disabling.")
		})
	}
	m, after, err := store.Get(t.Context(), uuid)
	require.NoError(t, err)
	assert.Equal(t, eventsource.StateDisabling, m.State)
	assert.Equal(t, rev, after)
}

// The Lambda status does not move the services that share the wire code.
func TestErrorHandler_ResourceInUseKeepsOtherServiceStatus(t *testing.T) {
	t.Parallel()
	base := func() *Config {
		return withEC2Verifier(gwfix.WithDeps(&Config{DisableLogging: true}, gwfix.Deps{IAM: allowAllIAMService()}))
	}
	for svc, tc := range map[string]struct {
		gw   *Config
		want int
	}{
		"eks": {withContainers(base()), http.StatusConflict},
		"acm": {withACM(base(), acmawsapi.Deps{}), http.StatusBadRequest},
	} {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req = req.WithContext(reqctx.WithService(req.Context(), svc))
		w := httptest.NewRecorder()
		tc.gw.ErrorHandler(w, req, errors.New(awserrors.ErrorEKSResourceInUse))
		assert.Equal(t, tc.want, w.Code, svc)
	}
}
