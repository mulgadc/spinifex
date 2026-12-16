//go:build hostedlab

package hostedlab

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validProfile() map[string]any {
	return map[string]any{
		"issuer":         "https://dex.lab.test/dex",
		"client_id":      "spinifex-hosted-console-proof",
		"origin":         "https://console.lab.test",
		"redirect_uri":   "https://console.lab.test/auth/oidc/callback",
		"role_arn":       "arn:aws:iam::000000000001:role/hosted-reader",
		"subject":        "CgRzdWIxEgVsb2NhbA",
		"issuer_address": "192.0.2.12:443",
	}
}

func writeProfile(t *testing.T, v map[string]any, mode os.FileMode) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "hosted-lab.json")
	require.NoError(t, os.WriteFile(path, raw, mode))
	require.NoError(t, os.Chmod(path, mode))
	return path
}

func ownedByTest(t *testing.T) {
	t.Helper()
	prev := profileOwner
	profileOwner = uint32(os.Getuid())
	t.Cleanup(func() { profileOwner = prev })
}

func TestLoad_NoProfileKeepsDefaultBehaviour(t *testing.T) {
	t.Setenv(ProfileEnv, "")
	p, err := Load()
	require.NoError(t, err)
	assert.Nil(t, p)
	hosted, err := Console("", "")
	require.NoError(t, err)
	assert.Nil(t, hosted)
	var cfg oidcdiscovery.Config
	require.NoError(t, ExternalOIDC(&cfg))
	assert.Nil(t, cfg.LabRoute)
	role, err := BrandingRole()
	require.NoError(t, err)
	assert.Empty(t, role, "no profile, no branding role")
	bounded, err := BoundedNetworkHistory()
	require.NoError(t, err)
	assert.False(t, bounded, "no profile, the existing history read")
}

func TestLoad_RefusesFilesOthersCanWriteOrOwn(t *testing.T) {
	t.Setenv(ProfileEnv, writeProfile(t, validProfile(), 0o600))
	_, err := Load()
	require.Error(t, err, "the test user is not the required owner")

	ownedByTest(t)
	t.Setenv(ProfileEnv, writeProfile(t, validProfile(), 0o620))
	_, err = Load()
	require.Error(t, err, "a group-writable profile is refused")
}

func TestParse_RefusesUnsafeProfiles(t *testing.T) {
	cases := map[string]func(map[string]any){
		"IP issuer":         func(v map[string]any) { v["issuer"] = "https://192.0.2.12/dex" },
		"http issuer":       func(v map[string]any) { v["issuer"] = "http://dex.lab.test/dex" },
		"origin path":       func(v map[string]any) { v["origin"] = "https://console.lab.test/x" },
		"other redirect":    func(v map[string]any) { v["redirect_uri"] = "https://evil.test/auth/oidc/callback" },
		"loopback address":  func(v map[string]any) { v["issuer_address"] = "127.0.0.1:443" },
		"address with name": func(v map[string]any) { v["issuer_address"] = "dex.lab.test:443" },
		"unknown field":     func(v map[string]any) { v["extra"] = true },
		"missing subject":   func(v map[string]any) { delete(v, "subject") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			v := validProfile()
			mutate(v)
			raw, err := json.Marshal(v)
			require.NoError(t, err)
			_, err = parse(raw)
			require.Error(t, err)
		})
	}
}

func TestConsoleAndGateway_UseTheExactRoute(t *testing.T) {
	ownedByTest(t)
	t.Setenv(ProfileEnv, writeProfile(t, validProfile(), 0o600))

	p, err := Load()
	require.NoError(t, err)
	hosted := p.signIn()
	want := &oidcdiscovery.LabRoute{Host: "dex.lab.test", Port: 443, Dest: netip.MustParseAddrPort("192.0.2.12:443")}
	assert.Equal(t, want, hosted.Discovery.LabRoute)
	assert.True(t, hosted.Discovery.LabOnly, "the console reaches only the lab issuer")
	require.NotNil(t, hosted.IssuerClient)
	_, err = hosted.IssuerClient.Get("https://other.example.com/dex/token")
	require.True(t, errors.Is(err, oidcdiscovery.ErrEgressDenied), "the console exchange client refuses other hosts")

	var gw oidcdiscovery.Config
	require.NoError(t, ExternalOIDC(&gw))
	assert.Equal(t, want, gw.LabRoute)
	assert.False(t, gw.LabOnly, "the gateway keeps its other external issuers")

	role, err := BrandingRole()
	require.NoError(t, err)
	assert.Empty(t, role, "a profile without the opt-in admits no branding role")
	bounded, err := BoundedNetworkHistory()
	require.NoError(t, err)
	assert.False(t, bounded, "a profile without the opt-in keeps the existing history read")
}

func TestBoundedNetworkHistory_NeedsTheOptIn(t *testing.T) {
	ownedByTest(t)
	v := validProfile()
	v["bounded_network_history"] = true
	t.Setenv(ProfileEnv, writeProfile(t, v, 0o600))
	bounded, err := BoundedNetworkHistory()
	require.NoError(t, err)
	assert.True(t, bounded)

	v["bounded_network_history"] = false
	t.Setenv(ProfileEnv, writeProfile(t, v, 0o600))
	bounded, err = BoundedNetworkHistory()
	require.NoError(t, err)
	assert.False(t, bounded)
}

func TestBrandingRole_NeedsTheOptInAndTheDefaultAccount(t *testing.T) {
	ownedByTest(t)
	v := validProfile()
	v["branding_role"] = true
	t.Setenv(ProfileEnv, writeProfile(t, v, 0o600))
	role, err := BrandingRole()
	require.NoError(t, err)
	assert.Equal(t, v["role_arn"], role, "the opted-in role is admitted for branding")

	v["branding_role"] = false
	t.Setenv(ProfileEnv, writeProfile(t, v, 0o600))
	role, err = BrandingRole()
	require.NoError(t, err)
	assert.Empty(t, role, "an explicit opt-out admits no branding role")

	v["branding_role"] = true
	v["role_arn"] = "arn:aws:iam::000000000002:role/hosted-reader"
	t.Setenv(ProfileEnv, writeProfile(t, v, 0o600))
	role, err = BrandingRole()
	require.Error(t, err, "a role outside the default account is refused")
	assert.Empty(t, role)
}

// storeProfile returns a valid profile with a session store whose files
// exist with safe modes in dir.
func storeProfile(t *testing.T, dir string) map[string]any {
	t.Helper()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, data, 0o600))
		return path
	}
	v := validProfile()
	v["idle_limit"], v["max_lifetime"] = "30m", "8h"
	v["session_store"] = map[string]any{
		"url": "tls://127.0.0.1:1", "server_name": "console-store.test",
		"ca_file": write("ca.pem", []byte("not a certificate")), "user": "console",
		"password_file": write("password", []byte("generated\n")), "inbox_prefix": "_CONSOLE_INBOX",
		"bucket": "console", "key": "state", "cluster": "lab",
		"sealing_keys": map[string]any{
			"current":  map[string]any{"id": "k2", "file": write("k2", bytes.Repeat([]byte{2}, 32))},
			"previous": map[string]any{"id": "k1", "file": write("k1", bytes.Repeat([]byte{1}, 32))},
		},
	}
	return v
}

func TestParse_RefusesUnsafeStoreAndLifetimes(t *testing.T) {
	store := func(v map[string]any) map[string]any { return v["session_store"].(map[string]any) }
	cases := map[string]func(map[string]any){
		"plain url":          func(v map[string]any) { store(v)["url"] = "nats://127.0.0.1:4222" },
		"remote url":         func(v map[string]any) { store(v)["url"] = "tls://192.0.2.12:4222" },
		"host name url":      func(v map[string]any) { store(v)["url"] = "tls://localhost:4222" },
		"user in url":        func(v map[string]any) { store(v)["url"] = "tls://u:p@127.0.0.1:4222" },
		"no server name":     func(v map[string]any) { delete(store(v), "server_name") },
		"shared inbox":       func(v map[string]any) { store(v)["inbox_prefix"] = "_INBOX" },
		"wildcard inbox":     func(v map[string]any) { store(v)["inbox_prefix"] = "console.>" },
		"relative password":  func(v map[string]any) { store(v)["password_file"] = "password" },
		"same key ids":       func(v map[string]any) { store(v)["sealing_keys"].(map[string]any)["previous"].(map[string]any)["id"] = "k2" },
		"no key id":          func(v map[string]any) { store(v)["sealing_keys"].(map[string]any)["current"].(map[string]any)["id"] = "" },
		"unknown field":      func(v map[string]any) { store(v)["extra"] = 1 },
		"bad idle":           func(v map[string]any) { v["idle_limit"] = "soon" },
		"zero maximum":       func(v map[string]any) { v["max_lifetime"] = "0s" },
		"idle above maximum": func(v map[string]any) { v["idle_limit"] = "9h" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			v := storeProfile(t, t.TempDir())
			mutate(v)
			raw, err := json.Marshal(v)
			require.NoError(t, err)
			_, err = parse(raw)
			require.Error(t, err)
		})
	}
}

func TestConsole_LifetimesFromTheProfile(t *testing.T) {
	ownedByTest(t)
	t.Setenv(ProfileEnv, writeProfile(t, validProfile(), 0o600))
	p, err := Load()
	require.NoError(t, err)
	hosted := p.signIn()
	assert.Equal(t, 60*time.Minute, hosted.IdleLimit, "the default idle limit")
	assert.Equal(t, 12*time.Hour, hosted.MaxLifetime, "the default maximum")

	v := validProfile()
	v["idle_limit"], v["max_lifetime"] = "15m", "4h"
	t.Setenv(ProfileEnv, writeProfile(t, v, 0o600))
	p, err = Load()
	require.NoError(t, err)
	hosted = p.signIn()
	assert.Equal(t, 15*time.Minute, hosted.IdleLimit)
	assert.Equal(t, 4*time.Hour, hosted.MaxLifetime)
}

// A profile with no session_store block does not start the console with
// memory state. The gateway still reads its issuer route from the profile.
func TestConsole_RequiresASessionStore(t *testing.T) {
	ownedByTest(t)
	v := validProfile()
	require.NotContains(t, v, "session_store")
	t.Setenv(ProfileEnv, writeProfile(t, v, 0o600))
	hosted, err := Console("", "")
	require.ErrorContains(t, err, "session_store")
	assert.Nil(t, hosted)
	var gw oidcdiscovery.Config
	require.NoError(t, ExternalOIDC(&gw))
	assert.Equal(t, netip.MustParseAddrPort("192.0.2.12:443"), gw.LabRoute.Dest)
}

// Every connect and reconnect stays on the configured endpoint.
func TestStore_ConnectOptionsPinTheEndpoint(t *testing.T) {
	s := &StoreProfile{ServerName: "console-store.test", User: "console", InboxPrefix: "_CONSOLE_INBOX"}
	var o nats.Options
	for _, opt := range s.connectOptions(x509.NewCertPool(), "unused") {
		require.NoError(t, opt(&o))
	}
	assert.True(t, o.IgnoreDiscoveredServers, "announced servers are not used")
	assert.Equal(t, -1, o.MaxReconnect)
	assert.Negative(t, o.ReconnectBufSize, "no writes buffer while disconnected")
	require.NotNil(t, o.TLSConfig)
	assert.Equal(t, uint16(tls.VersionTLS13), o.TLSConfig.MinVersion)
	assert.Equal(t, "console-store.test", o.TLSConfig.ServerName)
	assert.Equal(t, "_CONSOLE_INBOX", o.InboxPrefix)
}

// A configured store that cannot be opened stops the console; nothing falls
// back to memory state. The gateway reads the profile without the files.
func TestConsole_ConfiguredStoreFailsClosed(t *testing.T) {
	asConsole(t)
	cases := map[string]func(t *testing.T, dir string){
		"missing password": func(t *testing.T, dir string) { require.NoError(t, os.Remove(filepath.Join(dir, "password"))) },
		"readable password": func(t *testing.T, dir string) {
			require.NoError(t, os.Chmod(filepath.Join(dir, "password"), 0o640))
		},
		"readable key":  func(t *testing.T, dir string) { require.NoError(t, os.Chmod(filepath.Join(dir, "k1"), 0o604)) },
		"missing key":   func(t *testing.T, dir string) { require.NoError(t, os.Remove(filepath.Join(dir, "k2"))) },
		"short key":     func(t *testing.T, dir string) { require.NoError(t, os.WriteFile(filepath.Join(dir, "k2"), []byte("short"), 0o600)) },
		"no CA":         func(*testing.T, string) {},
		"store not listening": nil,
		"key directory": func(t *testing.T, dir string) { require.NoError(t, os.Remove(filepath.Join(dir, "k1"))); require.NoError(t, os.Mkdir(filepath.Join(dir, "k1"), 0o700)) },
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			id := newIdentityFixture(t)
			dir := t.TempDir()
			v := storeProfile(t, dir)
			if breakIt != nil {
				breakIt(t, dir)
			} else {
				writeTestCA(t, filepath.Join(dir, "ca.pem"))
			}
			t.Setenv(ProfileEnv, writeProfile(t, v, 0o600))
			hosted, err := Console(id.cert, id.key)
			require.ErrorContains(t, err, "hosted lab session store")
			assert.Nil(t, hosted)
			assert.NotContains(t, err.Error(), "generated", "no credential in the error")
			var gw oidcdiscovery.Config
			require.NoError(t, ExternalOIDC(&gw), "the gateway does not open the console files")
		})
	}
}

func writeTestCA(t *testing.T, path string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, IsCA: true,
		BasicConstraintsValid: true, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
}
