package awsgw

import (
	"net"
	"net/netip"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	stsdomain "github.com/mulgadc/spinifex/spinifex/domains/sts"
	"github.com/mulgadc/spinifex/spinifex/foundation/oidcdiscovery"
)

var (
	_ iamdomain.ExternalOIDCResolver = (*oidcdiscovery.Resolver)(nil)
	_ stsdomain.ExternalOIDCResolver = (*oidcdiscovery.Resolver)(nil)
)

// externalOIDCDenied returns every node address the cluster config names, so
// external OIDC fetches cannot reach a platform host even on a public address.
func externalOIDCDenied(cfg *config.ClusterConfig) []netip.Prefix {
	var out []netip.Prefix
	add := func(hostport string) {
		host := hostport
		if h, _, err := net.SplitHostPort(hostport); err == nil {
			host = h
		}
		addr, err := netip.ParseAddr(host)
		if err != nil {
			return
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	for _, node := range cfg.Nodes {
		add(node.Host)
		add(node.AdvertiseIP)
		add(node.NATS.Host)
		add(node.Predastore.Host)
		add(node.AWSGW.Host)
	}
	return out
}
