//test:in-package — drives the unexported activation proxy directly.
package spinifexui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestActivationProxy_ForwardsGetAndPostWithoutCredentials(t *testing.T) {
	type seen struct{ method, path, query, auth, cookie, body string }
	var got seen
	transport := brandingBackend(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("Cookie"), string(body)}
		w.Header().Set("X-Spx-Activation", "required")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"mode":"required","state":"pending","reachable":true,"emailMasked":"o***@example.com"}`))
	})
	h := newActivationProxy("localhost:9999", transport, time.Second)

	req := httptest.NewRequest(http.MethodPost, "/activation?x=1", strings.NewReader(`{"action":"resend"}`))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIA")
	req.Header.Set("Cookie", "session=1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, seen{http.MethodPost, "/console/activation", "", "", "", `{"action":"resend"}`}, got)
	assert.Equal(t, "required", w.Header().Get("X-Spx-Activation"))

	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/activation", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, http.MethodGet, got.method)
}

func TestActivationProxy_RefusesOtherMethodsAndLargeBodies(t *testing.T) {
	transport := brandingBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		}
	})
	h := newActivationProxy("localhost:9999", transport, time.Second)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/activation", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, w.Code)

	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/activation", strings.NewReader(strings.Repeat("x", maxActivationBody+1))))
	assert.NotEqual(t, http.StatusOK, w.Code)
}

func TestActivationProxy_StalledGatewayAnswersJSON(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	transport := brandingBackend(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	h := newActivationProxy("localhost:9999", transport, 100*time.Millisecond)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/activation", nil))
	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.JSONEq(t, `{"error":"The activation state cannot be read. Try again."}`, w.Body.String())
}

func TestHandler_MountsTheActivationRoute(t *testing.T) {
	transport := brandingBackend(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.URL.Path))
	})
	h := (&Service{Config: &Config{Region: "us-west-1"}}).newHandler(nil, t.TempDir()+"/ca.pem", transport)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/activation", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "/console/activation", w.Body.String())
}

// The gateway keys its per-browser rate limit on X-Real-IP, so the proxy sets
// it from the browser connection and never forwards a client's own claim.
func TestActivationProxy_ForwardsTheBrowserAddress(t *testing.T) {
	var got string
	transport := brandingBackend(t, func(_ http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Real-IP")
	})
	h := newActivationProxy("localhost:9999", transport, time.Second)

	for _, remote := range []string{"198.51.100.7", "198.51.100.8"} {
		req := httptest.NewRequest(http.MethodPost, "/activation", strings.NewReader(`{"action":"resend"}`))
		req.RemoteAddr = remote + ":40000"
		req.Header.Set("X-Real-IP", "203.0.113.1")
		h.ServeHTTP(httptest.NewRecorder(), req)
		assert.Equal(t, remote, got)
	}
}
