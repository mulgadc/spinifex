package nats

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/mulgadc/bluebottle/pkg/tlsconfig"
	"github.com/mulgadc/spinifex/spinifex/operator/admin"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// templatePath returns the absolute path to the canonical nats.conf template
// used by admin init. Reading at test time (rather than embedding a copy)
// ensures the test always validates the real template.
func templatePath(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	return filepath.Join(wd, "..", "..", "..", "..", "spinifex", "operator", "cli", "templates", "nats.conf")
}

// TestRenderedConfig_EnforcesAuth renders the production nats.conf template,
// starts an embedded NATS server, and verifies token authentication.
func TestRenderedConfig_EnforcesAuth(t *testing.T) {
	token := "nats_test-secret-token-1234"
	tmpDir := t.TempDir()
	confPath := filepath.Join(tmpDir, "nats.conf")

	// Generate test CA and server certs for TLS. Key strength is irrelevant to
	// what this proves, so skip the slow production key size.
	admin.ShortenCertKeyBitsForTest(t, 2048)
	caCertPath := filepath.Join(tmpDir, "ca.pem")
	caKeyPath := filepath.Join(tmpDir, "ca.key")
	require.NoError(t, admin.GenerateCACert(caCertPath, caKeyPath))
	serverCertPath := filepath.Join(tmpDir, "server.pem")
	serverKeyPath := filepath.Join(tmpDir, "server.key")
	require.NoError(t, admin.GenerateSignedCert(serverCertPath, serverKeyPath, caCertPath, caKeyPath, []string{"127.0.0.1"}, nil))

	// Read and render the production template.
	raw, err := os.ReadFile(templatePath(t))
	require.NoError(t, err)

	tmpl, err := template.New("nats.conf").Parse(string(raw))
	require.NoError(t, err)

	f, err := os.Create(confPath)
	require.NoError(t, err)

	err = tmpl.Execute(f, admin.ConfigSettings{
		BindIP:    "127.0.0.1",
		Node:      "test-node",
		NatsToken: token,
		DataDir:   tmpDir,
		LogDir:    tmpDir,
		ConfigDir: tmpDir,
	})
	f.Close()
	require.NoError(t, err)

	// Start NATS server from the rendered config.
	opts, err := server.ProcessConfigFile(confPath)
	require.NoError(t, err)

	// Override for test isolation: random port, no monitoring.
	opts.Port = -1
	opts.LogFile = ""
	opts.HTTPHost = ""
	opts.HTTPPort = 0

	ns, err := server.NewServer(opts)
	require.NoError(t, err)
	ns.Start()
	require.True(t, ns.ReadyForConnections(5*time.Second))
	t.Cleanup(func() { ns.Shutdown() })

	// Build TLS option using the test CA cert for client connections.
	tlsOpt := nats.RootCAs(caCertPath)

	t.Run("no token rejected", func(t *testing.T) {
		_, err := nats.Connect(ns.ClientURL(), tlsOpt, nats.MaxReconnects(0))
		assert.Error(t, err, "unauthenticated connection should be rejected")
	})

	t.Run("wrong token rejected", func(t *testing.T) {
		_, err := nats.Connect(ns.ClientURL(), tlsOpt, nats.Token("wrong-token"), nats.MaxReconnects(0))
		assert.Error(t, err, "wrong token should be rejected")
	})

	t.Run("correct token accepted", func(t *testing.T) {
		nc, err := nats.Connect(ns.ClientURL(), tlsOpt, nats.Token(token), nats.MaxReconnects(0))
		require.NoError(t, err, "correct token should be accepted")
		defer nc.Close()
		assert.True(t, nc.IsConnected())
	})

	t.Run("plaintext rejected", func(t *testing.T) {
		_, err := nats.Connect(ns.ClientURL(), nats.Token(token), nats.MaxReconnects(0))
		assert.Error(t, err, "plaintext connection should be rejected when TLS is enabled")
	})
}

// TestRenderedConfig_HasMigrationVersionMarker ensures the nats.conf template
// stamps the migration version on the first line (NATSConfVersionReader only
// checks line 0; missing marker causes fresh installs to run the 0→1 migration).
func TestRenderedConfig_HasMigrationVersionMarker(t *testing.T) {
	raw, err := os.ReadFile(templatePath(t))
	require.NoError(t, err)

	firstLine, _, _ := strings.Cut(string(raw), "\n")
	assert.Equal(t, "# spinifex-config-version: 3", firstLine,
		"nats.conf template must start with the current migration version marker")
}

func TestNew_ValidConfig(t *testing.T) {
	cfg := &Config{Port: 4222, Host: "127.0.0.1"}
	svc, err := New(cfg)
	require.NoError(t, err)
	require.NotNil(t, svc)
	assert.Same(t, cfg, svc.Config)
}

func TestNew_InvalidConfigType(t *testing.T) {
	svc, err := New("not a config")
	assert.Nil(t, svc)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid config type")
}

// TestRenderedConfig_RequiresTLS13 renders the clustered template, so the route
// block is present, and checks that nats-server parses TLS 1.3 and the pinned
// curves on both the client and the route listener. Then it proves the client
// listener refuses a TLS 1.2 client.
func TestRenderedConfig_RequiresTLS13(t *testing.T) {
	tmpDir := t.TempDir()
	admin.ShortenCertKeyBitsForTest(t, 2048)
	caCertPath := filepath.Join(tmpDir, "ca.pem")
	caKeyPath := filepath.Join(tmpDir, "ca.key")
	require.NoError(t, admin.GenerateCACert(caCertPath, caKeyPath))
	require.NoError(t, admin.GenerateSignedCert(filepath.Join(tmpDir, "server.pem"), filepath.Join(tmpDir, "server.key"), caCertPath, caKeyPath, []string{"127.0.0.1"}, nil))

	raw, err := os.ReadFile(templatePath(t))
	require.NoError(t, err)
	tmpl, err := template.New("nats.conf").Parse(string(raw))
	require.NoError(t, err)
	confPath := filepath.Join(tmpDir, "nats.conf")
	f, err := os.Create(confPath)
	require.NoError(t, err)
	err = tmpl.Execute(f, admin.ConfigSettings{
		BindIP:        "127.0.0.1",
		Node:          "test-node",
		NatsToken:     "nats_test-secret-token-1234",
		DataDir:       tmpDir,
		LogDir:        tmpDir,
		ConfigDir:     tmpDir,
		ClusterBindIP: "127.0.0.1",
		ClusterRoutes: []string{"127.0.0.1:4249"},
		ClusterName:   "test-cluster",
	})
	f.Close()
	require.NoError(t, err)

	opts, err := server.ProcessConfigFile(confPath)
	require.NoError(t, err)
	require.NotNil(t, opts.TLSConfig, "client listener has no TLS config")
	require.NotNil(t, opts.Cluster.TLSConfig, "route listener has no TLS config")
	for name, cfg := range map[string]*tls.Config{"client": opts.TLSConfig, "cluster": opts.Cluster.TLSConfig} {
		assert.Equal(t, uint16(tls.VersionTLS13), cfg.MinVersion, "%s listener MinVersion", name)
		assert.Equal(t, tlsconfig.Curves, cfg.CurvePreferences, "%s listener curves", name)
	}

	// Serve the client port only; the route peer does not exist.
	opts.Port = -1
	opts.Cluster.Port = 0
	opts.Cluster.Host = ""
	opts.Routes = nil
	opts.LogFile = ""
	opts.HTTPHost = ""
	opts.HTTPPort = 0
	opts.JetStream = false
	ns, err := server.NewServer(opts)
	require.NoError(t, err)
	ns.Start()
	require.True(t, ns.ReadyForConnections(5*time.Second))
	t.Cleanup(ns.Shutdown)

	pool := x509Pool(t, caCertPath)
	tok := nats.Token("nats_test-secret-token-1234")

	_, err = nats.Connect(ns.ClientURL(), tok, nats.MaxReconnects(0),
		nats.Secure(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}))
	require.Error(t, err, "a TLS 1.2-only client must be refused")

	nc, err := nats.Connect(ns.ClientURL(), tok, nats.MaxReconnects(0),
		nats.Secure(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13, CurvePreferences: tlsconfig.Curves}))
	require.NoError(t, err)
	defer nc.Close()
	state, err := nc.TLSConnectionState()
	require.NoError(t, err)
	assert.Equal(t, uint16(tls.VersionTLS13), state.Version)
}

func x509Pool(t *testing.T, caCertPath string) *x509.CertPool {
	t.Helper()
	pem, err := os.ReadFile(caCertPath)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(pem))
	return pool
}
