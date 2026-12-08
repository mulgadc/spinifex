package awsgw

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
)

func TestExternalOIDCControlHosts(t *testing.T) {
	node := config.Config{Host: "Node1.Mulga.Internal.", AdvertiseIP: "203.0.114.7"}
	node.Daemon.Host = "0.0.0.0:4432"
	node.NATS.Host = "nats.mulga.internal:4222"
	node.Predastore.Host = "[2606:4700::1]:8443"
	node.AWSGW.Host = "203.0.114.7:9999"
	cfg := &config.ClusterConfig{Nodes: map[string]config.Config{"node1": node}}

	hosts := externalOIDCControlHosts(cfg)
	assert.Equal(t, []string{"203.0.114.7", "2606:4700::1", "nats.mulga.internal", "node1.mulga.internal"}, hosts,
		"names and IPs without ports, deduplicated, with the unspecified bind address dropped")

	hostAddrs := externalOIDCHostAddrs(cfg)
	assert.Equal(t, map[string][]netip.Addr{
		"node1.mulga.internal": {netip.MustParseAddr("203.0.114.7"), netip.MustParseAddr("2606:4700::1")},
		"nats.mulga.internal":  {netip.MustParseAddr("203.0.114.7"), netip.MustParseAddr("2606:4700::1")},
	}, hostAddrs, "each node name is known at the node's configured addresses")

	named := config.Config{Host: "edge.mulga.internal"}
	assert.Empty(t, externalOIDCHostAddrs(&config.ClusterConfig{Nodes: map[string]config.Config{"edge": named}}),
		"a node with only a name has no configured address")

	oidc := externalOIDCConfig(hosts, hostAddrs, []netip.Addr{netip.MustParseAddr("::ffff:198.51.100.9")})
	assert.Equal(t, []netip.Prefix{
		netip.MustParsePrefix("198.51.100.9/32"),
		netip.MustParsePrefix("203.0.114.7/32"),
		netip.MustParsePrefix("2606:4700::1/128"),
	}, oidc.Denied, "interface addresses join the configured control addresses")
	assert.Equal(t, []string{"nats.mulga.internal", "node1.mulga.internal"}, oidc.DeniedHosts)
	assert.Equal(t, hostAddrs, oidc.DeniedHostAddrs)
}
