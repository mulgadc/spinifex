// Package oidcdiscovery fetches an external OpenID Connect provider's
// discovery document and signing keys over verified HTTPS, with checked
// egress, bounded responses and no redirects.
package oidcdiscovery

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// ErrUnreachable is returned when an endpoint cannot be resolved, reached or
// read within the deadline. Callers map it to the IdP communication error.
var ErrUnreachable = errors.New("oidcdiscovery: provider endpoint unreachable")

// ErrInvalidMetadata is returned when a reachable, trusted endpoint returns a
// document that does not describe a usable provider for the issuer.
var ErrInvalidMetadata = errors.New("oidcdiscovery: invalid provider metadata")

const (
	defaultTimeout       = 5 * time.Second
	defaultMaxDiscovery  = 64 << 10
	defaultMaxKeySet     = 256 << 10
	discoveryPathSuffix  = "/.well-known/openid-configuration"
	maxResponseHeaderLen = 16 << 10
)

// Config sets the resolver's trust and network dependencies. Zero values
// select the production defaults.
type Config struct {
	// Roots is the platform trust store; nil uses the system roots.
	Roots *x509.CertPool
	// Denied adds platform control prefixes to the built-in non-public ranges.
	Denied []netip.Prefix
	// DeniedHosts names platform control hosts. A fetch to one of them, or to
	// an address one of them resolves to at dial time, is refused.
	DeniedHosts []string
	// LookupNetIP resolves a host name; nil uses net.DefaultResolver.
	LookupNetIP func(ctx context.Context, network, host string) ([]netip.Addr, error)
	// DialContext opens a connection to an already checked IP address and port.
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	// Timeout bounds each fetch, including connection and body read.
	Timeout time.Duration
	// MaxDiscoveryBytes and MaxKeySetBytes bound each response body.
	MaxDiscoveryBytes int64
	MaxKeySetBytes    int64
	// Now is the clock used for certificate validity; nil uses time.Now.
	Now func() time.Time
}

// Resolver fetches and verifies provider metadata. It holds no cache: each
// Resolve reads the current documents.
type Resolver struct {
	roots       *x509.CertPool
	denied      []netip.Prefix
	deniedHosts []string
	lookupHost  func(ctx context.Context, network, host string) ([]netip.Addr, error)
	dial        func(ctx context.Context, network, addr string) (net.Conn, error)
	timeout     time.Duration
	maxDiscover int64
	maxKeySet   int64
	now         func() time.Time
}

// New returns a Resolver for cfg.
func New(cfg Config) *Resolver {
	r := &Resolver{
		roots:       cfg.Roots,
		denied:      append([]netip.Prefix(nil), cfg.Denied...),
		deniedHosts: normalizeHosts(cfg.DeniedHosts),
		lookupHost:  cfg.LookupNetIP,
		dial:        cfg.DialContext,
		timeout:     cfg.Timeout,
		maxDiscover: cfg.MaxDiscoveryBytes,
		maxKeySet:   cfg.MaxKeySetBytes,
		now:         cfg.Now,
	}
	if r.lookupHost == nil {
		r.lookupHost = net.DefaultResolver.LookupNetIP
	}
	if r.dial == nil {
		r.dial = (&net.Dialer{}).DialContext
	}
	if r.timeout <= 0 {
		r.timeout = defaultTimeout
	}
	if r.maxDiscover <= 0 {
		r.maxDiscover = defaultMaxDiscovery
	}
	if r.maxKeySet <= 0 {
		r.maxKeySet = defaultMaxKeySet
	}
	if r.now == nil {
		r.now = time.Now
	}
	return r
}

// Provider is the verified metadata of one issuer.
type Provider struct {
	Issuer       string
	JWKSURI      string
	Keys         []Key
	DiscoveryTLS EndpointTLS
	KeySetTLS    EndpointTLS
}

// Resolve fetches the issuer's discovery document, requires its issuer to
// equal issuer exactly, then fetches and parses the keys at its jwks_uri.
// Each endpoint is verified on its own with the registered thumbprints.
func (r *Resolver) Resolve(ctx context.Context, issuer string, thumbprints []string) (*Provider, error) {
	discoveryURL, err := discoveryURLFor(issuer)
	if err != nil {
		return nil, err
	}
	pins := normalizeThumbprints(thumbprints)

	body, discoveryTLS, err := r.fetch(ctx, discoveryURL, pins, r.maxDiscover)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("%w: discovery document: %w", ErrInvalidMetadata, err)
	}
	if doc.Issuer != issuer {
		return nil, fmt.Errorf("%w: discovery issuer %q does not equal %q", ErrInvalidMetadata, doc.Issuer, issuer)
	}
	jwksURL, err := httpsURL(doc.JWKSURI)
	if err != nil {
		return nil, fmt.Errorf("%w: jwks_uri: %w", ErrInvalidMetadata, err)
	}

	body, keySetTLS, err := r.fetch(ctx, jwksURL, pins, r.maxKeySet)
	if err != nil {
		return nil, err
	}
	keys, err := parseKeySet(body)
	if err != nil {
		return nil, err
	}
	return &Provider{
		Issuer:       issuer,
		JWKSURI:      jwksURL.String(),
		Keys:         keys,
		DiscoveryTLS: discoveryTLS,
		KeySetTLS:    keySetTLS,
	}, nil
}

func discoveryURLFor(issuer string) (*url.URL, error) {
	u, err := httpsURL(issuer)
	if err != nil {
		return nil, fmt.Errorf("%w: issuer: %w", ErrInvalidMetadata, err)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%w: issuer has a query or fragment", ErrInvalidMetadata)
	}
	d := *u
	d.Path = strings.TrimRight(u.Path, "/") + discoveryPathSuffix
	d.RawPath = ""
	return &d, nil
}

func httpsURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return nil, fmt.Errorf("%q is not an https URL with a host and no user info", raw)
	}
	return u, nil
}

// fetch performs one GET on a client built for this endpoint, so the
// certificate check binds to the endpoint's own host name.
func (r *Resolver) fetch(ctx context.Context, u *url.URL, pins []string, limit int64) ([]byte, EndpointTLS, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	verifier := &endpointVerifier{host: u.Hostname(), roots: r.roots, thumbprints: pins, now: r.now}
	transport := &http.Transport{
		// No environment proxy: the checked dial is the only route out.
		Proxy:       nil,
		DialContext: r.guardedDial,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: u.Hostname(),
			// Verification is done in VerifyConnection, which applies the
			// platform roots first and the thumbprint fallback second.
			InsecureSkipVerify: true, //nolint:gosec // VerifyConnection performs full chain, time and host checks.
			VerifyConnection:   verifier.verify,
		},
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: maxResponseHeaderLen,
		TLSHandshakeTimeout:    r.timeout,
		ResponseHeaderTimeout:  r.timeout,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, EndpointTLS{}, fmt.Errorf("%w: %w", ErrInvalidMetadata, err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, EndpointTLS{}, classifyTransportError(u, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode >= http.StatusInternalServerError {
			return nil, EndpointTLS{}, fmt.Errorf("%w: %s returned %d", ErrUnreachable, u.Host, resp.StatusCode)
		}
		return nil, EndpointTLS{}, fmt.Errorf("%w: %s returned %d", ErrInvalidMetadata, u.Host, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, EndpointTLS{}, fmt.Errorf("%w: read %s: %w", ErrUnreachable, u.Host, err)
	}
	if int64(len(body)) > limit {
		return nil, EndpointTLS{}, fmt.Errorf("%w: %s response exceeds %d bytes", ErrInvalidMetadata, u.Host, limit)
	}
	return body, verifier.result, nil
}

// classifyTransportError keeps trust and egress refusals distinct from an
// endpoint that cannot be reached.
func classifyTransportError(u *url.URL, err error) error {
	switch {
	case errors.Is(err, ErrEgressDenied), errors.Is(err, ErrUntrusted), errors.Is(err, ErrUnreachable):
		return fmt.Errorf("%s: %w", u.Host, err)
	default:
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			return fmt.Errorf("%w: %s: %w", ErrUntrusted, u.Host, err)
		}
		return fmt.Errorf("%w: %s: %w", ErrUnreachable, u.Host, err)
	}
}
