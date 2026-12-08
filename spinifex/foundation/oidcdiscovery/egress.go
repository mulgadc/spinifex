package oidcdiscovery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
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
	addrs, err := r.lookup(ctx, host)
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
	if err := r.checkDeniedHostAddrs(ctx, host, addrs); err != nil {
		return nil, err
	}
	var lastErr error
	for _, a := range addrs {
		conn, err := r.dial(ctx, network, net.JoinHostPort(a.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("%w: %w", ErrUnreachable, lastErr)
}

func (r *Resolver) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr}, nil
	}
	return r.lookupHost(ctx, "ip", host)
}

// checkDeniedHostAddrs refuses addrs when a named platform host resolves to
// any of them. A platform host that does not resolve refuses the fetch too,
// because its addresses cannot be excluded.
func (r *Resolver) checkDeniedHostAddrs(ctx context.Context, host string, addrs []netip.Addr) error {
	for _, name := range r.deniedHosts {
		if _, err := netip.ParseAddr(name); err == nil {
			continue
		}
		platform, err := r.lookupHost(ctx, "ip", name)
		if err != nil {
			return fmt.Errorf("%w: platform host %s does not resolve: %w", ErrEgressDenied, name, err)
		}
		for _, p := range platform {
			if slices.ContainsFunc(addrs, func(a netip.Addr) bool { return a.Unmap() == p.Unmap() }) {
				return fmt.Errorf("%w: %s resolves to platform host %s", ErrEgressDenied, host, name)
			}
		}
	}
	return nil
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
