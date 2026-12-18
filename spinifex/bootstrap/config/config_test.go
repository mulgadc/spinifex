package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resetViper(t *testing.T) {
	t.Cleanup(func() { viper.Reset() })
}

func TestLoadConfig_ValidTOMLFile(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
version = "1.0"
epoch = 1
node = "node1"

[nodes.node1]
node = "node1"
region = "us-east-1"
az = "us-east-1a"
[nodes.node1.daemon]
host = "127.0.0.1:8080"

[nodes.node1.nats]
host = "127.0.0.1:4222"

[nodes.node1.nats.acl]
token = "nats_testtoken"

[nodes.node1.predastore]
host = "127.0.0.1:8443"
bucket = "predastore"
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, uint64(1), cfg.Epoch)
	assert.Equal(t, "node1", cfg.Node)
	assert.Equal(t, "1.0", cfg.Version)

	node, ok := cfg.Nodes["node1"]
	require.True(t, ok, "node1 should exist in Nodes map")
	assert.Equal(t, "us-east-1", node.Region)
	assert.Equal(t, "us-east-1a", node.AZ)
	assert.Equal(t, "127.0.0.1:8080", node.Daemon.Host)
	assert.Equal(t, "127.0.0.1:4222", node.NATS.Host)
	assert.Equal(t, "nats_testtoken", node.NATS.ACL.Token)
	assert.Equal(t, "127.0.0.1:8443", node.Predastore.Host)
	assert.Equal(t, "predastore", node.Predastore.Bucket)
}

func TestLoadConfig_MultipleNodes(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
epoch = 2
node = "leader"
version = "2.0"

[nodes.leader]
region = "us-east-1"

[nodes.follower]
region = "us-west-2"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Len(t, cfg.Nodes, 2)
	assert.Equal(t, "us-east-1", cfg.Nodes["leader"].Region)
	assert.Equal(t, "us-west-2", cfg.Nodes["follower"].Region)
}

func TestLoadConfig_EmptyConfigPath(t *testing.T) {
	resetViper(t)
	cfg, err := LoadConfig("")
	require.NoError(t, err)
	require.NotNil(t, cfg)
	// All zero values
	assert.Equal(t, uint64(0), cfg.Epoch)
	assert.Empty(t, cfg.Node)
}

func TestLoadConfig_AWSDefaults(t *testing.T) {
	resetViper(t)
	cfg, err := LoadConfig("")
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, DefaultAWSRegion, cfg.AWS.Region)
	assert.Equal(t, DefaultAWSServicesDomain, cfg.AWS.ServicesDomain)
}

func TestLoadConfig_AWSOverride(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[aws]
region = "ap-southeast-2"
services_domain = "dev.local"

[nodes.n1]
region = "ap-southeast-2"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, "ap-southeast-2", cfg.AWS.Region)
	assert.Equal(t, "dev.local", cfg.AWS.ServicesDomain)
}

// TestLoadConfig_AWSServicesDomain_LegacyFallback pins the upgrade path: a
// deployed cluster's config still carries the legacy internal_suffix key, and
// its gateway cert SANs were built from that exact value, so LoadConfig must
// read it rather than silently falling through to DefaultAWSServicesDomain.
func TestLoadConfig_AWSServicesDomain_LegacyFallback(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[aws]
internal_suffix = "spinifex.internal"

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, "spinifex.internal", cfg.AWS.ServicesDomain)
	assert.NotEqual(t, DefaultAWSServicesDomain, cfg.AWS.ServicesDomain)
}

// TestLoadConfig_AWSServicesDomain_PrecedesLegacy confirms that when both keys
// are set, the new services_domain key wins over the legacy internal_suffix.
func TestLoadConfig_AWSServicesDomain_PrecedesLegacy(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[aws]
services_domain = "new.internal"
internal_suffix = "spinifex.internal"

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, "new.internal", cfg.AWS.ServicesDomain)
}

func TestLoadConfig_NonexistentFile(t *testing.T) {
	resetViper(t)
	cfg, err := LoadConfig("/tmp/nonexistent-spinifex-config-test-12345.toml")
	// Not an error - falls through to defaults
	require.NoError(t, err)
	require.NotNil(t, cfg)
}

func TestLoadConfig_MalformedTOML(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.toml")
	require.NoError(t, os.WriteFile(path, []byte("this is not valid toml {{{"), 0600))

	cfg, err := LoadConfig(path)
	assert.Error(t, err)
	assert.Nil(t, cfg)
	assert.Contains(t, err.Error(), "error reading config file")
}

func TestLoadConfig_PartialConfig(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "partial.toml")
	require.NoError(t, os.WriteFile(path, []byte(`node = "partial-node"
epoch = 5
`), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, "partial-node", cfg.Node)
	assert.Equal(t, uint64(5), cfg.Epoch)
	assert.Empty(t, cfg.Version)
	assert.Nil(t, cfg.Nodes)
}

func TestLoadConfig_EnvVarOverrideWithFile(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	// Viper's AutomaticEnv only works for keys Viper already knows about
	// (from a config file or explicit BindEnv). Provide a minimal config
	// so Viper registers the "epoch" key, then override via env.
	require.NoError(t, os.WriteFile(path, []byte(`epoch = 1
node = "file-node"
`), 0600))

	t.Setenv("SPINIFEX_NODE", "env-node")

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	// Env vars override file values for keys Viper knows about
	assert.Equal(t, "env-node", cfg.Node)
}

func TestLoadConfig_NestedStructParsing(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "nested.toml")

	toml := `
node = "n1"

[nodes.n1]
region = "ap-southeast-2"

[nodes.n1.daemon]
host = "0.0.0.0:8080"
tlskey = "server.key"
tlscert = "server.pem"

[nodes.n1.nats]
host = "0.0.0.0:4222"

[nodes.n1.nats.acl]
token = "secret-token"

[nodes.n1.nats.sub]
subject = "test-subject"

[nodes.n1.predastore]
host = "0.0.0.0:8443"
bucket = "mybucket"
region = "ap-southeast-2"
accesskey = "AK"
secretkey = "SK"
base_dir = "/data"
host_id = 1

[nodes.n1.awsgw]
host = "0.0.0.0:9999"
debug = true
expected_nodes = 3
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	n := cfg.Nodes["n1"]
	assert.Equal(t, "0.0.0.0:8080", n.Daemon.Host)
	assert.Equal(t, "server.key", n.Daemon.TLSKey)
	assert.Equal(t, "server.pem", n.Daemon.TLSCert)
	assert.Equal(t, "0.0.0.0:4222", n.NATS.Host)
	assert.Equal(t, "secret-token", n.NATS.ACL.Token)
	assert.Equal(t, "test-subject", n.NATS.Sub.Subject)
	assert.Equal(t, "127.0.0.1:8443", n.Predastore.Host) // 0.0.0.0 normalized to loopback
	assert.Equal(t, "mybucket", n.Predastore.Bucket)
	assert.Equal(t, "AK", n.Predastore.AccessKey)
	assert.Equal(t, "/data", n.Predastore.BaseDir)
	assert.Equal(t, 1, n.Predastore.HostID)
	assert.Equal(t, "0.0.0.0:9999", n.AWSGW.Host)
	assert.True(t, n.AWSGW.Debug)
	assert.Equal(t, 3, n.AWSGW.ExpectedNodes)
}

// Tests for HasService / GetServices

func TestSplitNameserverService(t *testing.T) {
	for name, tc := range map[string]struct {
		in    []string
		rest  []string
		named bool
	}{
		"absent":                    {[]string{"nats", "daemon"}, []string{"nats", "daemon"}, false},
		"alone keeps every service": {[]string{"northstar"}, nil, true},
		"among others":              {[]string{"nats", " Northstar ", "daemon"}, []string{"nats", "daemon"}, true},
		"empty":                     {nil, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			rest, named := SplitNameserverService(tc.in)
			assert.Equal(t, tc.rest, rest)
			assert.Equal(t, tc.named, named)
		})
	}
	rest, _ := SplitNameserverService([]string{"northstar"})
	assert.Equal(t, AllServices, Config{Services: rest}.GetServices(), "northstar alone must not narrow the node's services")
}

func TestHasService(t *testing.T) {
	tests := []struct {
		name     string
		services []string
		query    string
		want     bool
	}{
		{"explicit list, member", []string{"nats", "daemon"}, "nats", true},
		{"explicit list, second member", []string{"nats", "daemon"}, "daemon", true},
		{"explicit list, non-member", []string{"nats", "daemon"}, "predastore", false},
		{"explicit list, queried name unknown", []string{"nats"}, "unknown", false},
		// A typo in the configured list ("natz") must not satisfy a query for
		// the real service name — Contains is name-exact, no fuzzy match.
		{"explicit list with typo entry", []string{"natz"}, "nats", false},
		{"nil list defaults to AllServices", nil, "viperblock", true},
		{"empty list defaults to AllServices", []string{}, "ui", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Config{Services: tt.services}
			assert.Equal(t, tt.want, c.HasService(tt.query))
		})
	}

	// Sanity: empty list grants every documented service.
	empty := Config{}
	for _, svc := range AllServices {
		assert.True(t, empty.HasService(svc), "empty list must include %q", svc)
	}
}

func TestGetServices(t *testing.T) {
	tests := []struct {
		name     string
		services []string
		want     []string
	}{
		{"nil defaults to AllServices", nil, AllServices},
		{"empty defaults to AllServices", []string{}, AllServices},
		{"explicit list returned as-is", []string{"nats", "predastore"}, []string{"nats", "predastore"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Config{Services: tt.services}
			assert.Equal(t, tt.want, c.GetServices())
		})
	}
}

func TestGetServicesFollowsEBSProvider(t *testing.T) {
	ocibsd := Config{EBS: EBSConfig{Provider: EBSProviderOCIBSD}}
	assert.Equal(t, []string{"nats", "predastore", "ocibsd", "daemon", "awsgw", "vpcd", "ui"}, ocibsd.GetServices())
	assert.False(t, ocibsd.HasService("viperblock"), "an ocibsd node does not run viperblock")
	assert.True(t, ocibsd.HasService("ocibsd"))
	assert.Equal(t, []string{"nats", "predastore", "viperblock", "daemon", "awsgw", "vpcd", "ui"}, AllServices, "the default list itself is untouched")

	qemunbd := Config{EBS: EBSConfig{Provider: EBSProviderQEMUNBD}}
	assert.Equal(t, AllServices, qemunbd.GetServices(), "a qemunbd node keeps the default list")

	viperblockd := Config{EBS: EBSConfig{Provider: EBSProviderViperblockd}}
	assert.Equal(t, AllServices, viperblockd.GetServices())
	assert.True(t, viperblockd.HasService("viperblock"))
	assert.Equal(t, AllServices, Config{}.GetServices(), "an unset provider is viperblockd")
	embedded := Config{EBS: EBSConfig{Provider: EBSProviderEmbedded}}
	assert.Equal(t, AllServices, embedded.GetServices(), "an unsupported provider keeps the defaults")

	cluster := ClusterConfig{Node: "n1", Nodes: map[string]Config{"n1": ocibsd, "n2": {}}}
	assert.Equal(t, ocibsd.GetServices(), cluster.NodeServices("n2"), "a peer stanza without a provider takes the local node's")
}

// Tests for NodeBaseDir

func TestNodeBaseDir_HappyPath(t *testing.T) {
	cc := &ClusterConfig{
		Node: "node1",
		Nodes: map[string]Config{
			"node1": {BaseDir: "/data/node1"},
		},
	}
	assert.Equal(t, "/data/node1", cc.NodeBaseDir())
}

func TestNodeBaseDir_NilConfig(t *testing.T) {
	var cc *ClusterConfig
	assert.Empty(t, cc.NodeBaseDir())
}

func TestNodeBaseDir_EmptyNode(t *testing.T) {
	cc := &ClusterConfig{
		Node: "",
		Nodes: map[string]Config{
			"node1": {BaseDir: "/data/node1"},
		},
	}
	assert.Empty(t, cc.NodeBaseDir())
}

func TestNodeBaseDir_NodeNotInMap(t *testing.T) {
	cc := &ClusterConfig{
		Node: "missing",
		Nodes: map[string]Config{
			"node1": {BaseDir: "/data/node1"},
		},
	}
	assert.Empty(t, cc.NodeBaseDir())
}

func TestNodeBaseDir_EmptyBaseDir(t *testing.T) {
	cc := &ClusterConfig{
		Node: "node1",
		Nodes: map[string]Config{
			"node1": {BaseDir: ""},
		},
	}
	assert.Empty(t, cc.NodeBaseDir())
}

// Tests for NetworkConfig (external pools)

func TestLoadConfig_NetworkExternalPools(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[network]
external_mode = "pool"

[[network.external_pools]]
name = "wan"
range_start = "192.168.1.150"
range_end = "192.168.1.250"
gateway = "192.168.1.1"
prefix_len = 24

[[network.external_pools]]
name = "overflow"
range_start = "10.0.0.2"
range_end = "10.0.0.254"
gateway = "10.0.0.1"
prefix_len = 24
region = "us-east-1"
az = "us-east-1a"

[nodes.n1]
region = "us-east-1"

[nodes.n1.vpcd]
ovn_nb_addr = "tcp:127.0.0.1:6641"
external_interface = "enp0s3"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	assert.Equal(t, "pool", cfg.Network.ExternalMode)
	require.Len(t, cfg.Network.ExternalPools, 2)

	wan := cfg.Network.ExternalPools[0]
	assert.Equal(t, "wan", wan.Name)
	assert.Equal(t, "192.168.1.150", wan.RangeStart)
	assert.Equal(t, "192.168.1.250", wan.RangeEnd)
	assert.Equal(t, "192.168.1.1", wan.Gateway)
	assert.Equal(t, 24, wan.PrefixLen)
	assert.Empty(t, wan.Region)
	assert.Empty(t, wan.AZ)

	overflow := cfg.Network.ExternalPools[1]
	assert.Equal(t, "overflow", overflow.Name)
	assert.Equal(t, "us-east-1", overflow.Region)
	assert.Equal(t, "us-east-1a", overflow.AZ)

	n := cfg.Nodes["n1"]
	assert.Equal(t, "enp0s3", n.VPCD.ExternalInterface)
}

func TestLoadConfig_NetworkIPSecEnabledDefaultsTrue(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	// No [network] block at all — IPSec must default to true so AWS-parity
	// edge deployments encrypt intra-AZ Geneve without operator opt-in.
	toml := `
node = "n1"

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.True(t, cfg.Network.IPSecEnabled, "default")
}

func TestLoadConfig_NetworkIPSecEnabledExplicitFalse(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	// Operator escape hatch for trusted single-rack lab deployments.
	toml := `
node = "n1"

[network]
ipsec_enabled = false

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.False(t, cfg.Network.IPSecEnabled)
}

func TestLoadConfig_NetworkPoolDHCPSourceAccepted(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[network]
external_mode = "pool"

[[network.external_pools]]
name = "wan"
source = "dhcp"
bind_bridge = "br-wan"
gateway = "192.168.1.1"
prefix_len = 24

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.Len(t, cfg.Network.ExternalPools, 1)
	assert.Equal(t, "dhcp", cfg.Network.ExternalPools[0].Source)
	assert.Equal(t, "br-wan", cfg.Network.ExternalPools[0].BindBridge)
}

func TestLoadConfig_NetworkPoolDHCPSourceRequiresBindBridge(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[network]
external_mode = "pool"

[[network.external_pools]]
name = "wan"
source = "dhcp"
gateway = "192.168.1.1"
prefix_len = 24

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.Contains(t, err.Error(), "bind_bridge")
}

func TestLoadConfig_NetworkPoolDHCPRejectsRange(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[network]
external_mode = "pool"

[[network.external_pools]]
name = "wan"
source = "dhcp"
bind_bridge = "br-wan"
range_start = "192.168.1.150"
range_end = "192.168.1.200"

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.Contains(t, err.Error(), "range_start")
}

func TestLoadConfig_NetworkPoolUnknownSourceRejected(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[network]
external_mode = "pool"

[[network.external_pools]]
name = "wan"
source = "magic"
gateway = "192.168.1.1"
prefix_len = 24

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.Contains(t, err.Error(), "source=")
	assert.Contains(t, err.Error(), "magic")
}

func TestLoadConfig_ExternalDHCPRejected(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[network]
external_mode = "pool"
external_dhcp = true

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.Contains(t, err.Error(), "external_dhcp")
}

func TestLoadConfig_DhcpBindBridgeRejected(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[nodes.n1.vpcd]
dhcp_bind_bridge = "br-wan"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.Contains(t, err.Error(), "dhcp_bind_bridge")
}

func TestLoadConfig_PoolRangeOutsideCIDR(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[network]
external_mode = "pool"

[[network.external_pools]]
name = "wan"
range_start = "10.99.0.10"
range_end = "10.99.0.50"
gateway = "192.168.1.1"
prefix_len = 24

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.Contains(t, err.Error(), "not inside")
}

func TestLoadConfig_PoolsOverlap(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[network]
external_mode = "pool"

[[network.external_pools]]
name = "a"
range_start = "192.168.1.10"
range_end = "192.168.1.50"
gateway = "192.168.1.1"
prefix_len = 24

[[network.external_pools]]
name = "b"
range_start = "192.168.1.40"
range_end = "192.168.1.80"
gateway = "192.168.1.1"
prefix_len = 24

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.Error(t, err)
	assert.Nil(t, cfg)
	assert.Contains(t, err.Error(), "overlaps")
}

func TestLoadConfig_NetworkDisabledByDefault(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	require.NoError(t, os.WriteFile(path, []byte(`node = "n1"`), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	assert.Empty(t, cfg.Network.ExternalMode)
	assert.Empty(t, cfg.Network.ExternalPools)
}

func TestLoadConfig_ExternalInterfacePerNode(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[nodes.n1.vpcd]
external_interface = "eth1"

[nodes.n2.vpcd]
external_interface = "eno2"

[nodes.n3.vpcd]
external_interface = "enp3s0"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	assert.Equal(t, "eth1", cfg.Nodes["n1"].VPCD.ExternalInterface)
	assert.Equal(t, "eno2", cfg.Nodes["n2"].VPCD.ExternalInterface)
	assert.Equal(t, "enp3s0", cfg.Nodes["n3"].VPCD.ExternalInterface)
}

// Tests for ViperblockConfig

func TestLoadConfig_ViperblockShardWAL_Explicit(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[nodes.n1]
region = "us-east-1"

[nodes.n1.viperblock]
shardwal = false
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	n := cfg.Nodes["n1"]
	require.NotNil(t, n.Viperblock.ShardWAL, "ShardWAL should be set when explicitly configured")
	assert.False(t, *n.Viperblock.ShardWAL)
}

func TestLoadConfig_ViperblockShardWAL_DefaultNil(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	n := cfg.Nodes["n1"]
	assert.Nil(t, n.Viperblock.ShardWAL, "ShardWAL should be nil when not configured (defaults to false in service)")
}

func TestLoadConfig_ViperblockShardWAL_True(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[nodes.n1]
region = "us-east-1"

[nodes.n1.viperblock]
shardwal = true
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	n := cfg.Nodes["n1"]
	require.NotNil(t, n.Viperblock.ShardWAL)
	assert.True(t, *n.Viperblock.ShardWAL)
}

func TestLoadConfig_ViperblockGCEnabled_DefaultNil(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[nodes.n1]
region = "us-east-1"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	n := cfg.Nodes["n1"]
	assert.Nil(t, n.Viperblock.GCEnabled, "GCEnabled should be nil when not configured (defaults to false in service)")
}

func TestLoadConfig_ViperblockGCEnabled_True(t *testing.T) {
	resetViper(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "spinifex.toml")

	toml := `
node = "n1"

[nodes.n1]
region = "us-east-1"

[nodes.n1.viperblock]
gc_enabled = true
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	n := cfg.Nodes["n1"]
	require.NotNil(t, n.Viperblock.GCEnabled, "GCEnabled should be set when explicitly configured")
	assert.True(t, *n.Viperblock.GCEnabled)
}

func TestLoadConfig_ViperblockReadCacheIsOptIn(t *testing.T) {
	cases := []struct {
		name, section string
		want          bool
	}{
		{"unset", "", false},
		{"false", "[nodes.n1.viperblock]\nread_cache = false\n", false},
		{"true", "[nodes.n1.viperblock]\nread_cache = true\n", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resetViper(t)
			path := filepath.Join(t.TempDir(), "spinifex.toml")
			toml := "node = \"n1\"\n\n[nodes.n1]\nregion = \"us-east-1\"\n\n" + c.section
			require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

			cfg, err := LoadConfig(path)
			require.NoError(t, err)
			assert.Equal(t, c.want, cfg.Nodes["n1"].Viperblock.ReadCacheEnabled())
		})
	}
}

func TestParseEndpoints(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"empty", "", nil},
		{"single", "tcp:127.0.0.1:6641", []string{"tcp:127.0.0.1:6641"}},
		{"cluster", "tcp:ip1:6641,tcp:ip2:6641,tcp:ip3:6641",
			[]string{"tcp:ip1:6641", "tcp:ip2:6641", "tcp:ip3:6641"}},
		{"whitespace and trailing comma", " tcp:ip1:6641 , tcp:ip2:6641 ,",
			[]string{"tcp:ip1:6641", "tcp:ip2:6641"}},
		{"only commas", ",,", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ParseEndpoints(tc.in))
		})
	}
}

func TestLoadConfig_NATExemptCIDRs(t *testing.T) {
	base := `
node = "n1"

[network]
external_mode = %q
nat_exempt_cidrs = [%s]

[nodes.n1]
region = "us-east-1"

[nodes.n1.vpcd]
ovn_nb_addr = "tcp:127.0.0.1:6641"
`
	write := func(t *testing.T, mode, cidrs string) string {
		t.Helper()
		resetViper(t)
		path := filepath.Join(t.TempDir(), "spinifex.toml")
		require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, base, mode, cidrs), 0600))
		return path
	}

	t.Run("valid in nat mode", func(t *testing.T) {
		cfg, err := LoadConfig(write(t, "nat", `"192.168.1.0/24", "172.16.0.0/12"`))
		require.NoError(t, err)
		assert.Equal(t, []string{"192.168.1.0/24", "172.16.0.0/12"}, cfg.Network.NATExemptCIDRs)
	})

	t.Run("rejected outside nat mode", func(t *testing.T) {
		_, err := LoadConfig(write(t, "pool", `"192.168.1.0/24"`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nat_exempt_cidrs")
	})

	t.Run("invalid CIDR rejected", func(t *testing.T) {
		_, err := LoadConfig(write(t, "nat", `"not-a-cidr"`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not-a-cidr")
	})
}

func TestLoadConfig_DHCPMAC(t *testing.T) {
	base := `
node = "n1"

[network]
external_mode = "pool"

[[network.external_pools]]
name = "wan"
source = %q
%s
%s

[nodes.n1]
region = "us-east-1"

[nodes.n1.vpcd]
ovn_nb_addr = "tcp:127.0.0.1:6641"
`
	write := func(t *testing.T, source, bindBridge, dhcpMAC string) string {
		t.Helper()
		resetViper(t)
		path := filepath.Join(t.TempDir(), "spinifex.toml")
		bb := ""
		if bindBridge != "" {
			bb = fmt.Sprintf("bind_bridge = %q", bindBridge)
		}
		dm := ""
		if dhcpMAC != "" {
			dm = fmt.Sprintf("dhcp_mac = %q", dhcpMAC)
		}
		require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, base, source, bb, dm), 0600))
		return path
	}

	t.Run("interface on dhcp pool", func(t *testing.T) {
		cfg, err := LoadConfig(write(t, "dhcp", "wlan0", "interface"))
		require.NoError(t, err)
		assert.Equal(t, "interface", cfg.Network.ExternalPools[0].DHCPMAC)
	})

	t.Run("unknown value rejected", func(t *testing.T) {
		_, err := LoadConfig(write(t, "dhcp", "wlan0", "random"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dhcp_mac")
	})

	t.Run("rejected on static pool", func(t *testing.T) {
		_, err := LoadConfig(write(t, "static", "", "interface"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `dhcp_mac is only valid with source="dhcp"`)
	})
}

func TestEBSConfig_ResolvedProvider(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty defaults to viperblockd", "", EBSProviderViperblockd},
		{"embedded passes through unresolved", EBSProviderEmbedded, EBSProviderEmbedded},
		{"viperblockd passes through", EBSProviderViperblockd, EBSProviderViperblockd},
		{"qemunbd passes through", EBSProviderQEMUNBD, EBSProviderQEMUNBD},
		{"unknown value passes through unresolved", "bogus", "bogus"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := EBSConfig{Provider: tc.in}
			assert.Equal(t, tc.want, cfg.ResolvedProvider())
		})
	}
}

func TestLoadConfig_EBSProvider_Valid(t *testing.T) {
	base := `
node = "n1"

[nodes.n1]
region = "us-east-1"
%s
`
	cases := []struct {
		name         string
		section      string
		wantResolved string
	}{
		{"unset defaults to viperblockd", "", EBSProviderViperblockd},
		{"viperblockd explicit", "[nodes.n1.ebs]\nprovider = \"viperblockd\"\n", EBSProviderViperblockd},
		{"qemunbd explicit", "[nodes.n1.ebs]\nprovider = \"qemunbd\"\n", EBSProviderQEMUNBD},
		{"ocibsd explicit", "[nodes.n1.ebs]\nprovider = \"ocibsd\"\n\n[nodes.n1.ebs.oci]\ncompartment_id = \"c\"\navailability_domain = \"ad\"\n", EBSProviderOCIBSD},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetViper(t)
			path := filepath.Join(t.TempDir(), "spinifex.toml")
			require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, base, tc.section), 0600))

			cfg, err := LoadConfig(path)
			require.NoError(t, err)
			assert.Equal(t, tc.wantResolved, cfg.Nodes["n1"].EBS.ResolvedProvider())
		})
	}
}

// A deployed spinifex.toml that still names the removed embedded provider must
// fail loudly at load: starting anyway would migrate the node's volumes to
// ebsmetadata one-way without the operator having asked for it.
func TestLoadConfig_EBSProvider_EmbeddedRejected(t *testing.T) {
	resetViper(t)
	path := filepath.Join(t.TempDir(), "spinifex.toml")
	toml := `
node = "n1"

[nodes.n1]
region = "us-east-1"

[nodes.n1.ebs]
provider = "embedded"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	_, err := LoadConfig(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `provider="embedded" has been removed`)
	assert.Contains(t, err.Error(), `viperblockd`)
}

func TestLoadConfig_EBSProvider_UnknownRejected(t *testing.T) {
	resetViper(t)
	path := filepath.Join(t.TempDir(), "spinifex.toml")
	toml := `
node = "n1"

[nodes.n1]
region = "us-east-1"

[nodes.n1.ebs]
provider = "bogus"
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	_, err := LoadConfig(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `provider="bogus"`)
}

func TestLoadConfig_EBSProvider_SingleProviderPerCluster(t *testing.T) {
	stanza := func(node, provider string) string {
		return fmt.Sprintf("[nodes.%s.ebs]\nprovider = %q\n", node, provider)
	}
	cases := []struct {
		name    string
		ebs     []string
		wantErr string
	}{
		{"all unset", []string{"", "", ""}, ""},
		{"explicit viperblockd beside unset peers", []string{"", stanza("n2", EBSProviderViperblockd), ""}, ""},
		{"explicit qemunbd beside unset peers", []string{stanza("n1", EBSProviderQEMUNBD), "", ""}, ""},
		{"all explicit qemunbd", []string{stanza("n1", EBSProviderQEMUNBD), stanza("n2", EBSProviderQEMUNBD), stanza("n3", EBSProviderQEMUNBD)}, ""},
		{"two explicit providers differ", []string{stanza("n1", EBSProviderQEMUNBD), stanza("n2", EBSProviderViperblockd), ""},
			`[nodes.n1.ebs] provider resolves to "qemunbd" but [nodes.n2.ebs] resolves to "viperblockd"`},
		{"only the third node differs", []string{stanza("n1", EBSProviderViperblockd), stanza("n2", EBSProviderViperblockd), stanza("n3", EBSProviderQEMUNBD)},
			`[nodes.n1.ebs] provider resolves to "viperblockd" but [nodes.n3.ebs] resolves to "qemunbd"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := "node = \"n1\"\n"
			for i, ebs := range tc.ebs {
				body += fmt.Sprintf("\n[nodes.n%d]\nregion = \"us-east-1\"\n%s", i+1, ebs)
			}
			resetViper(t)
			path := filepath.Join(t.TempDir(), "spinifex.toml")
			require.NoError(t, os.WriteFile(path, []byte(body), 0600))

			_, err := LoadConfig(path)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestLoadConfig_EBSOCI(t *testing.T) {
	oci := func(node, compartment, ad, extra string) string {
		return fmt.Sprintf("[nodes.%s.ebs]\nprovider = \"ocibsd\"\n\n[nodes.%s.ebs.oci]\ncompartment_id = %q\navailability_domain = %q\n%s", node, node, compartment, ad, extra)
	}
	const comp, ad = "ocid1.compartment.oc1..a", "Uocm:US-ASHBURN-AD-1"
	cases := []struct {
		name    string
		ebs     []string
		wantErr string
	}{
		{"one node", []string{oci("n1", comp, ad, "")}, ""},
		{"every node agrees, with unset peers", []string{oci("n1", comp, ad, ""), "", oci("n3", comp, ad, "auth = \"instance_principal\"\n")}, ""},
		{"config file credentials", []string{oci("n1", comp, ad, "auth = \"config_file\"\nconfig_file = \"/etc/spinifex/oci/config\"\nconfig_profile = \"SPX\"\n")}, ""},
		{"no compartment", []string{oci("n1", "", ad, "")}, "[nodes.n1.ebs.oci] compartment_id and availability_domain are required"},
		{"no availability domain", []string{oci("n1", comp, "", "")}, "[nodes.n1.ebs.oci] compartment_id and availability_domain are required"},
		{"no table at all", []string{"[nodes.n1.ebs]\nprovider = \"ocibsd\"\n"}, "compartment_id and availability_domain are required"},
		{"unknown auth", []string{oci("n1", comp, ad, "auth = \"api_key\"\n")}, `[nodes.n1.ebs.oci] auth must be "config_file" or "instance_principal", got "api_key"`},
		{"instance principal beside a config file", []string{oci("n1", comp, ad, "auth = \"instance_principal\"\nconfig_file = \"/x\"\n")},
			`config_file/config_profile are not valid with auth="instance_principal"`},
		{"nodes disagree on the AD", []string{oci("n1", comp, ad, ""), oci("n2", comp, "Uocm:US-ASHBURN-AD-2", "")},
			"every node must name the same compartment and availability domain"},
		{"nodes agree on the cluster ID", []string{oci("n1", comp, ad, "cluster_id = \"c1\"\n"), oci("n2", comp, ad, "cluster_id = \"c1\"\n")}, ""},
		{"nodes disagree on the cluster ID", []string{oci("n1", comp, ad, "cluster_id = \"c1\"\n"), oci("n2", comp, ad, "cluster_id = \"c2\"\n")},
			`[nodes.n2.ebs.oci] cluster_id "c2" differs from [nodes.n1.ebs.oci] cluster_id "c1"`},
		{"nodes disagree on the compartment", []string{oci("n1", comp, ad, ""), oci("n2", "ocid1.compartment.oc1..b", ad, "")},
			"every node must name the same compartment and availability domain"},
		{"the table on another provider", []string{"[nodes.n1.ebs]\nprovider = \"viperblockd\"\n\n[nodes.n1.ebs.oci]\ncompartment_id = \"x\"\n"},
			`[nodes.n1.ebs.oci] is only valid with provider = "ocibsd"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := "node = \"n1\"\n"
			for i, ebs := range tc.ebs {
				body += fmt.Sprintf("\n[nodes.n%d]\nregion = \"us-east-1\"\n%s", i+1, ebs)
			}
			resetViper(t)
			path := filepath.Join(t.TempDir(), "spinifex.toml")
			require.NoError(t, os.WriteFile(path, []byte(body), 0600))

			cfg, err := LoadConfig(path)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, EBSProviderOCIBSD, cfg.Nodes["n1"].EBS.ResolvedProvider())
			got := cfg.Nodes["n1"].EBS.OCI
			assert.Equal(t, comp, got.CompartmentID)
			assert.Equal(t, ad, got.AvailabilityDomain)
		})
	}
}

func TestEBSConfig_ResolvedTunablesDefault(t *testing.T) {
	var c EBSConfig
	assert.Equal(t, DefaultNBDKitThreads, c.ResolvedThreads())
	assert.Equal(t, DefaultCacheSizeMB, c.ResolvedCacheSizeMB())
}

func TestEBSConfig_ResolvedTunablesExplicit(t *testing.T) {
	zero, big := 0, 512
	assert.Equal(t, 32, EBSConfig{DefaultThreads: 32}.ResolvedThreads())
	assert.Equal(t, big, EBSConfig{CacheSizeMB: &big}.ResolvedCacheSizeMB())

	// An explicit 0 disables the cache and must not read as "unset", which is
	// the whole reason CacheSizeMB is a pointer.
	assert.Equal(t, 0, EBSConfig{CacheSizeMB: &zero}.ResolvedCacheSizeMB())
}

func TestLoadConfig_EBSTunablesParsed(t *testing.T) {
	resetViper(t)
	path := filepath.Join(t.TempDir(), "spinifex.toml")
	toml := `
node = "n1"

[nodes.n1]
region = "us-east-1"

[nodes.n1.ebs]
default_threads = 32
cache_size_mb = 256
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, 32, cfg.Nodes["n1"].EBS.ResolvedThreads())
	assert.Equal(t, 256, cfg.Nodes["n1"].EBS.ResolvedCacheSizeMB())
}

func TestLoadConfig_EBSThreadsOutOfRangeRejected(t *testing.T) {
	for _, threads := range []int{-1, MaxNBDKitThreads + 1} {
		t.Run(fmt.Sprintf("threads=%d", threads), func(t *testing.T) {
			resetViper(t)
			path := filepath.Join(t.TempDir(), "spinifex.toml")
			toml := fmt.Sprintf(`
node = "n1"

[nodes.n1]
region = "us-east-1"

[nodes.n1.ebs]
default_threads = %d
`, threads)
			require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

			_, err := LoadConfig(path)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "default_threads")
		})
	}
}

func TestLoadConfig_EBSNegativeCacheRejected(t *testing.T) {
	resetViper(t)
	path := filepath.Join(t.TempDir(), "spinifex.toml")
	toml := `
node = "n1"

[nodes.n1]
region = "us-east-1"

[nodes.n1.ebs]
cache_size_mb = -1
`
	require.NoError(t, os.WriteFile(path, []byte(toml), 0600))

	_, err := LoadConfig(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cache_size_mb")
}

func TestResolvedBlockedWANPorts(t *testing.T) {
	// Key absent (nil) → AWS-parity default.
	assert.Equal(t, DefaultBlockedWANPorts, NetworkConfig{}.ResolvedBlockedWANPorts())

	// Explicit empty list → disabled.
	empty := []int{}
	assert.Empty(t, NetworkConfig{BlockedPortsWAN: &empty}.ResolvedBlockedWANPorts())

	// Explicit list → verbatim.
	custom := []int{25, 2525}
	assert.Equal(t, custom, NetworkConfig{BlockedPortsWAN: &custom}.ResolvedBlockedWANPorts())
}

// ociPoolTOML builds a config whose OCI pool body is the caller's, so each
// rejection test differs only by the thing it is testing.
func ociPoolTOML(externalMode, poolBody string) string {
	return `
node = "n1"

[network]
external_mode = "` + externalMode + `"

[[network.external_pools]]
name = "wan"
` + poolBody + `

[nodes.n1]
region = "ap-southeast-2"
`
}

func loadOCIPool(t *testing.T, externalMode, poolBody string) (*ClusterConfig, error) {
	t.Helper()
	resetViper(t)
	path := filepath.Join(t.TempDir(), "spinifex.toml")
	require.NoError(t, os.WriteFile(path, []byte(ociPoolTOML(externalMode, poolBody)), 0600))
	return LoadConfig(path)
}

func TestLoadConfig_NetworkPoolOCISourceAccepted(t *testing.T) {
	cfg, err := loadOCIPool(t, "nat", `
source = "oci"
oci_compartment_id = "ocid1.compartment.oc1..c1"
oci_vnic_iface = "br-wan"
gateway = "10.200.0.1"
prefix_len = 24
`)
	require.NoError(t, err)
	require.Len(t, cfg.Network.ExternalPools, 1)
	p := cfg.Network.ExternalPools[0]
	assert.Equal(t, "oci", p.Source)
	assert.Equal(t, "ocid1.compartment.oc1..c1", p.OCICompartmentID)
	assert.Equal(t, "br-wan", p.OCIVNICIface)
}

func TestLoadConfig_NetworkPoolOCIAcceptsAVNICOCID(t *testing.T) {
	cfg, err := loadOCIPool(t, "nat", `
source = "oci"
oci_compartment_id = "ocid1.compartment.oc1..c1"
oci_vnic_id = "ocid1.vnic.oc1.ap-sydney-1.v1"
`)
	require.NoError(t, err)
	assert.Equal(t, "ocid1.vnic.oc1.ap-sydney-1.v1", cfg.Network.ExternalPools[0].OCIVNICID)
}

func TestLoadConfig_NetworkPoolOCIRequiresCompartment(t *testing.T) {
	_, err := loadOCIPool(t, "nat", `
source = "oci"
oci_vnic_iface = "br-wan"
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "oci_compartment_id")
}

// An OCID and an interface name that disagree would send allocations to a VNIC
// the datapath is not on, and OCI would drop the traffic silently.
func TestLoadConfig_NetworkPoolOCIRejectsBothVNICKeys(t *testing.T) {
	_, err := loadOCIPool(t, "nat", `
source = "oci"
oci_compartment_id = "ocid1.compartment.oc1..c1"
oci_vnic_id = "ocid1.vnic.oc1.ap-sydney-1.v1"
oci_vnic_iface = "br-wan"
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exactly one of oci_vnic_id or oci_vnic_iface")
}

func TestLoadConfig_NetworkPoolOCIRejectsNeitherVNICKey(t *testing.T) {
	_, err := loadOCIPool(t, "nat", `
source = "oci"
oci_compartment_id = "ocid1.compartment.oc1..c1"
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exactly one of oci_vnic_id or oci_vnic_iface")
}

func TestLoadConfig_NetworkPoolOCIDefaultsToConfigFileAuth(t *testing.T) {
	cfg, err := loadOCIPool(t, "nat", `
source = "oci"
oci_compartment_id = "ocid1.compartment.oc1..c1"
oci_vnic_iface = "br-wan"
`)
	require.NoError(t, err)
	assert.Empty(t, cfg.Network.ExternalPools[0].OCIAuth)
}

func TestLoadConfig_NetworkPoolOCIAcceptsInstancePrincipal(t *testing.T) {
	cfg, err := loadOCIPool(t, "nat", `
source = "oci"
oci_auth = "instance_principal"
oci_compartment_id = "ocid1.compartment.oc1..c1"
oci_vnic_iface = "br-wan"
`)
	require.NoError(t, err)
	assert.Equal(t, "instance_principal", cfg.Network.ExternalPools[0].OCIAuth)
}

// A typo must not fall back to the key file, because a node meant to use its own
// identity would then fail on a credential nobody installed rather than here.
func TestLoadConfig_NetworkPoolOCIRejectsUnknownAuth(t *testing.T) {
	_, err := loadOCIPool(t, "nat", `
source = "oci"
oci_auth = "instance-principal"
oci_compartment_id = "ocid1.compartment.oc1..c1"
oci_vnic_iface = "br-wan"
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "oci_auth must be")
}

// Under instance principal the certificate is the credential, so a config file
// beside it is a second source of truth and the one that is silently ignored.
func TestLoadConfig_NetworkPoolOCIRejectsConfigFileWithInstancePrincipal(t *testing.T) {
	for _, key := range []string{
		`oci_config_file = "/etc/spinifex/oci/config"`,
		`oci_config_profile = "spinifex"`,
	} {
		_, err := loadOCIPool(t, "nat", `
source = "oci"
oci_auth = "instance_principal"
oci_compartment_id = "ocid1.compartment.oc1..c1"
oci_vnic_iface = "br-wan"
`+key+"\n")
		require.Error(t, err, key)
		assert.Contains(t, err.Error(), "not valid with oci_auth=\"instance_principal\"", key)
	}
}

func TestLoadConfig_NetworkPoolOCIRejectsRange(t *testing.T) {
	_, err := loadOCIPool(t, "nat", `
source = "oci"
oci_compartment_id = "ocid1.compartment.oc1..c1"
oci_vnic_iface = "br-wan"
range_start = "10.200.0.100"
range_end = "10.200.0.110"
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "range_start")
}

// One OCI address per VPC gateway would exhaust the 50-per-region public IP
// quota after fifty VPCs, for addresses no customer ever sees.
func TestLoadConfig_NetworkPoolOCIRejectsGwLrpRange(t *testing.T) {
	_, err := loadOCIPool(t, "nat", `
source = "oci"
oci_compartment_id = "ocid1.compartment.oc1..c1"
oci_vnic_iface = "br-wan"
gw_lrp_range_start = "10.200.0.200"
gw_lrp_range_end = "10.200.0.210"
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gw_lrp_range_start")
}

func TestLoadConfig_NetworkPoolOCIRejectsDHCPKeys(t *testing.T) {
	_, err := loadOCIPool(t, "nat", `
source = "oci"
oci_compartment_id = "ocid1.compartment.oc1..c1"
oci_vnic_iface = "br-wan"
bind_bridge = "br-wan"
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bind_bridge")
}

// Pool mode puts a per-VPC gateway MAC on the uplink and ARPs for the address.
// An OCI VNIC accepts only its own MAC, so a pool-mode guest's egress is
// dropped and its ingress never reaches OVN — silently, and only once a guest
// boots. Refusing at config time is the whole point.
func TestLoadConfig_NetworkPoolOCIRequiresRoutedMode(t *testing.T) {
	for _, mode := range []string{"", "pool"} {
		_, err := loadOCIPool(t, mode, `
source = "oci"
oci_compartment_id = "ocid1.compartment.oc1..c1"
oci_vnic_iface = "br-wan"
`)
		require.Error(t, err, "external_mode=%q must be refused for source=oci", mode)
		assert.Contains(t, err.Error(), "external_mode")
		assert.Contains(t, err.Error(), "MAC", "the refusal must say why, or it reads as arbitrary")
	}
}

func TestLoadConfig_OCIKeysRejectedOnANonOCIPool(t *testing.T) {
	_, err := loadOCIPool(t, "pool", `
source = "static"
oci_compartment_id = "ocid1.compartment.oc1..c1"
range_start = "10.200.0.100"
range_end = "10.200.0.110"
`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "oci_* keys are only valid")
}

func TestLoadConfig_UnknownSourceErrorNamesOCI(t *testing.T) {
	_, err := loadOCIPool(t, "pool", `source = "magic"`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"oci"`)
}

func TestLoadConfig_NetworkPoolExoscaleSourceAccepted(t *testing.T) {
	cfg, err := loadOCIPool(t, "nat", `
source = "exoscale"
exoscale_zone = "de-fra-1"
exoscale_instance_id = "0f1e2d3c-0000-4000-8000-000000000001"
exoscale_binary = "/usr/local/bin/exo"
`)
	require.NoError(t, err)
	p := cfg.Network.ExternalPools[0]
	assert.Equal(t, "exoscale", p.Source)
	assert.Equal(t, "de-fra-1", p.ExoscaleZone)
	assert.Equal(t, "0f1e2d3c-0000-4000-8000-000000000001", p.ExoscaleInstanceID)
}

func TestLoadConfig_NetworkPoolExoscaleRejections(t *testing.T) {
	const base = `
source = "exoscale"
exoscale_zone = "de-fra-1"
exoscale_instance_id = "0f1e2d3c-0000-4000-8000-000000000001"
`
	cases := []struct {
		name, mode, body, want string
	}{
		{"pool mode", "pool", base, `requires [network] external_mode = "nat"`},
		{"no zone", "nat", "source = \"exoscale\"\nexoscale_instance_id = \"i\"\n", "requires exoscale_zone and exoscale_instance_id"},
		{"no instance", "nat", "source = \"exoscale\"\nexoscale_zone = \"de-fra-1\"\n", "requires exoscale_zone and exoscale_instance_id"},
		{"range", "nat", base + "range_start = \"1.2.3.4\"\nrange_end = \"1.2.3.4\"\n", "Exoscale picks the address"},
		{"gateway", "nat", base + "gateway = \"1.2.3.1\"\n", "Exoscale picks the address"},
		{"gw lrp range", "nat", base + "gw_lrp_range_start = \"1.2.3.4\"\ngw_lrp_range_end = \"1.2.3.5\"\n", "per-organisation quota"},
		{"relative binary", "nat", base + "exoscale_binary = \"exo\"\n", "absolute path"},
		{"oci keys", "nat", base + "oci_compartment_id = \"c\"\n", `oci_* keys are only valid with source="oci"`},
		{"exoscale keys on static", "nat", "exoscale_zone = \"de-fra-1\"\n", `exoscale_* keys are only valid with source="exoscale"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadOCIPool(t, tc.mode, tc.body)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// loadVultrPool loads a two-node cluster with one pool; nodes is the per-node
// provider_host_id, empty to omit the key.
func loadVultrPool(t *testing.T, externalMode, poolBody string, nodes [2]string) (*ClusterConfig, error) {
	t.Helper()
	resetViper(t)
	body := "node = \"n1\"\n\n[network]\nexternal_mode = \"" + externalMode + "\"\n\n" +
		"[[network.external_pools]]\nname = \"public\"\n" + poolBody + "\n"
	for i, id := range nodes {
		body += fmt.Sprintf("\n[nodes.n%d]\nregion = \"us-east-1\"\n", i+1)
		if id != "" {
			body += fmt.Sprintf("provider_host_id = %q\n", id)
		}
	}
	path := filepath.Join(t.TempDir(), "spinifex.toml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	return LoadConfig(path)
}

const vultrPoolBase = `
source = "vultr"
vultr_region = "ord"
label_prefix = "spinifex-v1"
`

func TestLoadConfig_NetworkPoolVultrSourceAccepted(t *testing.T) {
	cfg, err := loadVultrPool(t, "nat", vultrPoolBase+"vultr_key_file = \"/etc/spinifex/vultr/api-key\"\n",
		[2]string{"e7d5eb7e-ca76-443c-8a59-fc450b1ed475", "0f1e2d3c-0000-4000-8000-000000000002"})
	require.NoError(t, err)
	p := cfg.Network.ExternalPools[0]
	assert.Equal(t, "vultr", p.Source)
	assert.Equal(t, "ord", p.VultrRegion)
	assert.Equal(t, "spinifex-v1", p.LabelPrefix)
	assert.Equal(t, "/etc/spinifex/vultr/api-key", p.VultrKeyFile)
	assert.Equal(t, "e7d5eb7e-ca76-443c-8a59-fc450b1ed475", cfg.Nodes["n1"].ProviderHostID)
}

func TestLoadConfig_NetworkPoolVultrRejections(t *testing.T) {
	both := [2]string{"a", "b"}
	cases := []struct {
		name, mode, body string
		nodes            [2]string
		want             string
	}{
		{"pool mode", "pool", vultrPoolBase, both, `requires [network] external_mode = "nat"`},
		{"no region", "nat", "source = \"vultr\"\nlabel_prefix = \"p\"\n", both, "requires vultr_region and label_prefix"},
		{"no prefix", "nat", "source = \"vultr\"\nvultr_region = \"ord\"\n", both, "requires vultr_region and label_prefix"},
		{"colon in prefix", "nat", "source = \"vultr\"\nvultr_region = \"ord\"\nlabel_prefix = \"a:b\"\n", both, "must not contain ':'"},
		{"relative key file", "nat", vultrPoolBase + "vultr_key_file = \"api-key\"\n", both, "absolute path"},
		{"range", "nat", vultrPoolBase + "range_start = \"1.2.3.4\"\nrange_end = \"1.2.3.4\"\n", both, "Vultr picks the address"},
		{"gw lrp range", "nat", vultrPoolBase + "gw_lrp_range_start = \"1.2.3.4\"\ngw_lrp_range_end = \"1.2.3.5\"\n", both, "account quota"},
		{"a node without its host id", "nat", vultrPoolBase, [2]string{"a", ""}, "[nodes.n2] provider_host_id is required"},
		{"vultr keys on static", "nat", "vultr_region = \"ord\"\n", both, `only valid with source="vultr"`},
		{"exoscale keys", "nat", vultrPoolBase + "exoscale_zone = \"de-fra-1\"\n", both, `exoscale_* keys are only valid`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadVultrPool(t, tc.mode, tc.body, tc.nodes)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

const latitudePoolBase = `
source = "latitude"
latitude_project_id = "proj_1"
latitude_elastic_ip_ids = ["eip_1", "eip_2"]
`

func TestLoadConfig_NetworkPoolLatitudeSourceAccepted(t *testing.T) {
	cfg, err := loadVultrPool(t, "nat", latitudePoolBase+"latitude_key_file = \"/etc/spinifex/latitude/api-token\"\n",
		[2]string{"sv_a", "sv_b"})
	require.NoError(t, err)
	p := cfg.Network.ExternalPools[0]
	assert.Equal(t, "latitude", p.Source)
	assert.Equal(t, "proj_1", p.LatitudeProjectID)
	assert.Equal(t, []string{"eip_1", "eip_2"}, p.LatitudeElasticIPIDs)
	assert.Equal(t, "/etc/spinifex/latitude/api-token", p.LatitudeKeyFile)
	assert.Equal(t, "sv_a", cfg.Nodes["n1"].ProviderHostID)
}

func latitudeIDs(n int) string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%q", fmt.Sprintf("eip_%d", i))
	}
	return "source = \"latitude\"\nlatitude_project_id = \"p\"\nlatitude_elastic_ip_ids = [" + strings.Join(ids, ", ") + "]\n"
}

func TestLoadConfig_NetworkPoolLatitudeSetIsCapped(t *testing.T) {
	cfg, err := loadVultrPool(t, "nat", latitudeIDs(MaxLatitudeElasticIPs), [2]string{"a", "b"})
	require.NoError(t, err)
	assert.Len(t, cfg.Network.ExternalPools[0].LatitudeElasticIPIDs, MaxLatitudeElasticIPs)

	_, err = loadVultrPool(t, "nat", latitudeIDs(MaxLatitudeElasticIPs+1), [2]string{"a", "b"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at most 5 are allowed")
}

func TestLoadConfig_NetworkPoolLatitudeRejections(t *testing.T) {
	both := [2]string{"a", "b"}
	cases := []struct {
		name, mode, body string
		nodes            [2]string
		want             string
	}{
		{"pool mode", "pool", latitudePoolBase, both, `requires [network] external_mode = "nat"`},
		{"no project", "nat", "source = \"latitude\"\nlatitude_elastic_ip_ids = [\"e\"]\n", both, "requires latitude_project_id and latitude_elastic_ip_ids"},
		{"no ids", "nat", "source = \"latitude\"\nlatitude_project_id = \"p\"\n", both, "requires latitude_project_id and latitude_elastic_ip_ids"},
		{"duplicate id", "nat", "source = \"latitude\"\nlatitude_project_id = \"p\"\nlatitude_elastic_ip_ids = [\"e\", \"e\"]\n", both, "twice"},
		{"empty id", "nat", "source = \"latitude\"\nlatitude_project_id = \"p\"\nlatitude_elastic_ip_ids = [\"\"]\n", both, "empty entry"},
		{"relative key file", "nat", latitudePoolBase + "latitude_key_file = \"token\"\n", both, "absolute path"},
		{"label prefix", "nat", latitudePoolBase + "label_prefix = \"x\"\n", both, "only valid with source=\"vultr\""},
		{"range", "nat", latitudePoolBase + "range_start = \"1.2.3.4\"\nrange_end = \"1.2.3.4\"\n", both, "listed by ID"},
		{"a node without its server id", "nat", latitudePoolBase, [2]string{"a", ""}, "[nodes.n2] provider_host_id is required"},
		{"latitude keys on static", "nat", "latitude_project_id = \"p\"\n", both, `only valid with source="latitude"`},
		{"vultr keys on latitude", "nat", latitudePoolBase + "vultr_region = \"ord\"\n", both, `only valid with source="vultr"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadVultrPool(t, tc.mode, tc.body, tc.nodes)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestLoadConfig_NetworkPoolLatitudeIDInTwoPoolsIsRejected(t *testing.T) {
	resetViper(t)
	body := "node = \"n1\"\n\n[network]\nexternal_mode = \"nat\"\n\n" +
		"[[network.external_pools]]\nname = \"a\"\nsource = \"latitude\"\nlatitude_project_id = \"p\"\nlatitude_elastic_ip_ids = [\"e1\", \"e2\"]\n\n" +
		"[[network.external_pools]]\nname = \"b\"\nsource = \"latitude\"\nlatitude_project_id = \"p\"\nlatitude_elastic_ip_ids = [\"e3\", \"e2\"]\n\n" +
		"[nodes.n1]\nregion = \"us-east-1\"\nprovider_host_id = \"sv_1\"\n"
	path := filepath.Join(t.TempDir(), "spinifex.toml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	_, err := LoadConfig(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"e2" is also named by pool "a"`)
}

func TestLoadConfig_NorthstarNameservers(t *testing.T) {
	load := func(t *testing.T, block string) (*ClusterConfig, error) {
		t.Helper()
		resetViper(t)
		path := filepath.Join(t.TempDir(), "spinifex.toml")
		body := "node = \"n1\"\n\n" + block + "\n[nodes.n1]\nregion = \"us-east-1\"\n\n[nodes.n2]\nregion = \"us-east-1\"\n"
		require.NoError(t, os.WriteFile(path, []byte(body), 0600))
		return LoadConfig(path)
	}

	t.Run("absent block means automatic", func(t *testing.T) {
		cfg, err := load(t, "")
		require.NoError(t, err)
		assert.Zero(t, cfg.Northstar.NameserverCount)
		assert.Empty(t, cfg.Northstar.NameserverNodes)
	})

	t.Run("count and pin load", func(t *testing.T) {
		cfg, err := load(t, "[northstar]\nnameserver_count = 2\nnameserver_nodes = [\"n2\", \"n1\"]\n")
		require.NoError(t, err)
		assert.Equal(t, 2, cfg.Northstar.NameserverCount)
		assert.Equal(t, []string{"n2", "n1"}, cfg.Northstar.NameserverNodes)
	})

	for name, tc := range map[string]struct{ block, want string }{
		"count above the cap":       {"[northstar]\nnameserver_count = 5\n", "nameserver_count=5"},
		"negative count":            {"[northstar]\nnameserver_count = -1\n", "nameserver_count=-1"},
		"pin longer than count":     {"[northstar]\nnameserver_count = 1\nnameserver_nodes = [\"n1\", \"n2\"]\n", "nameserver_count is 1"},
		"pin names an unknown node": {"[northstar]\nnameserver_nodes = [\"n9\"]\n", `"n9"`},
		"pin repeats a node":        {"[northstar]\nnameserver_nodes = [\"n1\", \"n1\"]\n", "twice"},
		"pin above the cap":         {"[northstar]\nnameserver_nodes = [\"n1\", \"n2\", \"n3\", \"n4\", \"n5\"]\n", "at most 4"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, tc.block)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestNodesRunning(t *testing.T) {
	c := ClusterConfig{Nodes: map[string]Config{
		"b": {Services: []string{"nats", "awsgw"}},
		"a": {Services: []string{"daemon"}},
		"c": {},
		"d": {Services: []string{"awsgw", "daemon"}},
	}}
	// An empty service list means every service, so c runs awsgw too.
	assert.Equal(t, []string{"b", "c", "d"}, c.NodesRunning("awsgw"))
	assert.Equal(t, []string{"a", "c", "d"}, c.NodesRunning("daemon"))
	assert.Empty(t, c.NodesRunning("nonesuch"))
}

func TestLoadConfig_AZShortCodeParsedAndInvalidRefused(t *testing.T) {
	load := func(t *testing.T, code string) (*ClusterConfig, error) {
		t.Helper()
		resetViper(t)
		path := filepath.Join(t.TempDir(), "spinifex.toml")
		toml := fmt.Sprintf("node = \"n1\"\n\n[nodes.n1]\nregion = \"mulga-lab\"\naz = \"mulga-laba\"\naz_short_code = %q\n", code)
		require.NoError(t, os.WriteFile(path, []byte(toml), 0600))
		return LoadConfig(path)
	}

	cfg, err := load(t, "lab1")
	require.NoError(t, err)
	assert.Equal(t, "lab1", cfg.Nodes["n1"].AZShortCode)

	for _, bad := range []string{"a", "UPPER", "has-dash", "toolongcode"} {
		_, err := load(t, bad)
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), "az_short_code")
	}
}

func TestNATSPeersNamesEveryOtherNodeThatCanBeDialled(t *testing.T) {
	c := &ClusterConfig{Nodes: map[string]Config{
		"node4": {NATS: NATSConfig{Host: "10.2.0.5:4222"}},
		"node1": {NATS: NATSConfig{Host: "10.2.0.2:4222"}},
		"node2": {NATS: NATSConfig{Host: "0.0.0.0:4222"}},
		"node3": {NATS: NATSConfig{Host: "10.2.0.4:4222"}},
		"node5": {},
	}}
	assert.Equal(t, []string{"10.2.0.2:4222", "10.2.0.4:4222"}, c.NATSPeers("node4"))
}

// The cluster template writes a remote node's address and no NATS section, so
// its server is dialled on that address and the port this node's server uses.
func TestNATSPeersDialsAPeerWithoutANATSSectionOnItsNodeAddress(t *testing.T) {
	c := &ClusterConfig{Nodes: map[string]Config{
		"bottlebrush": {Host: "10.10.8.5", NATS: NATSConfig{Host: "10.10.8.5:4333"}},
		"ironbark":    {Host: "10.10.8.4"},
		"casuarina":   {Host: "casuarina", AdvertiseIP: "10.10.8.6"},
		"spare":       {Host: "0.0.0.0"},
	}}
	assert.Equal(t, []string{"10.10.8.6:4333", "10.10.8.4:4333"}, c.NATSPeers("bottlebrush"))
	assert.Equal(t, []string{"10.10.8.5:4333", "10.10.8.6:4222"}, c.NATSPeers("ironbark"))
}

// The daemon apply reads [migration] daemon_apply, is off by default, and
// acts only while enabled is also on.
func TestTheDaemonApplyNeedsBothMigrationSettings(t *testing.T) {
	for _, tc := range []struct {
		section string
		enabled bool
		apply   bool
		on      bool
	}{
		{section: "", enabled: false, apply: false, on: false},
		{section: "enabled = true", enabled: true, apply: false, on: false},
		{section: "daemon_apply = true", enabled: false, apply: true, on: false},
		{section: "enabled = true\ndaemon_apply = true", enabled: true, apply: true, on: true},
	} {
		t.Run(tc.section, func(t *testing.T) {
			resetViper(t)
			path := filepath.Join(t.TempDir(), "spinifex.toml")
			toml := "node = \"n1\"\n\n[nodes.n1]\nregion = \"ap-southeast-2\"\n\n[nodes.n1.migration]\n" + tc.section + "\n"
			require.NoError(t, os.WriteFile(path, []byte(toml), 0600))
			cfg, err := LoadConfig(path)
			require.NoError(t, err)
			m := cfg.Nodes["n1"].Migration
			assert.Equal(t, tc.enabled, m.Enabled)
			assert.Equal(t, tc.apply, m.DaemonApply)
			assert.Equal(t, tc.on, m.DaemonApplyOn())
		})
	}
}
