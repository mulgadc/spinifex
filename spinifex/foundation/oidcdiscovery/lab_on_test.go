//go:build hostedlab

package oidcdiscovery

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var labDest = netip.MustParseAddrPort("10.9.9.9:443")

// labResolver records each dialled address and resolves every name to a
// private address, so only the pinned route can pass the egress checks.
func labResolver(t *testing.T, mutate func(*Config)) (*Resolver, *[]string) {
	t.Helper()
	var dialled []string
	cfg := Config{
		LookupNetIP: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{labDest.Addr()}, nil
		},
		DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
			dialled = append(dialled, addr)
			return nil, errors.New("test dial")
		},
		LocalAddrs: func() ([]netip.Addr, error) { return nil, nil },
	}
	cfg.LabRoute = &LabRoute{Host: "Dex.Lab.Test", Port: 443, Dest: labDest}
	if mutate != nil {
		mutate(&cfg)
	}
	return New(cfg), &dialled
}

func TestLabRoute_PinsOnlyTheExactHostAndPort(t *testing.T) {
	r, dialled := labResolver(t, nil)
	_, err := r.guardedDial(t.Context(), "tcp", "dex.lab.test:443")
	require.ErrorContains(t, err, "test dial")
	assert.Equal(t, []string{"10.9.9.9:443"}, *dialled)

	for _, target := range []string{"dex.lab.test:8443", "other.lab.test:443", "10.9.9.9:443", "[::ffff:10.9.9.9]:443"} {
		_, err := r.guardedDial(t.Context(), "tcp", target)
		require.ErrorIs(t, err, ErrEgressDenied, target)
	}
	assert.Len(t, *dialled, 1, "no refused target reaches the dialer")
}

func TestLabRoute_KeepsControlAndLocalChecks(t *testing.T) {
	cases := map[string]func(*Config){
		"denied prefix": func(c *Config) { c.Denied = []netip.Prefix{netip.MustParsePrefix("10.9.9.0/24")} },
		"control host": func(c *Config) {
			c.DeniedHosts = []string{"node1.internal"}
			c.DeniedHostAddrs = map[string][]netip.Addr{"node1.internal": {labDest.Addr()}}
		},
		"local address": func(c *Config) {
			c.LocalAddrs = func() ([]netip.Addr, error) { return []netip.Addr{labDest.Addr()}, nil }
		},
		"loopback destination": func(c *Config) {
			c.LabRoute.Dest = netip.MustParseAddrPort("127.0.0.1:443")
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r, dialled := labResolver(t, mutate)
			_, err := r.guardedDial(t.Context(), "tcp", "dex.lab.test:443")
			require.ErrorIs(t, err, ErrEgressDenied)
			assert.Empty(t, *dialled)
		})
	}
}

func TestLabRoute_LabOnlyRefusesEveryOtherHost(t *testing.T) {
	r, dialled := labResolver(t, func(c *Config) {
		c.LabOnly = true
		c.LookupNetIP = func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		}
	})
	_, err := r.guardedDial(t.Context(), "tcp", "public.example.test:443")
	require.ErrorIs(t, err, ErrEgressDenied)
	assert.Empty(t, *dialled)
}

// The lab client sends the token request to the pinned address with the
// issuer host name as SNI, and verifies the server certificate for it.
func TestLabClient_ExchangeUsesThePinnedRouteAndTLS13(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "example.com", r.TLS.ServerName)
		assert.Equal(t, uint16(0x0304), r.TLS.Version)
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.StartTLS()
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	var dialled []string
	cfg := Config{
		Roots: roots,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialled = append(dialled, addr)
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
		LocalAddrs: func() ([]netip.Addr, error) { return nil, nil },
	}
	cfg.LabRoute = &LabRoute{Host: "example.com", Port: 443, Dest: labDest}
	cfg.LabOnly = true
	client := New(cfg).LabClient()

	resp, err := client.Post("https://example.com/dex/token", "application/x-www-form-urlencoded", nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.Equal(t, []string{"10.9.9.9:443"}, dialled)

	_, err = client.Post("https://other.example.com/dex/token", "application/x-www-form-urlencoded", nil)
	require.ErrorIs(t, err, ErrEgressDenied)
	assert.Len(t, dialled, 1)
}
