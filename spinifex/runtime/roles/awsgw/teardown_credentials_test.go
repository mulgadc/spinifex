package awsgw

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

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

// TestTeardownStoreSource_ResolvesOnTheTeardownPath pins the lazy
// resolution: the reaper's credential is selected at teardown time, with the
// enforcement assertion re-checked and retried — a probe that fails and then
// lands resolves, and a probe that never lands fails the teardown with the
// cause instead of falling back to the unscoped system credential.
func TestTeardownStoreSource_ResolvesOnTheTeardownPath(t *testing.T) {
	dir := t.TempDir()
	credFile := filepath.Join(dir, "teardown-credentials.toml")
	require.NoError(t, os.WriteFile(credFile, []byte("accesskey = \"TK\"\nsecretkey = \"TSK\"\n"), 0o600))

	oldAttempts, oldRetry := teardownEnforcementAttempts, teardownEnforcementRetry
	teardownEnforcementAttempts, teardownEnforcementRetry = 3, time.Millisecond
	t.Cleanup(func() { teardownEnforcementAttempts, teardownEnforcementRetry = oldAttempts, oldRetry })

	cfg := config.Config{}
	cfg.Predastore.Host = "127.0.0.1:8443"
	cfg.Predastore.Region = "ap-southeast-2"
	cfg.Predastore.TeardownCredentialsFile = credFile

	attempts := 0
	src := newTeardownStoreSource(cfg, nil, nil)
	src.verify = func(context.Context, string, *x509.CertPool) error {
		attempts++
		return errors.New("not asserted")
	}
	_, err := src.store(context.Background())
	assert.Error(t, err, "a source whose enforcement never verifies fails the teardown")
	assert.Equal(t, teardownEnforcementAttempts, attempts, "the assertion is retried before failing")

	landed := false
	src2 := newTeardownStoreSource(cfg, nil, nil)
	src2.verify = func(context.Context, string, *x509.CertPool) error {
		if landed {
			return nil
		}
		landed = true
		return errors.New("not asserted yet")
	}
	s, err := src2.store(context.Background())
	require.NoError(t, err, "a probe that lands on a retry resolves")
	require.NotNil(t, s)
	s2, err := src2.store(context.Background())
	require.NoError(t, err)
	assert.Same(t, s, s2, "a resolved source is cached for the process's life")
}
