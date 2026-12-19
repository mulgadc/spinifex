package oidcdiscovery

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	idpHost  = "idp.example.test"
	keysHost = "keys.example.test"
	issuer   = "https://" + idpHost + "/tenant"
)

// testCert is a certificate with its key, used as an issuer for lower certs.
type testCert struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

var serial atomic.Int64

func issue(t *testing.T, tmpl *x509.Certificate, parent *testCert) *testCert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl.SerialNumber = big.NewInt(serial.Add(1))
	if tmpl.NotBefore.IsZero() {
		tmpl.NotBefore = time.Now().Add(-time.Hour)
		tmpl.NotAfter = time.Now().Add(time.Hour)
	}
	signer, signerKey := tmpl, key
	if parent != nil {
		signer, signerKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, &key.PublicKey, signerKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCert{cert: cert, key: key}
}

func newCA(t *testing.T, name string, parent *testCert) *testCert {
	t.Helper()
	return issue(t, &x509.Certificate{
		Subject:               pkix.Name{CommonName: name},
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}, parent)
}

func newLeaf(t *testing.T, host string, parent *testCert, mutate func(*x509.Certificate)) *testCert {
	t.Helper()
	tmpl := &x509.Certificate{
		Subject:     pkix.Name{CommonName: host},
		DNSNames:    []string{host},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if mutate != nil {
		mutate(tmpl)
	}
	return issue(t, tmpl, parent)
}

// pki is a root, an intermediate under it, and an upper intermediate for
// chains that need two levels.
type pki struct {
	root, upper, lower *testCert
}

func newPKI(t *testing.T, name string) *pki {
	t.Helper()
	root := newCA(t, name+" root", nil)
	upper := newCA(t, name+" upper intermediate", root)
	return &pki{root: root, upper: upper, lower: newCA(t, name+" lower intermediate", upper)}
}

// endpoint is one TLS server standing in for a public host.
type endpoint struct {
	srv     *httptest.Server
	mux     *http.ServeMux
	accepts atomic.Int64
}

func startEndpoint(t *testing.T, leaf *testCert, chain ...*testCert) *endpoint {
	t.Helper()
	ep := &endpoint{mux: http.NewServeMux()}
	der := [][]byte{leaf.cert.Raw}
	for _, c := range chain {
		der = append(der, c.cert.Raw)
	}
	ep.srv = httptest.NewUnstartedServer(ep.mux)
	ep.srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: der, PrivateKey: leaf.key}},
	}
	ep.srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			ep.accepts.Add(1)
		}
	}
	ep.srv.StartTLS()
	t.Cleanup(ep.srv.Close)
	return ep
}

func (ep *endpoint) serveJSON(path string, v any) {
	ep.mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	})
}

// network maps host names to public-looking addresses and those addresses
// to local listeners. It never opens a connection to a real address.
type network struct {
	mu    sync.Mutex
	addrs map[string][]netip.Addr
	route map[netip.Addr]*endpoint
	dials []string
	looks int
}

func newNetwork() *network {
	return &network{addrs: map[string][]netip.Addr{}, route: map[netip.Addr]*endpoint{}}
}

// place puts ep behind host at addr; addr is only a label for the test dialer.
func (n *network) place(host string, addr string, ep *endpoint) {
	a := netip.MustParseAddr(addr)
	n.addrs[host] = append(n.addrs[host], a)
	if ep != nil {
		n.route[a] = ep
	}
}

func (n *network) lookup(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	n.mu.Lock()
	n.looks++
	n.mu.Unlock()
	if a, ok := n.addrs[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func (n *network) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	n.mu.Lock()
	n.dials = append(n.dials, addr)
	n.mu.Unlock()
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return nil, err
	}
	ep, ok := n.route[ap.Addr()]
	if !ok || ap.Port() != 443 {
		return nil, errors.New("connection refused")
	}
	var d net.Dialer
	return d.DialContext(ctx, network, ep.srv.Listener.Addr().String())
}

func (n *network) lookupCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.looks
}

func (n *network) dialCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.dials)
}

func (n *network) resolver(roots *x509.CertPool, mutate func(*Config)) *Resolver {
	cfg := Config{
		Roots:       roots,
		LookupNetIP: n.lookup,
		DialContext: n.dial,
		Timeout:     2 * time.Second,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	if cfg.Roots == nil {
		cfg.Roots = x509.NewCertPool()
	}
	return New(cfg)
}

func poolOf(certs ...*testCert) *x509.CertPool {
	p := x509.NewCertPool()
	for _, c := range certs {
		p.AddCert(c.cert)
	}
	return p
}

// sharedRSAKey is generated once: a 2048-bit key takes hundreds of
// milliseconds, and no test depends on two RSA keys being distinct.
var sharedRSAKey = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
})

func testRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := sharedRSAKey()
	require.NoError(t, err)
	return key
}

func rsaJWK(t *testing.T, kid string) map[string]string {
	t.Helper()
	key := testRSAKey(t)
	return map[string]string{
		"kty": "RSA", "kid": kid, "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
}

func ecJWK(t *testing.T, kid string) map[string]string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	raw, err := key.PublicKey.Bytes()
	require.NoError(t, err)
	return map[string]string{
		"kty": "EC", "kid": kid, "use": "sig", "alg": "ES384", "crv": "P-384",
		"x": base64.RawURLEncoding.EncodeToString(raw[1:49]),
		"y": base64.RawURLEncoding.EncodeToString(raw[49:]),
	}
}

// serveProvider serves discovery on disc and keys on keys at jwksURL.
func serveProvider(t *testing.T, disc, keys *endpoint, jwksURL string, jwks ...map[string]string) {
	t.Helper()
	disc.serveJSON("/tenant/.well-known/openid-configuration", map[string]any{
		"issuer": issuer, "jwks_uri": jwksURL,
	})
	path := jwksURL[strings.Index(jwksURL[len("https://"):], "/")+len("https://"):]
	keys.serveJSON(path, map[string]any{"keys": jwks})
}

// singleHost builds the usual one-host provider under p's lower intermediate.
func singleHost(t *testing.T, p *pki) (*network, *endpoint) {
	t.Helper()
	leaf := newLeaf(t, idpHost, p.upper, nil)
	ep := startEndpoint(t, leaf, p.upper)
	serveProvider(t, ep, ep, issuer+"/keys", rsaJWK(t, "rsa-1"), ecJWK(t, "ec-1"))
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", ep)
	return n, ep
}

func TestResolve_TrustedRootPassesDespiteDifferentPin(t *testing.T) {
	p := newPKI(t, "public")
	n, _ := singleHost(t, p)
	other := newCA(t, "unrelated", nil)

	got, err := n.resolver(poolOf(p.root), nil).Resolve(context.Background(), issuer, []string{Thumbprint(other.cert)})
	require.NoError(t, err)
	assert.Equal(t, issuer, got.Issuer)
	assert.Equal(t, issuer+"/keys", got.JWKSURI)
	require.Len(t, got.Keys, 2)
	assert.IsType(t, &rsa.PublicKey{}, got.Keys[0].Public)
	assert.IsType(t, &ecdsa.PublicKey{}, got.Keys[1].Public)
	want := EndpointTLS{RootTrusted: true, TopIntermediateThumbprint: Thumbprint(p.upper.cert)}
	assert.Equal(t, want, got.DiscoveryTLS)
	assert.Equal(t, want, got.KeySetTLS)
}

func TestResolve_UntrustedChainNeedsTopIntermediatePin(t *testing.T) {
	p := newPKI(t, "private")
	n, _ := singleHost(t, p)
	r := n.resolver(nil, nil)

	got, err := r.Resolve(context.Background(), issuer, []string{Thumbprint(p.upper.cert)})
	require.NoError(t, err, "correct pin")
	assert.Equal(t, EndpointTLS{}, got.DiscoveryTLS, "a pinned connection supplies no new pin")
	assert.Equal(t, EndpointTLS{}, got.KeySetTLS)

	_, err = r.Resolve(context.Background(), issuer, []string{Thumbprint(p.root.cert)})
	require.ErrorIs(t, err, ErrUntrusted, "pin of an unsent root")

	_, err = r.Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrUntrusted, "no pin")

	_, err = r.Resolve(context.Background(), issuer, []string{strings.ToUpper(Thumbprint(p.upper.cert))})
	require.NoError(t, err, "pins compare without case")
}

func TestResolve_LowerIntermediatePinFails(t *testing.T) {
	p := newPKI(t, "private")
	leaf := newLeaf(t, idpHost, p.lower, nil)
	ep := startEndpoint(t, leaf, p.lower, p.upper)
	serveProvider(t, ep, ep, issuer+"/keys", rsaJWK(t, "rsa-1"))
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", ep)
	r := n.resolver(nil, nil)

	_, err := r.Resolve(context.Background(), issuer, []string{Thumbprint(p.lower.cert)})
	require.ErrorIs(t, err, ErrUntrusted)

	_, err = r.Resolve(context.Background(), issuer, []string{Thumbprint(p.upper.cert)})
	require.NoError(t, err)
}

func TestResolve_PrimaryFailuresOtherThanAuthorityIgnorePin(t *testing.T) {
	p := newPKI(t, "public")
	cases := map[string]func(*x509.Certificate){
		"wrong host": func(c *x509.Certificate) { c.DNSNames = []string{"other.example.test"} },
		"expired": func(c *x509.Certificate) {
			c.NotBefore = time.Now().Add(-2 * time.Hour)
			c.NotAfter = time.Now().Add(-time.Hour)
		},
		"client usage only": func(c *x509.Certificate) {
			c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			leaf := newLeaf(t, idpHost, p.upper, mutate)
			ep := startEndpoint(t, leaf, p.upper)
			serveProvider(t, ep, ep, issuer+"/keys", rsaJWK(t, "rsa-1"))
			n := newNetwork()
			n.place(idpHost, "8.8.8.8", ep)
			pin := []string{Thumbprint(p.upper.cert)}

			_, err := n.resolver(poolOf(p.root), nil).Resolve(context.Background(), issuer, pin)
			require.ErrorIs(t, err, ErrUntrusted, "trusted root with matching pin")

			_, err = n.resolver(nil, nil).Resolve(context.Background(), issuer, pin)
			require.ErrorIs(t, err, ErrUntrusted, "pin fallback")
		})
	}
}

func TestResolve_EachEndpointVerifiedOnItsOwn(t *testing.T) {
	idpPKI, keysPKI := newPKI(t, "idp"), newPKI(t, "keys")
	disc := startEndpoint(t, newLeaf(t, idpHost, idpPKI.upper, nil), idpPKI.upper)
	keys := startEndpoint(t, newLeaf(t, keysHost, keysPKI.upper, nil), keysPKI.upper)
	serveProvider(t, disc, keys, "https://"+keysHost+"/jwks", rsaJWK(t, "rsa-1"))
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", disc)
	n.place(keysHost, "8.8.4.4", keys)
	r := n.resolver(nil, nil)

	_, err := r.Resolve(context.Background(), issuer, []string{Thumbprint(idpPKI.upper.cert)})
	require.ErrorIs(t, err, ErrUntrusted, "key host has no pin")
	assert.Contains(t, err.Error(), keysHost)

	got, err := r.Resolve(context.Background(), issuer,
		[]string{Thumbprint(idpPKI.upper.cert), Thumbprint(keysPKI.upper.cert)})
	require.NoError(t, err)
	assert.Equal(t, "https://"+keysHost+"/jwks", got.JWKSURI)

	_, err = n.resolver(poolOf(idpPKI.root), nil).Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrUntrusted, "trusted discovery does not vouch for the key host")

	got, err = n.resolver(poolOf(idpPKI.root, keysPKI.root), nil).Resolve(context.Background(), issuer, nil)
	require.NoError(t, err)
	assert.Equal(t, EndpointTLS{RootTrusted: true, TopIntermediateThumbprint: Thumbprint(idpPKI.upper.cert)}, got.DiscoveryTLS)
	assert.Equal(t, EndpointTLS{RootTrusted: true, TopIntermediateThumbprint: Thumbprint(keysPKI.upper.cert)}, got.KeySetTLS)

	got, err = n.resolver(poolOf(idpPKI.root), nil).Resolve(context.Background(), issuer, []string{Thumbprint(keysPKI.upper.cert)})
	require.NoError(t, err, "root-trusted discovery and pinned key host")
	assert.True(t, got.DiscoveryTLS.RootTrusted)
	assert.Equal(t, EndpointTLS{}, got.KeySetTLS)
}

func TestResolve_RootSignedLeafHasNoIntermediateThumbprint(t *testing.T) {
	root := newCA(t, "root only", nil)
	ep := startEndpoint(t, newLeaf(t, idpHost, root, nil))
	serveProvider(t, ep, ep, issuer+"/keys", rsaJWK(t, "rsa-1"))
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", ep)

	got, err := n.resolver(poolOf(root), nil).Resolve(context.Background(), issuer, nil)
	require.NoError(t, err)
	assert.Equal(t, EndpointTLS{RootTrusted: true}, got.DiscoveryTLS)

	_, err = n.resolver(nil, nil).Resolve(context.Background(), issuer, []string{Thumbprint(root.cert)})
	require.ErrorIs(t, err, ErrUntrusted, "a self-signed root is never the fallback anchor")
}

func TestResolve_BlockedDestinationGetsNoConnection(t *testing.T) {
	p := newPKI(t, "public")
	cases := map[string]string{
		"loopback":         "127.0.0.1",
		"private":          "10.1.2.3",
		"link local":       "169.254.169.254",
		"carrier nat":      "100.64.0.1",
		"ipv6 unique":      "fd00::1",
		"ipv4 mapped":      "::ffff:192.168.1.1",
		"platform control": "8.8.8.8",
	}
	for name, addr := range cases {
		t.Run(name, func(t *testing.T) {
			leaf := newLeaf(t, idpHost, p.upper, nil)
			ep := startEndpoint(t, leaf, p.upper)
			serveProvider(t, ep, ep, issuer+"/keys", rsaJWK(t, "rsa-1"))
			n := newNetwork()
			n.place(idpHost, "8.8.4.4", nil)
			n.place(idpHost, addr, ep)
			r := n.resolver(poolOf(p.root), func(c *Config) {
				c.Denied = []netip.Prefix{netip.MustParsePrefix("8.8.8.0/24")}
			})

			_, err := r.Resolve(context.Background(), issuer, nil)
			require.ErrorIs(t, err, ErrEgressDenied)
			assert.Zero(t, n.dialCount(), "no dial to any address of a refused host")
			assert.Zero(t, ep.accepts.Load(), "blocked listener accepted a connection")
		})
	}
}

func TestResolve_BlockedKeyHostAfterDiscovery(t *testing.T) {
	p := newPKI(t, "public")
	disc := startEndpoint(t, newLeaf(t, idpHost, p.upper, nil), p.upper)
	keys := startEndpoint(t, newLeaf(t, keysHost, p.upper, nil), p.upper)
	serveProvider(t, disc, keys, "https://"+keysHost+"/jwks", rsaJWK(t, "rsa-1"))
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", disc)
	n.place(keysHost, "127.0.0.1", keys)

	_, err := n.resolver(poolOf(p.root), nil).Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrEgressDenied)
	assert.EqualValues(t, 1, disc.accepts.Load())
	assert.Zero(t, keys.accepts.Load())
}

func TestResolve_NamedPlatformHostsRefused(t *testing.T) {
	p := newPKI(t, "public")
	const platform = "gw.platform.test"
	type setup struct {
		deniedHosts []string
		platformIP  string
		configured  string
		discAccepts int64
		noLookup    bool
		wantErr     error
	}
	cases := map[string]setup{
		"issuer host named":            {deniedHosts: []string{strings.ToUpper(idpHost) + "."}, noLookup: true, wantErr: ErrEgressDenied},
		"key host resolves to it":      {deniedHosts: []string{platform}, platformIP: "8.8.4.4", discAccepts: 1, wantErr: ErrEgressDenied},
		"platform name never resolved": {deniedHosts: []string{platform}, wantErr: ErrEgressDenied},
		"unresolved with config addr":  {deniedHosts: []string{platform}, configured: "9.9.9.9", discAccepts: 1},
		"config addr is the key host":  {deniedHosts: []string{platform}, configured: "8.8.4.4", discAccepts: 1, wantErr: ErrEgressDenied},
		"platform name elsewhere":      {deniedHosts: []string{platform}, platformIP: "9.9.9.9", discAccepts: 1},
		"platform IP literal skipped":  {deniedHosts: []string{"9.9.9.9"}, discAccepts: 1},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			disc := startEndpoint(t, newLeaf(t, idpHost, p.upper, nil), p.upper)
			keys := startEndpoint(t, newLeaf(t, keysHost, p.upper, nil), p.upper)
			serveProvider(t, disc, keys, "https://"+keysHost+"/jwks", rsaJWK(t, "rsa-1"))
			n := newNetwork()
			n.place(idpHost, "8.8.8.8", disc)
			n.place(keysHost, "8.8.4.4", keys)
			if c.platformIP != "" {
				n.place(platform, c.platformIP, nil)
			}
			r := n.resolver(poolOf(p.root), func(cfg *Config) {
				cfg.DeniedHosts = c.deniedHosts
				if c.configured != "" {
					cfg.DeniedHostAddrs = map[string][]netip.Addr{platform: {netip.MustParseAddr(c.configured)}}
				}
			})
			_ = r.RefreshDeniedHosts(context.Background())
			before := n.lookupCount()

			_, err := r.Resolve(context.Background(), issuer, nil)
			if c.wantErr != nil {
				require.ErrorIs(t, err, c.wantErr)
				assert.Zero(t, keys.accepts.Load(), "refused key host accepted a connection")
			} else {
				require.NoError(t, err)
				assert.EqualValues(t, 1, keys.accepts.Load())
			}
			assert.Equal(t, c.discAccepts, disc.accepts.Load())
			if c.noLookup {
				assert.Equal(t, before, n.lookupCount(), "a named platform host is refused before resolution")
			} else {
				assert.LessOrEqual(t, n.lookupCount()-before, 2, "a fetch resolves only the issuer and key hosts")
			}
		})
	}
}

// A platform host keeps its known addresses denied when DNS for it later
// fails, and a fetch makes no lookup of platform host names.
func TestResolve_DeniedHostAddressesSurviveDNSFailure(t *testing.T) {
	p := newPKI(t, "public")
	const platform = "gw.platform.test"
	disc := startEndpoint(t, newLeaf(t, idpHost, p.upper, nil), p.upper)
	keys := startEndpoint(t, newLeaf(t, keysHost, p.upper, nil), p.upper)
	serveProvider(t, disc, keys, "https://"+keysHost+"/jwks", rsaJWK(t, "rsa-1"))
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", disc)
	n.place(keysHost, "8.8.4.4", keys)
	n.place(platform, "8.8.4.4", nil)
	r := n.resolver(poolOf(p.root), func(cfg *Config) { cfg.DeniedHosts = []string{platform} })
	require.NoError(t, r.RefreshDeniedHosts(context.Background()))

	delete(n.addrs, platform)
	require.Error(t, r.RefreshDeniedHosts(context.Background()), "the failed lookup is reported")
	before := n.lookupCount()

	_, err := r.Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrEgressDenied)
	assert.Zero(t, keys.accepts.Load(), "the known platform address stays denied")
	assert.Equal(t, 2, n.lookupCount()-before, "only the issuer and key hosts are resolved")
}

// A refresh that works replaces a platform host's known addresses, so an
// address the host has left is no longer denied.
func TestResolve_DeniedHostAddressesReplacedOnRefresh(t *testing.T) {
	p := newPKI(t, "public")
	const platform = "gw.platform.test"
	disc := startEndpoint(t, newLeaf(t, idpHost, p.upper, nil), p.upper)
	keys := startEndpoint(t, newLeaf(t, keysHost, p.upper, nil), p.upper)
	serveProvider(t, disc, keys, "https://"+keysHost+"/jwks", rsaJWK(t, "rsa-1"))
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", disc)
	n.place(keysHost, "8.8.4.4", keys)
	n.place(platform, "8.8.4.4", nil)
	r := n.resolver(poolOf(p.root), func(cfg *Config) { cfg.DeniedHosts = []string{platform} })
	require.NoError(t, r.RefreshDeniedHosts(context.Background()))
	_, err := r.Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrEgressDenied)

	delete(n.addrs, platform)
	n.place(platform, "9.9.9.9", nil)
	require.NoError(t, r.RefreshDeniedHosts(context.Background()))
	_, err = r.Resolve(context.Background(), issuer, nil)
	require.NoError(t, err, "the old address is released after the host moves")
}

// A failed fetch names only the host: a jwks_uri query can hold a credential.
func TestResolve_ErrorsOmitURLQuery(t *testing.T) {
	p := newPKI(t, "public")
	disc := startEndpoint(t, newLeaf(t, idpHost, p.upper, nil), p.upper)
	const secret = "X-Amz-Signature=c2VjcmV0LXNpZ25hdHVyZQ"
	disc.serveJSON("/tenant/.well-known/openid-configuration", map[string]any{
		"issuer": issuer, "jwks_uri": "https://" + keysHost + ":8443/jwks?" + secret,
	})
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", disc)
	n.place(keysHost, "8.8.4.4", nil)

	_, err := n.resolver(poolOf(p.root), nil).Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrUnreachable)
	assert.NotContains(t, err.Error(), "Signature")
	assert.NotContains(t, err.Error(), "/jwks")
	assert.NotContains(t, err.Error(), "8443")
	assert.Contains(t, err.Error(), keysHost)
}

// A jwks_uri that does not parse is refused without its text, which can hold
// a credential in the query.
func TestResolve_MalformedKeySetURLOmitted(t *testing.T) {
	p := newPKI(t, "public")
	disc := startEndpoint(t, newLeaf(t, idpHost, p.upper, nil), p.upper)
	const secret = "X-Amz-Signature=c2VjcmV0LXNpZ25hdHVyZQ"
	disc.serveJSON("/tenant/.well-known/openid-configuration", map[string]any{
		"issuer": issuer, "jwks_uri": "https://" + keysHost + "/%zz/jwks?" + secret,
	})
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", disc)

	_, err := n.resolver(poolOf(p.root), nil).Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrInvalidMetadata)
	assert.NotContains(t, err.Error(), "Signature")
	assert.NotContains(t, err.Error(), "%zz")
	assert.NotContains(t, err.Error(), keysHost)
}

func TestResolve_MetadataChecks(t *testing.T) {
	p := newPKI(t, "public")
	cases := map[string]struct {
		discovery any
		keys      any
		status    int
	}{
		"issuer differs by trailing slash": {discovery: map[string]any{"issuer": issuer + "/", "jwks_uri": issuer + "/keys"}},
		"issuer on another host":           {discovery: map[string]any{"issuer": "https://evil.example.test/tenant", "jwks_uri": issuer + "/keys"}},
		"plain http jwks_uri":              {discovery: map[string]any{"issuer": issuer, "jwks_uri": "http://" + idpHost + "/tenant/keys"}},
		"no usable key": {
			discovery: map[string]any{"issuer": issuer, "jwks_uri": issuer + "/keys"},
			keys: map[string]any{"keys": []map[string]string{
				{"kty": "oct", "kid": "sym", "k": "c2VjcmV0"},
				{"kty": "RSA", "kid": "enc", "use": "enc", "n": "AQAB", "e": "AQAB"},
				{"kty": "RSA", "kid": "short", "n": base64.RawURLEncoding.EncodeToString(make([]byte, 128)), "e": "AQAB"},
			}},
		},
		"only key has an incompatible alg": {
			discovery: map[string]any{"issuer": issuer, "jwks_uri": issuer + "/keys"},
			keys:      map[string]any{"keys": []map[string]string{withField(rsaJWK(t, "rsa"), "alg", "ES256")}},
		},
		"not found": {status: http.StatusNotFound},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ep := startEndpoint(t, newLeaf(t, idpHost, p.upper, nil), p.upper)
			if tc.status != 0 {
				ep.mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) })
			} else {
				ep.serveJSON("/tenant/.well-known/openid-configuration", tc.discovery)
				ep.serveJSON("/tenant/keys", tc.keys)
			}
			n := newNetwork()
			n.place(idpHost, "8.8.8.8", ep)

			_, err := n.resolver(poolOf(p.root), nil).Resolve(context.Background(), issuer, nil)
			require.ErrorIs(t, err, ErrInvalidMetadata)
		})
	}
}

func TestResolve_RedirectAndOversizeRefused(t *testing.T) {
	p := newPKI(t, "public")
	ep := startEndpoint(t, newLeaf(t, idpHost, p.upper, nil), p.upper)
	ep.mux.HandleFunc("/tenant/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	ep.serveJSON("/elsewhere", map[string]any{"issuer": issuer, "jwks_uri": issuer + "/keys"})
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", ep)

	_, err := n.resolver(poolOf(p.root), nil).Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrInvalidMetadata, "redirect")
	assert.Equal(t, 1, n.dialCount(), "redirect target not fetched")

	big := startEndpoint(t, newLeaf(t, idpHost, p.upper, nil), p.upper)
	big.mux.HandleFunc("/tenant/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"issuer":"` + issuer + `","pad":"` + strings.Repeat("x", 2048) + `"}`))
	})
	n2 := newNetwork()
	n2.place(idpHost, "8.8.8.8", big)
	_, err = n2.resolver(poolOf(p.root), func(c *Config) { c.MaxDiscoveryBytes = 1024 }).Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrInvalidMetadata, "oversize")
}

func TestResolve_UnreachableEndpoint(t *testing.T) {
	p := newPKI(t, "public")
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", nil)
	_, err := n.resolver(poolOf(p.root), nil).Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrUnreachable, "connection refused")

	_, err = newNetwork().resolver(poolOf(p.root), nil).Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrUnreachable, "no such host")

	stall := startEndpoint(t, newLeaf(t, idpHost, p.upper, nil), p.upper)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stall.mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) { <-release })
	n3 := newNetwork()
	n3.place(idpHost, "8.8.8.8", stall)
	_, err = n3.resolver(poolOf(p.root), func(c *Config) { c.Timeout = 200 * time.Millisecond }).
		Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrUnreachable, "deadline")
}

func TestPermitted(t *testing.T) {
	for _, a := range []string{"8.8.8.8", "2606:4700::1111"} {
		assert.True(t, permitted(netip.MustParseAddr(a), nil), a)
	}
	for _, a := range []string{"0.0.0.0", "127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.0.1", "100.64.0.1",
		"169.254.169.254", "198.18.0.1", "192.0.2.1", "224.0.0.1", "255.255.255.255", "::", "::1",
		"fe80::1", "fd00::1", "64:ff9b::a00:1", "2002:a00:1::1", "2001:db8::1", "::ffff:10.0.0.1"} {
		assert.False(t, permitted(netip.MustParseAddr(a), nil), a)
	}
}

// A root that the platform trusts but that rejects the chain must not be
// bypassed by pinning the intermediate below it.
func TestResolve_RejectingPlatformRootIgnoresPin(t *testing.T) {
	ca := func(mutate func(*x509.Certificate)) *testCert {
		tmpl := &x509.Certificate{
			Subject:               pkix.Name{CommonName: "platform root"},
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		}
		mutate(tmpl)
		return issue(t, tmpl, nil)
	}
	roots := map[string]*testCert{
		"expired root": ca(func(c *x509.Certificate) {
			c.NotBefore = time.Now().Add(-3 * time.Hour)
			c.NotAfter = time.Now().Add(-time.Hour)
		}),
		"root name constraint excludes host": ca(func(c *x509.Certificate) {
			c.PermittedDNSDomainsCritical = true
			c.PermittedDNSDomains = []string{"allowed.example.test"}
		}),
	}
	for name, root := range roots {
		t.Run(name, func(t *testing.T) {
			upper := newCA(t, "upper", root)
			ep := startEndpoint(t, newLeaf(t, idpHost, upper, nil), upper)
			serveProvider(t, ep, ep, issuer+"/keys", rsaJWK(t, "rsa-1"))
			n := newNetwork()
			n.place(idpHost, "8.8.8.8", ep)

			_, err := n.resolver(poolOf(root), nil).Resolve(context.Background(), issuer, []string{Thumbprint(upper.cert)})
			require.ErrorIs(t, err, ErrUntrusted)
		})
	}
}

func TestLogHost(t *testing.T) {
	assert.Equal(t, "idp.example.test", LogHost("https://user:pw@idp.example.test:8443/t?X-Amz-Signature=s#f"))
	assert.Empty(t, LogHost("https://idp.example.test/%zz?X-Amz-Signature=s"))
}

// inventory is a synthetic interface address list. onRead runs after each read
// and can change the list before the next one.
type inventory struct {
	mu     sync.Mutex
	addrs  []netip.Addr
	err    error
	reads  int
	onRead func(reads int)
}

func (v *inventory) read() ([]netip.Addr, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.reads++
	addrs, err := append([]netip.Addr(nil), v.addrs...), v.err
	if v.onRead != nil {
		v.onRead(v.reads)
	}
	return addrs, err
}

func (v *inventory) set(addrs ...string) {
	v.addrs = nil
	for _, a := range addrs {
		v.addrs = append(v.addrs, netip.MustParseAddr(a))
	}
}

func TestResolve_AddressAddedToGatewayGetsNoConnection(t *testing.T) {
	p := newPKI(t, "public")
	n, ep := singleHost(t, p)
	inv := &inventory{}
	r := n.resolver(poolOf(p.root), func(c *Config) { c.LocalAddrs = inv.read })

	_, err := r.Resolve(context.Background(), issuer, nil)
	require.NoError(t, err, "the address is not local yet")
	dials, accepts := n.dialCount(), ep.accepts.Load()
	require.Positive(t, dials)

	inv.mu.Lock()
	inv.set("::ffff:8.8.8.8")
	inv.mu.Unlock()
	_, err = r.Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrEgressDenied)
	assert.Equal(t, dials, n.dialCount(), "no dial after the address became local")
	assert.Equal(t, accepts, ep.accepts.Load())
}

func TestResolve_FallbackDialRechecksLocalAddresses(t *testing.T) {
	p := newPKI(t, "public")
	leaf := newLeaf(t, idpHost, p.upper, nil)
	ep := startEndpoint(t, leaf, p.upper)
	serveProvider(t, ep, ep, issuer+"/keys", rsaJWK(t, "rsa-1"))
	n := newNetwork()
	n.place(idpHost, "8.8.4.4", nil)
	n.place(idpHost, "8.8.8.8", ep)
	inv := &inventory{}
	inv.onRead = func(reads int) {
		if reads == 1 {
			inv.set("8.8.8.8")
		}
	}
	r := n.resolver(poolOf(p.root), func(c *Config) { c.LocalAddrs = inv.read })

	_, err := r.Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrEgressDenied)
	inv.mu.Lock()
	assert.Equal(t, 2, inv.reads, "each candidate reads the inventory just before its dial")
	inv.mu.Unlock()
	n.mu.Lock()
	assert.Equal(t, []string{"8.8.4.4:443"}, n.dials, "only the first candidate was dialled")
	n.mu.Unlock()
	assert.Zero(t, ep.accepts.Load(), "the address that became local accepted no connection")
}

func TestResolve_AnyLocalAnswerRefusesWholeHost(t *testing.T) {
	p := newPKI(t, "public")
	leaf := newLeaf(t, idpHost, p.upper, nil)
	ep := startEndpoint(t, leaf, p.upper)
	serveProvider(t, ep, ep, issuer+"/keys", rsaJWK(t, "rsa-1"))
	n := newNetwork()
	n.place(idpHost, "8.8.8.8", ep)
	n.place(idpHost, "8.8.4.4", nil)
	inv := &inventory{}
	inv.set("8.8.4.4")
	r := n.resolver(poolOf(p.root), func(c *Config) { c.LocalAddrs = inv.read })

	_, err := r.Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrEgressDenied)
	assert.Zero(t, n.dialCount(), "a safe first answer is not dialled when another answer is local")
	assert.Zero(t, ep.accepts.Load())
}

func TestResolve_UnreadableLocalAddressesRefuseDial(t *testing.T) {
	p := newPKI(t, "public")
	n, ep := singleHost(t, p)
	inv := &inventory{err: errors.New("netlink unavailable")}
	r := n.resolver(poolOf(p.root), func(c *Config) { c.LocalAddrs = inv.read })

	_, err := r.Resolve(context.Background(), issuer, nil)
	require.ErrorIs(t, err, ErrEgressDenied)
	assert.Zero(t, n.dialCount(), "no dial without a current inventory")
	assert.Zero(t, ep.accepts.Load())
}
