package daemon

import (
	"errors"
	"log/slog"
	"os"

	pds "github.com/mulgadc/predastore"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/foundation/s3gates"
)

// writeS3GateList renders the peer S3 gates this node's viperblock fails over
// to. Only the daemon can read the predastore topology, so it writes the list
// where viperblockd reads it. A failure leaves viperblock on its own gate.
func (d *Daemon) writeS3GateList(path string) {
	if d.config == nil || d.config.Predastore.HostID <= 0 {
		return
	}
	cfgPath := predastoreConfigPath(d.configPath)
	pcfg, err := pds.LoadConfig(cfgPath)
	if err != nil {
		// The load error can quote an access key ID, so it is not logged.
		slog.Warn("S3 gate list not written: predastore config did not load; viperblock uses its own gate only", "config", cfgPath)
		removeStaleS3GateList(path)
		return
	}
	gates := s3GateList(pcfg, pds.HostID(d.config.Predastore.HostID), d.clusterConfig, d.config)
	if err := s3gates.Write(path, gates); err != nil {
		slog.Warn("S3 gate list not written; viperblock uses its own gate only", "path", path, "err", err)
		removeStaleS3GateList(path)
		return
	}
	slog.Info("Wrote the S3 gate list for viperblock failover", "path", path, "gates", gates)
}

// s3GateList orders every other predastore host's gate, cluster plane first,
// then the WAN address of each spinifex peer that maps to one of them.
func s3GateList(pcfg *pds.Config, self pds.HostID, cluster *config.ClusterConfig, node *config.Config) []string {
	var gates []s3gates.Gate
	for _, h := range pcfg.Hosts {
		if h.ID == self {
			continue
		}
		for _, n := range h.Nodes {
			if n.Role != pds.RoleGate {
				continue
			}
			addr := h.Addr
			if addr == "" {
				addr = pds.HostBindAddr(h)
			}
			gates = append(gates, s3gates.Gate{Addr: addr, Port: n.Port})
			break
		}
	}
	var peers []s3gates.Peer
	if cluster != nil {
		for name, n := range cluster.Nodes {
			if name == cluster.Node {
				continue
			}
			peers = append(peers, s3gates.Peer{Host: n.Host, Advertise: n.AdvertiseIP})
		}
	}
	var selfAddrs []string
	if node != nil {
		selfAddrs = []string{node.Host, node.AdvertiseIP}
	}
	return s3gates.Order(gates, peers, selfAddrs)
}

// removeStaleS3GateList drops a list an earlier start wrote, so new mounts do
// not route to peers this start could not confirm.
func removeStaleS3GateList(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("Stale S3 gate list not removed", "path", path, "err", err)
	}
}
