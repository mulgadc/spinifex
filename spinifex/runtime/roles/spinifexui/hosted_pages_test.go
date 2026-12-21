package spinifexui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testPendingARN   = "arn:aws:sts::000000000001:assumed-role/reader/new"
	testRoleIdentity = "arn:aws:sts::000000000001:assumed-role/reader"
)

func hostedMux(b *hostedBroker) *http.ServeMux {
	mux := http.NewServeMux()
	b.register(mux, http.NotFoundHandler())
	return mux
}

// pendingRequest is a same-origin continue request with a live pending session.
func pendingRequest(b *hostedBroker, sid string) *http.Request {
	b.pending["pid"] = &hostedPending{identity: testRoleIdentity, arn: testPendingARN, account: "000000000001",
		expiry: time.Now().Add(time.Minute), stsEnd: time.Now().Add(time.Hour)}
	r := sameOriginRequest(http.MethodGet, "/auth/oidc/continue", "", sid)
	r.AddCookie(&http.Cookie{Name: hostedPendingCookie, Value: "pid"})
	return r
}

// The console CSP refuses inline styles and inline scripts, so the pages must use neither.
func assertBrandedPage(t *testing.T, body string) {
	t.Helper()
	assert.Contains(t, body, `<link rel="stylesheet" href="/auth/oidc/assets/hosted.css">`)
	assert.Contains(t, body, `<img class="spx-mark" src="/auth/oidc/assets/mark.svg" alt="">`)
	assert.Contains(t, body, `<script src="/auth/oidc/hosted.js" defer></script>`)
	assert.Contains(t, body, `<meta name="color-scheme" content="dark">`)
	assert.Equal(t, 1, strings.Count(body, `role="status"`))
	assert.NotRegexp(t, `(?i)\sstyle=|<style|<script>|\son[a-z]+=`, body)
}

func TestHostedLanding_BrandedLinkAndHeaders(t *testing.T) {
	b, _, _ := testBroker(t)
	w := httptest.NewRecorder()
	hostedMux(b).ServeHTTP(w, httptest.NewRequest(http.MethodGet, testOrigin+"/auth/oidc/landing", nil))

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "no-referrer", w.Header().Get("Referrer-Policy"))
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	assertBrandedPage(t, w.Body.String())
	assert.Contains(t, w.Body.String(), `<a id="continue" class="spx-btn" href="/auth/oidc/continue">Continue</a>`)
	assert.NotContains(t, w.Body.String(), `<form`)
}

func TestHostedContinue_BrandedFormCarriesIssuedNonce(t *testing.T) {
	b, _, _ := testBroker(t)
	w := httptest.NewRecorder()
	hostedMux(b).ServeHTTP(w, pendingRequest(b, ""))

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "same-origin", w.Header().Get("Referrer-Policy"))
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	assertBrandedPage(t, w.Body.String())
	require.Len(t, b.nonces, 1)
	for nonce, n := range b.nonces {
		assert.Equal(t, "pid", n.pending)
		assert.Equal(t, testRoleIdentity, n.newIdentity)
		assert.Contains(t, w.Body.String(), `<input type="hidden" name="nonce" value="`+nonce+`">`)
	}
	assert.Contains(t, w.Body.String(), `<form id="redeem" class="spx-form" method="post" action="/auth/oidc/redeem">`)
	assert.Contains(t, w.Body.String(), `<button class="spx-btn" type="submit">Continue</button>`)
}

func TestHostedContinue_DifferentIdentityGetsNoForm(t *testing.T) {
	b, sid, _ := testBroker(t)
	r := pendingRequest(b, sid)
	b.pending["pid"].identity = "arn:aws:sts::000000000001:assumed-role/other"
	w := httptest.NewRecorder()
	hostedMux(b).ServeHTTP(w, r)

	assert.Equal(t, http.StatusConflict, w.Code)
	assert.NotContains(t, w.Body.String(), `name="nonce"`)
	assert.Empty(t, b.nonces)
}

// A new sign-in to the same role has a new session name but the same verified
// identity, so it continues over the signed-in session.
func TestHostedContinue_SameRoleNewSessionGetsForm(t *testing.T) {
	b, sid, _ := testBroker(t)
	require.NotEqual(t, testPendingARN, b.sessions[sid].arn)
	w := httptest.NewRecorder()
	hostedMux(b).ServeHTTP(w, pendingRequest(b, sid))

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Len(t, b.nonces, 1)
}

func TestHostedAssets_ServesOnlyEmbeddedFiles(t *testing.T) {
	b, _, _ := testBroker(t)
	mux := hostedMux(b)
	for name, ctype := range map[string]string{"hosted.css": "text/css; charset=utf-8", "mark.svg": "image/svg+xml", "geist.woff2": "font/woff2"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, testOrigin+"/auth/oidc/assets/"+name, nil))
		assert.Equal(t, http.StatusOK, w.Code, name)
		assert.Equal(t, ctype, w.Header().Get("Content-Type"), name)
		assert.NotZero(t, w.Body.Len(), name)
	}
	for _, path := range []string{"/auth/oidc/assets/geist-LICENSE.txt", "/auth/oidc/assets/..", "/auth/oidc/assets/%2e%2e", "/auth/oidc/assets/hosted_signin.go"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, testOrigin+path, nil))
		assert.NotEqual(t, http.StatusOK, w.Code, path)
	}
}
