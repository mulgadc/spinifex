package awsgw

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
)

// externalOIDCHostRefreshInterval is how often named control hosts are
// resolved again outside the request path.
const externalOIDCHostRefreshInterval = 5 * time.Minute

var (
	_ iamdomain.ExternalOIDCResolver = (*oidcdiscovery.Resolver)(nil)
	_ stsdomain.ExternalOIDCResolver = (*oidcdiscovery.Resolver)(nil)
)

// externalOIDCControlHosts returns every node host the cluster config names,
// as IP literals or host names without ports. It reads no network state.
func externalOIDCControlHosts(cfg *config.ClusterConfig) []string {
	var out []string
	add := func(hostport string) {
		host := hostport
		if h, _, err := net.SplitHostPort(hostport); err == nil {
			host = h
		}
		host = oidcdiscovery.NormalizeHost(host)
		if host == "" || slices.Contains(out, host) {
			return
		}
		if addr, err := netip.ParseAddr(host); err == nil && addr.IsUnspecified() {
			return
		}
		out = append(out, host)
	}
	for _, node := range cfg.Nodes {
		add(node.Host)
		add(node.AdvertiseIP)
		add(node.Daemon.Host)
		add(node.NATS.Host)
		add(node.Predastore.Host)
		add(node.AWSGW.Host)
	}
	slices.Sort(out)
	return out
}

// externalOIDCHostAddrs maps each control host name to the IP literals that
// its node configures, so a node name has known addresses before it resolves.
func externalOIDCHostAddrs(cfg *config.ClusterConfig) map[string][]netip.Addr {
	out := make(map[string][]netip.Addr)
	for _, node := range cfg.Nodes {
		var names []string
		var addrs []netip.Addr
		for _, hostport := range []string{node.Host, node.AdvertiseIP, node.Daemon.Host,
			node.NATS.Host, node.Predastore.Host, node.AWSGW.Host} {
			host := hostport
			if h, _, err := net.SplitHostPort(hostport); err == nil {
				host = h
			}
			host = oidcdiscovery.NormalizeHost(host)
			if addr, err := netip.ParseAddr(host); err == nil {
				if !addr.IsUnspecified() && !slices.Contains(addrs, addr) {
					addrs = append(addrs, addr)
				}
			} else if host != "" {
				names = append(names, host)
			}
		}
		for _, name := range names {
			for _, addr := range addrs {
				if !slices.Contains(out[name], addr) {
					out[name] = append(out[name], addr)
				}
			}
		}
	}
	return out
}

// externalOIDCConfig denies every control host and local interface address to
// external OIDC fetches: IP literals as prefixes, names by name and by their
// known addresses.
func externalOIDCConfig(controlHosts []string, hostAddrs map[string][]netip.Addr, interfaceAddrs []netip.Addr) oidcdiscovery.Config {
	cfg := oidcdiscovery.Config{DeniedHostAddrs: hostAddrs}
	for _, addr := range interfaceAddrs {
		addr = addr.Unmap()
		cfg.Denied = append(cfg.Denied, netip.PrefixFrom(addr, addr.BitLen()))
	}
	for _, h := range controlHosts {
		if addr, err := netip.ParseAddr(h); err == nil {
			cfg.Denied = append(cfg.Denied, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		cfg.DeniedHosts = append(cfg.DeniedHosts, h)
	}
	return cfg
}

// gatewayInterfaceAddrs returns this host's interface addresses, which a
// gateway that listens on all interfaces serves on.
func gatewayInterfaceAddrs() []netip.Addr {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		slog.Warn("external OIDC: interface addresses unavailable", "err", err)
		return nil
	}
	var out []netip.Addr
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok {
			if addr, ok := netip.AddrFromSlice(ipnet.IP); ok {
				out = append(out, addr.Unmap())
			}
		}
	}
	return out
}

// startExternalOIDCHostRefresh resolves the named control hosts once before
// requests are served, then again in the background until ctx ends.
func startExternalOIDCHostRefresh(ctx context.Context, resolver *oidcdiscovery.Resolver) {
	if err := resolver.RefreshDeniedHosts(ctx); err != nil {
		slog.Warn("external OIDC: a named control host did not resolve; its known addresses stay denied, and a host with none blocks external fetches", "err", err)
	}
	go resolver.RunDeniedHostRefresh(ctx, externalOIDCHostRefreshInterval)
}
