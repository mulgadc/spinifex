package daemon

import (
	"os"
	"path/filepath"
	"testing"

	pds "github.com/mulgadc/predastore"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/foundation/s3gates"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestS3GateList(t *testing.T) {
	t.Parallel()
	gateHost := func(id pds.HostID, addr string) pds.HostConfig {
		return pds.HostConfig{ID: id, BindAddr: addr, Addr: addr, Nodes: []pds.NodeConfig{
			{ID: pds.NodeID(id), Role: pds.RoleGate, Port: 8443, BindAddr: "0.0.0.0"},
			{ID: pds.NodeID(id) + 3, Role: pds.RoleBlob, Port: 6660},
		}}
	}
	pcfg := &pds.Config{Hosts: []pds.HostConfig{
		gateHost(1, "10.10.8.4"),
		gateHost(2, "10.10.8.6"),
		gateHost(3, "10.10.8.5"),
		{ID: 4, Addr: "10.10.8.7", Nodes: []pds.NodeConfig{{ID: 10, Role: pds.RoleBlob, Port: 6660}}},
	}}
	self := &config.Config{Host: "10.10.8.6", AdvertiseIP: "192.168.1.16"}

	// dev-prod's shape: peer stanzas carry only the advertise address.
	devprod := &config.ClusterConfig{Node: "casuarina", Nodes: map[string]config.Config{
		"casuarina":   *self,
		"bottlebrush": {Host: "192.168.1.14"},
		"ironbark":    {Host: "192.168.1.15"},
	}}
	assert.Equal(t, []string{"https://10.10.8.4:8443", "https://10.10.8.5:8443"},
		s3GateList(pcfg, 2, devprod, self), "the own gate and a host with no gate must not be listed")

	split := &config.ClusterConfig{Node: "casuarina", Nodes: map[string]config.Config{
		"casuarina":   *self,
		"bottlebrush": {Host: "10.10.8.4", AdvertiseIP: "192.168.1.14"},
		"ironbark":    {Host: "10.10.8.5", AdvertiseIP: "192.168.1.15"},
		"natsonly":    {Host: "10.10.8.9", AdvertiseIP: "192.168.1.19"},
	}}
	assert.Equal(t, []string{
		"https://10.10.8.4:8443", "https://10.10.8.5:8443",
		"https://192.168.1.14:8443", "https://192.168.1.15:8443",
	}, s3GateList(pcfg, 2, split, self))
}

// A start that cannot render the list removes the one an earlier start wrote,
// so new mounts do not route to peers that may have left.
func TestWriteS3GateListRemovesStaleList(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "s3gates", "predastore-gates.json")
	require.NoError(t, s3gates.Write(path, []string{"https://10.10.8.9:8443"}))

	d := &Daemon{config: &config.Config{}, configPath: filepath.Join(dir, "spinifex.toml")}
	d.config.Predastore.HostID = 1
	d.writeS3GateList(path)
	_, err := os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}
