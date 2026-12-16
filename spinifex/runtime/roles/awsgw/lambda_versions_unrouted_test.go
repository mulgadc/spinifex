//test:in-package — composes the gateway through its unexported test-link routes.
package awsgw

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/lambda"
	"github.com/mulgadc/bluebottle/pkg/masterkey"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	lambdaawsapi "github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// publishableMeta serves one Active function with stored code.
type publishableMeta struct{ function.Client }

func (publishableMeta) Get(_ context.Context, account, region, name string) (function.Record, uint64, error) {
	return function.Record{
		FormatVersion: function.FormatVersion, FunctionID: "f1", AccountID: account, Region: region, FunctionName: name,
		Role: "arn:aws:iam::" + account + ":role/r", Runtime: "provided.al2023", Handler: "bootstrap", Timeout: 3, MemorySize: 128,
		State: function.StateActive,
		Code:  function.Code{RevisionID: "r1", State: function.CodeStored, SHA256: "aa00000000000000000000000000000000000000000000000000000000000000", Size: 1},
	}, 1, nil
}

// countingVersions counts the version owner calls a request reaches.
type countingVersions struct{ publishes, lists atomic.Int32 }

func (c *countingVersions) PublishVersion(_ context.Context, req *function.PublishVersionRequest, accountID string) (*function.PublishVersionResponse, error) {
	c.publishes.Add(1)
	return &function.PublishVersionResponse{Created: true, Revision: 2, Version: function.Version{
		FormatVersion: function.VersionFormat, AccountID: accountID, Region: req.Region, FunctionName: req.FunctionName,
		FunctionID: req.FunctionID, Version: 1, RevisionID: "v1", LastModified: time.Now(),
		Source: function.Source{Role: "r", Runtime: "provided.al2023", Handler: "bootstrap", Timeout: 3, MemorySize: 128},
	}}, nil
}

func (c *countingVersions) ListVersions(context.Context, *function.ListVersionsRequest, string) (*function.ListVersionsResponse, error) {
	c.lists.Add(1)
	return nil, function.ErrNotFound
}

func signedLambdaAt(t *testing.T, app http.Handler, method, target string) *http.Response {
	t.Helper()
	body := []byte(`{}`)
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	req.Host = "localhost:9999"
	gwfix.SignRequestAs(t, req, body, gwfix.AccessKey, gwfix.SecretKey, lambdaawsapi.ServiceName, time.Now().UTC())
	w := httptest.NewRecorder()
	app.ServeHTTP(w, req)
	return w.Result()
}

// gatewayLambdaDeps composes the gateway's own Lambda dependencies over a
// test NATS server, with a fake function owner; nothing else is opened.
func gatewayLambdaDeps(t *testing.T) lambdaawsapi.Deps {
	t.Helper()
	_, nc := testutil.StartTestNATS(t)
	key, err := masterkey.New(make([]byte, 32))
	require.NoError(t, err)
	deps := composeLambdaDeps(lambdaWiring{NATS: nc, Node: "node-1", AEAD: key.AEAD, Mappings: lambdaMappingStore(nc)})
	deps.Meta = publishableMeta{}
	return deps
}

// The gateway's own Lambda composition has no version owner, with or without
// the test link: its registration has no PublishVersion route, a signed
// PublishVersion runs no version handler, and a list stays on the $LATEST
// path. The same requests reach a version owner added to those Deps.
func TestLambdaGateway_VersionsNeedAComposedOwner(t *testing.T) {
	const versions = "/2015-03-31/functions/f/versions"
	deps := gatewayLambdaDeps(t)
	require.Nil(t, deps.Versions, "the gateway composes a version owner")
	reg := lambdaawsapi.NewRegistration(deps)
	assert.NotContains(t, reg.Inventory.Registered, "PublishVersion")
	assert.Empty(t, reg.ResolveAction(httptest.NewRequest(http.MethodPost, versions, nil)), "the gateway registration routes PublishVersion")

	routed := lambdaTestRoutes(reg)
	deployed := defaultGateway(t, routed...)
	resp := signedLambdaAt(t, deployed, http.MethodPost, versions)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, "the deployed gateway published a version")
	if len(routed) > 0 {
		require.Equal(t, "InvalidAction", resp.Header.Get("X-Amzn-Errortype"), "the test-link gateway has no PublishVersion route")
		resp = signedLambdaAt(t, deployed, http.MethodGet, versions)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var listed lambda.ListVersionsByFunctionOutput
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&listed))
		require.Len(t, listed.Versions, 1, "the test-link gateway lists only $LATEST")
	}

	owner := &countingVersions{}
	deps.Versions = owner
	harness := defaultGateway(t, lambdaawsapi.NewRegistration(deps))
	resp = signedLambdaAt(t, harness, http.MethodPost, versions)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Equal(t, int32(1), owner.publishes.Load())
	signedLambdaAt(t, harness, http.MethodGet, versions)
	require.Equal(t, int32(1), owner.lists.Load())
}
