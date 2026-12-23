package activation_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit/activationstub"
	"github.com/mulgadc/spinifex/spinifex/operator/activation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testClient(base string) *activation.Client {
	return &activation.Client{
		BaseURL:  base,
		HTTP:     &http.Client{Timeout: 200 * time.Millisecond},
		Attempts: 3,
		Backoff:  time.Millisecond,
	}
}

// countingServer answers every request with status and counts them.
func countingServer(t *testing.T, status int, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func TestClient_TimeoutRetriesThenUnreachable(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		n.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })

	_, err := testClient(srv.URL).State(t.Context(), testClusterID)
	require.ErrorIs(t, err, activation.ErrUnreachable)
	assert.Equal(t, int32(3), n.Load(), "a timeout is tried three times")
}

func TestClient_ServerErrorRetries(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"state":"activated"}`))
	}))
	t.Cleanup(srv.Close)

	state, err := testClient(srv.URL).State(t.Context(), testClusterID)
	require.NoError(t, err)
	assert.Equal(t, "activated", state)
	assert.Equal(t, int32(3), n.Load())
}

func TestClient_NotFoundIsUnreachableWithoutRetry(t *testing.T) {
	t.Parallel()
	srv, n := countingServer(t, http.StatusNotFound, "")
	_, err := testClient(srv.URL).State(t.Context(), testClusterID)
	require.ErrorIs(t, err, activation.ErrUnreachable)
	assert.Equal(t, int32(1), n.Load())
}

func TestClient_RateLimitAndRejection(t *testing.T) {
	t.Parallel()
	limited, _ := countingServer(t, http.StatusTooManyRequests, "")
	require.ErrorIs(t, testClient(limited.URL).Start(t.Context(), testClusterID, "a@b.co", "v1.0.0"), activation.ErrRateLimited)

	rejected, n := countingServer(t, http.StatusBadRequest, `{"error":"That code is not correct or has expired."}`)
	_, err := testClient(rejected.URL).Code(t.Context(), testClusterID, "000000")
	var re *activation.RejectedError
	require.ErrorAs(t, err, &re)
	assert.Equal(t, "That code is not correct or has expired.", re.Message)
	assert.Equal(t, int32(1), n.Load(), "a refusal is not retried")

	bare, _ := countingServer(t, http.StatusConflict, "")
	_, err = testClient(bare.URL).Code(t.Context(), testClusterID, "000000")
	require.ErrorAs(t, err, &re)
	assert.Equal(t, http.StatusText(http.StatusConflict), re.Message)
}

func TestClient_ConnectionRefusedIsUnreachable(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	_, err := testClient(base).Status(t.Context(), testClusterID, "v1.0.0")
	require.ErrorIs(t, err, activation.ErrUnreachable)
}

func TestClient_ContractAgainstStub(t *testing.T) {
	t.Parallel()
	stub := activationstub.New(t)
	stub.Latest, stub.ChangelogURL = "v1.4.0", "https://mulgadc.com/changelog?ref=abcd1234"
	c := testClient(stub.URL)

	require.NoError(t, c.Start(t.Context(), testClusterID, "ops@example.com", "v1.3.0"))
	state, err := c.State(t.Context(), testClusterID)
	require.NoError(t, err)
	assert.Equal(t, "pending", state)

	got, err := c.Code(t.Context(), testClusterID, activationstub.Code)
	require.NoError(t, err)
	assert.Equal(t, activation.StateActivated, got)

	rel, err := c.Status(t.Context(), testClusterID, "v1.3.0")
	require.NoError(t, err)
	assert.Equal(t, activation.LatestRelease{Latest: "v1.4.0", ChangelogURL: "https://mulgadc.com/changelog?ref=abcd1234"}, rel)
}

func TestNewClient_ReadsEnvironment(t *testing.T) {
	t.Setenv(activation.EnvBaseURL, "http://127.0.0.1:9/api/activation/")
	assert.Equal(t, "http://127.0.0.1:9/api/activation", activation.NewClient().BaseURL)
	t.Setenv(activation.EnvBaseURL, "")
	c := activation.NewClient()
	assert.Equal(t, activation.DefaultBaseURL, c.BaseURL)
	assert.Equal(t, 3*time.Second, c.HTTP.Timeout)
	assert.Equal(t, 3, c.Attempts)
}

func TestClient_ErrorsHideClusterID(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); slow.Close() })
	refused := httptest.NewServer(http.NotFoundHandler())
	refusedURL := refused.URL
	refused.Close()
	failing, _ := countingServer(t, http.StatusBadGateway, "")

	for name, base := range map[string]string{"timeout": slow.URL, "refused": refusedURL, "5xx": failing.URL} {
		c := testClient(base)
		_, err := c.State(t.Context(), testClusterID)
		require.ErrorIs(t, err, activation.ErrUnreachable, name)
		assert.NotContains(t, err.Error(), testClusterID, name)
		assert.Contains(t, err.Error(), "GET /state", "%s: the endpoint is kept for diagnosis", name)
		_, err = c.Status(t.Context(), testClusterID, "v1.0.0")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), testClusterID, name)
	}
}

func TestClient_RefusesRedirects(t *testing.T) {
	t.Parallel()
	target, hits := countingServer(t, http.StatusOK, `{"state":"activated"}`)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(redirect.Close)

	c := testClient(redirect.URL)
	_, err := c.State(t.Context(), testClusterID)
	require.ErrorIs(t, err, activation.ErrUnreachable)
	assert.NotContains(t, err.Error(), testClusterID)
	require.Error(t, c.Start(t.Context(), testClusterID, "ops@example.com", "v1.0.0"))
	assert.Zero(t, hits.Load(), "the redirect target gets no request")
}
