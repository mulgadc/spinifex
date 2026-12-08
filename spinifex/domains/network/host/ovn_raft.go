package host

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// OVN DB ctl socket names and schemas for cluster/status probes.
const (
	OVNNBTarget = "ovnnb_db"
	OVNSBTarget = "ovnsb_db"
	OVNNBSchema = "OVN_Northbound"
	OVNSBSchema = "OVN_Southbound"
)

// ovnRunDirs holds the DBs' --unixctl directory: /var/run/ovn on Trixie, then
// /var/run/openvswitch on older layouts. A bare "-t ovnnb_db" target resolves
// to a pid-named socket that the DBs do not create, so pass the full path.
var ovnRunDirs = []string{"/var/run/ovn", "/var/run/openvswitch"}

// ovnAppctlTimeout bounds the cluster/status shell-out so a wedged ovsdb-server
// cannot stall the node-status handler, matching the 500ms budget of the
// sibling NATS/Predastore role probes.
const ovnAppctlTimeout = 500 * time.Millisecond

// OVNDBRole reports this node's OVSDB Raft role for the given ctl target and
// schema: "leader", "follower", or "" when OVN is standalone or unreachable.
// A standalone (non-clustered) DB or any appctl error fails soft to "" at Debug,
// matching the NATS/Predastore role probes.
func OVNDBRole(target, schema string) string {
	ctx, cancel := context.WithTimeout(context.Background(), ovnAppctlTimeout)
	defer cancel()
	return ovnDBRole(ctx, NewExecRunner(), os.Stat, target, schema)
}

func ovnDBRole(ctx context.Context, r Runner, stat func(string) (os.FileInfo, error), target, schema string) string {
	socket := ""
	for _, dir := range ovnRunDirs {
		path := filepath.Join(dir, target+".ctl")
		if _, err := stat(path); err == nil {
			socket = path
			break
		}
	}
	if socket == "" {
		slog.Debug("No OVN DB ctl socket found", "schema", schema, "target", target)
		return ""
	}
	out, err := r.Run(ctx, "ovn-appctl", "-t", socket, "cluster/status", schema)
	if err != nil {
		slog.Debug("Failed to query OVN cluster/status", "schema", schema, "socket", socket, "err", err)
		return ""
	}
	_, role := ParseClusterStatus(string(out))
	return role
}

// ParseClusterStatus extracts the quorum size and this server's role from ovs
// cluster/status output. Each member appears as a "<id> at tcp:<addr>" line
// under Servers:; the "Role:" header reports the queried server's own role.
func ParseClusterStatus(out string) (servers int, role string) {
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "Role:"); ok {
			role = strings.TrimSpace(rest)
		}
		if strings.Contains(line, " at tcp:") {
			servers++
		}
	}
	return servers, role
}
