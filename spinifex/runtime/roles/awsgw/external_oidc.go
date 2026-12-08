package awsgw

import (
	"net"
	"net/netip"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
)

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

// externalOIDCConfig denies every control host to external OIDC fetches:
// IP literals as prefixes, names by name and by their dial-time addresses.
func externalOIDCConfig(controlHosts []string) oidcdiscovery.Config {
	var cfg oidcdiscovery.Config
	for _, h := range controlHosts {
		if addr, err := netip.ParseAddr(h); err == nil {
			cfg.Denied = append(cfg.Denied, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		cfg.DeniedHosts = append(cfg.DeniedHosts, h)
	}
	return cfg
}
