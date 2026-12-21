//go:build hostedlab

package oidcdiscovery

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/mulgadc/bluebottle/pkg/tlsconfig"
)

// LabRoute pins one issuer host name and port to one destination. It exists
// only in the hostedlab build. An IP literal request never matches it.
type LabRoute struct {
	Host string
	Port uint16
	Dest netip.AddrPort
}

type labConfig struct {
	// LabRoute is the optional lab destination for one exact issuer host.
	LabRoute *LabRoute
	// LabOnly refuses every destination except LabRoute.
	LabOnly bool
}

type labRoute struct {
	set  bool
	only bool
	host string
	port string
	dest netip.AddrPort
}

func newLabRoute(c labConfig) labRoute {
	if c.LabRoute == nil {
		return labRoute{only: c.LabOnly}
	}
	return labRoute{set: true, only: c.LabOnly, host: NormalizeHost(c.LabRoute.Host),
		port: strconv.Itoa(int(c.LabRoute.Port)), dest: c.LabRoute.Dest}
}

// labDestination pins the exact lab host name and port. The pinned address
// skips only the public-range check; control prefixes, control hosts and
// local interface addresses still refuse it.
func (r *Resolver) labDestination(host, port string) ([]netip.Addr, string, bool, error) {
	_, literal := netip.ParseAddr(host)
	if !r.lab.set || port != r.lab.port || literal == nil || NormalizeHost(host) != r.lab.host {
		if r.lab.only {
			return nil, port, false, fmt.Errorf("%w: %s is not the lab issuer", ErrEgressDenied, host)
		}
		return nil, port, false, nil
	}
	a := r.lab.dest.Addr().Unmap()
	if !a.IsGlobalUnicast() || slices.ContainsFunc(r.denied, func(p netip.Prefix) bool { return p.Contains(a) }) {
		return nil, port, false, fmt.Errorf("%w: lab destination %s is not permitted", ErrEgressDenied, a)
	}
	return []netip.Addr{a}, strconv.Itoa(int(r.lab.dest.Port())), true, nil
}

// LabClient returns an HTTPS client for issuer endpoints. It uses the checked
// dial, the resolver roots, TLS 1.3 and the request host name for SNI.
func (r *Resolver) LabClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy:       nil,
			DialContext: r.guardedDial,
			TLSClientConfig: &tls.Config{
				RootCAs: r.roots, MinVersion: tls.VersionTLS13, CurvePreferences: tlsconfig.Curves,
			},
			TLSHandshakeTimeout: r.timeout,
		},
	}
}
