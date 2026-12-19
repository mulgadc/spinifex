package oidcdiscovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// ErrEgressDenied is returned when a provider host resolves to an address the
// gateway must not reach. No connection is opened.
var ErrEgressDenied = errors.New("oidcdiscovery: destination address is not permitted")

// nonPublicPrefixes are the special-purpose ranges that are not globally
// reachable (IANA IPv4 and IPv6 special-purpose registries), plus translation
// prefixes that can carry an embedded private IPv4 address.
var nonPublicPrefixes = mustPrefixes(
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.88.99.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"::/128",
	"::1/128",
	"64:ff9b::/96",
	"64:ff9b:1::/48",
	"100::/64",
	"2001::/23",
	"2001:db8::/32",
	"2002::/16",
	"fc00::/7",
	"fe80::/10",
	"ff00::/8",
)

func mustPrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

// permitted reports whether addr is a public unicast address outside every
// denied prefix. IPv4-mapped IPv6 addresses are checked as IPv4.
func permitted(addr netip.Addr, denied []netip.Prefix) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.Zone() != "" {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	for _, p := range denied {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// guardedDial resolves host, refuses the whole host when any address is not
// permitted, and dials only the checked addresses.
func (r *Resolver) guardedDial(ctx context.Context, network, hostport string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, err
	}
	if slices.Contains(r.deniedHosts, NormalizeHost(host)) {
		return nil, fmt.Errorf("%w: %s is a platform host", ErrEgressDenied, host)
	}
	addrs, port, pinned, err := r.labDestination(host, port)
	if err != nil {
		return nil, err
	}
	if !pinned {
		addrs, err = r.lookup(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("%w: resolve %s: %w", ErrUnreachable, host, err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("%w: %s has no address", ErrUnreachable, host)
		}
		for _, a := range addrs {
			if !permitted(a, r.denied) {
				return nil, fmt.Errorf("%w: %s resolves to %s", ErrEgressDenied, host, a)
			}
		}
	}
	if err := r.checkDeniedHostAddrs(host, addrs); err != nil {
		return nil, err
	}
	var lastErr error
	for _, a := range addrs {
		if err := r.checkLocalAddrs(host, addrs); err != nil {
			return nil, err
		}
		conn, err := r.dial(ctx, network, net.JoinHostPort(a.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("%w: %w", ErrUnreachable, lastErr)
}

// checkLocalAddrs refuses the whole host when any of addrs is a current
// interface address of the gateway, or when those addresses cannot be read.
func (r *Resolver) checkLocalAddrs(host string, addrs []netip.Addr) error {
	local, err := r.localAddrs()
	if err != nil {
		return fmt.Errorf("%w: local interface addresses unavailable: %w", ErrEgressDenied, err)
	}
	for _, a := range addrs {
		a = a.Unmap()
		for _, l := range local {
			if l.Unmap() == a {
				return fmt.Errorf("%w: %s resolves to local address %s", ErrEgressDenied, host, a)
			}
		}
	}
	return nil
}

// interfaceAddrs returns the host's current interface addresses.
func interfaceAddrs() ([]netip.Addr, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok {
			if addr, ok := netip.AddrFromSlice(ipnet.IP); ok {
				out = append(out, addr.Unmap())
			}
		}
	}
	return out, nil
}

func (r *Resolver) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr}, nil
	}
	return r.lookupHost(ctx, "ip", host)
}

// checkDeniedHostAddrs refuses addrs when one of them is a known address of
// a named platform host, or when a named host has no known address, because
// then an alias to it cannot be found. It makes no lookup.
func (r *Resolver) checkDeniedHostAddrs(host string, addrs []netip.Addr) error {
	r.deniedMu.RLock()
	defer r.deniedMu.RUnlock()
	for _, name := range r.deniedHosts {
		if _, err := netip.ParseAddr(name); err == nil {
			continue
		}
		known := r.deniedAddrs[name]
		if len(known) == 0 {
			return fmt.Errorf("%w: platform host %s has no known address", ErrEgressDenied, name)
		}
		for _, a := range addrs {
			if slices.Contains(known, a.Unmap()) {
				return fmt.Errorf("%w: %s resolves to platform host %s", ErrEgressDenied, host, name)
			}
		}
	}
	return nil
}

// RefreshDeniedHosts resolves each named platform host. A lookup that works
// replaces the host's known addresses; a lookup that fails keeps them, and the
// error names each host that did not resolve.
func (r *Resolver) RefreshDeniedHosts(ctx context.Context) error {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, name := range r.deniedHosts {
		if _, err := netip.ParseAddr(name); err == nil {
			continue
		}
		wg.Go(func() {
			lctx, cancel := context.WithTimeout(ctx, r.timeout)
			defer cancel()
			addrs, err := r.lookupHost(lctx, "ip", name)
			if err == nil && len(addrs) == 0 {
				err = errors.New("no address")
			}
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("platform host %s: %w", name, err))
				mu.Unlock()
				return
			}
			unmapped := make([]netip.Addr, 0, len(addrs))
			for _, a := range addrs {
				unmapped = append(unmapped, a.Unmap())
			}
			r.deniedMu.Lock()
			r.deniedAddrs[name] = unmapped
			r.deniedMu.Unlock()
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// knownHostAddrs copies configured host addresses with names normalised.
func knownHostAddrs(configured map[string][]netip.Addr) map[string][]netip.Addr {
	out := make(map[string][]netip.Addr, len(configured))
	for name, addrs := range configured {
		key := NormalizeHost(name)
		for _, a := range addrs {
			out[key] = append(out[key], a.Unmap())
		}
	}
	return out
}

// RunDeniedHostRefresh repeats RefreshDeniedHosts every interval until ctx
// ends, so a platform host that moves is denied at its new address.
func (r *Resolver) RunDeniedHostRefresh(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.RefreshDeniedHosts(ctx); err != nil {
				slog.Warn("oidcdiscovery: platform host refresh kept the known addresses", "err", err)
			}
		}
	}
}

// LogHost returns the host name of raw for a log field, or "" when raw does
// not parse. It never returns user info, a path or a query.
func LogHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// NormalizeHost returns host in the form used to compare platform hosts:
// lower case without a trailing dot, and IP literals in canonical form.
func NormalizeHost(host string) string {
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return host
}

func normalizeHosts(hosts []string) []string {
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if h = NormalizeHost(h); h != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}
