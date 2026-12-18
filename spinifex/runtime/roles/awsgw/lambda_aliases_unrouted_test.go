//test:in-package — composes the gateway through its unexported test-link routes.
package awsgw

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit/gwfix"
	lambdaawsapi "github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingAliases counts the alias owner calls a request reaches.
type countingAliases struct{ calls atomic.Int32 }

func (c *countingAliases) CreateAlias(_ context.Context, req *function.CreateAliasRequest, _ string) (*function.Alias, error) {
	c.calls.Add(1)
	return &function.Alias{Name: req.Name, Target: req.FunctionVersion, RevisionID: "00000000-0000-4000-8000-000000000000"}, nil
}

func (c *countingAliases) GetAlias(context.Context, *function.GetAliasRequest, string) (*function.Alias, error) {
	c.calls.Add(1)
	return nil, function.ErrNotFound
}

func (c *countingAliases) UpdateAlias(context.Context, *function.UpdateAliasRequest, string) (*function.Alias, error) {
	c.calls.Add(1)
	return nil, function.ErrNotFound
}

func (c *countingAliases) DeleteAlias(context.Context, *function.DeleteAliasRequest, string) error {
	c.calls.Add(1)
	return nil
}

func (c *countingAliases) ListAliases(context.Context, *function.ListAliasesRequest, string) (*function.ListAliasesResponse, error) {
	c.calls.Add(1)
	return &function.ListAliasesResponse{Aliases: []function.Alias{}}, nil
}

func signedLambdaBody(t *testing.T, app http.Handler, method, target string, body []byte) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	req.Host = "localhost:9999"
	gwfix.SignRequestAs(t, req, body, gwfix.AccessKey, gwfix.SecretKey, lambdaawsapi.ServiceName, time.Now().UTC())
	w := httptest.NewRecorder()
	app.ServeHTTP(w, req)
	return w.Result()
}

// The gateway's own Lambda composition has no alias owner, with or without
// the test link: no alias action is registered or resolved, and a signed
// alias request runs no alias handler. The same requests reach an alias
// owner added to those Deps.
func TestLambdaGateway_AliasesNeedAComposedOwner(t *testing.T) {
	const aliases = "/2015-03-31/functions/f/aliases"
	createBody := []byte(`{"Name":"live","FunctionVersion":"1"}`)
	requests := []struct {
		action, method, target string
		body                   []byte
	}{
		{"CreateAlias", http.MethodPost, aliases, createBody},
		{"GetAlias", http.MethodGet, aliases + "/live", nil},
		{"UpdateAlias", http.MethodPut, aliases + "/live", []byte(`{}`)},
		{"DeleteAlias", http.MethodDelete, aliases + "/live", nil},
		{"ListAliases", http.MethodGet, aliases, nil},
	}

	deps := gatewayLambdaDeps(t)
	require.Nil(t, deps.Aliases, "the gateway composes an alias owner")
	reg := lambdaawsapi.NewRegistration(deps)
	for _, r := range requests {
		assert.NotContains(t, reg.Inventory.Registered, r.action)
		assert.Empty(t, reg.ResolveAction(httptest.NewRequest(r.method, r.target, nil)), "the gateway registration routes %s", r.action)
	}

	routed := lambdaTestRoutes(reg)
	deployed := defaultGateway(t, routed...)
	for _, r := range requests {
		resp := signedLambdaBody(t, deployed, r.method, r.target, r.body)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, "the deployed gateway served %s", r.action)
		if len(routed) > 0 {
			require.Equal(t, "InvalidAction", resp.Header.Get("X-Amzn-Errortype"), "the test-link gateway routes %s", r.action)
		}
	}

	owner := &countingAliases{}
	deps.Aliases = owner
	harness := defaultGateway(t, lambdaawsapi.NewRegistration(deps))
	resp := signedLambdaBody(t, harness, http.MethodPost, aliases, createBody)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Equal(t, int32(1), owner.calls.Load())
	resp = signedLambdaBody(t, harness, http.MethodGet, aliases, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, int32(2), owner.calls.Load())
}
