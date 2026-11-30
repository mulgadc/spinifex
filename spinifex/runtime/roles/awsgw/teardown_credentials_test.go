package awsgw

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadTeardownCredentials(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "teardown-credentials.toml")
	require.NoError(t, os.WriteFile(path, []byte("accesskey = \"TK\"\nsecretkey = \"TSK\"\n"), 0o600))

	accessKey, secretKey, err := readTeardownCredentials(path)
	require.NoError(t, err)
	assert.Equal(t, "TK", accessKey)
	assert.Equal(t, "TSK", secretKey)

	_, _, err = readTeardownCredentials(filepath.Join(dir, "absent.toml"))
	assert.Error(t, err, "a missing file is not an empty credential")

	require.NoError(t, os.WriteFile(path, []byte("accesskey = \"TK\"\n"), 0o600))
	_, _, err = readTeardownCredentials(path)
	assert.Error(t, err, "an incomplete pair is not a credential")
}

func TestVerifyTeardownEnforcement(t *testing.T) {
	// The assertion predastore's enforcing build serves: both counts true.
	serving := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/policy-enforcement" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"service_account_policies": true, "teardown_authorized_mutations": true}`))
	}))
	defer serving.Close()

	assert.NoError(t, verifyTeardownEnforcement(context.Background(), serving.URL, nil))

	// A build that does not serve the assertion — today's — is unverified.
	assert.Error(t, verifyTeardownEnforcement(context.Background(), serving.URL+"/elsewhere", nil),
		"a 404 is not enforcement")

	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"service_account_policies": true, "teardown_authorized_mutations": false}`))
	}))
	defer refusing.Close()
	assert.Error(t, verifyTeardownEnforcement(context.Background(), refusing.URL, nil),
		"an assertion that does not tie mutations to authorized teardowns is not enforcement")

	garbled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not json`))
	}))
	defer garbled.Close()
	assert.Error(t, verifyTeardownEnforcement(context.Background(), garbled.URL, nil))
}

func TestPredastoreAdminURL(t *testing.T) {
	cfg := config.Config{}
	cfg.Predastore.Host = "127.0.0.1:8443"
	assert.Equal(t, "https://127.0.0.1:8660", predastoreAdminURL(cfg))

	cfg.Predastore.Host = "predastore.internal"
	assert.Equal(t, "https://predastore.internal:8660", predastoreAdminURL(cfg),
		"a host with no port keeps its name and takes the admin port")
}
