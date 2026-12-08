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

	oidc := externalOIDCConfig(hosts)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("203.0.114.7/32"), netip.MustParsePrefix("2606:4700::1/128")}, oidc.Denied)
	assert.Equal(t, []string{"nats.mulga.internal", "node1.mulga.internal"}, oidc.DeniedHosts)
}
