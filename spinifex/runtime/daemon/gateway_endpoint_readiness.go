package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/mulgadc/predastore/endpointproxy"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/prefixlist"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	"github.com/nats-io/nats.go/jetstream"
)

// endpointProxyStatusWait bounds the heartbeat's ask of its own vpcd.
const endpointProxyStatusWait = 2 * time.Second

// localGatewayEndpointsReady is what this node's heartbeat reports: true while
// its vpcd can capture endpoint traffic, its gate enforces endpoint policies,
// and its prefix-list entries match those every node derives.
func (d *Daemon) localGatewayEndpointsReady() bool {
	parent := d.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, endpointProxyStatusWait)
	defer cancel()
	st, err := projection.RequestEndpointProxyStatus(ctx, d.natsConn, d.node)
	agree := prefixListDerivationsAgree(d.clusterConfig, d.mgmtBridgeIP)
	ready := err == nil && st.ProbePassed && st.GateContract >= endpointproxy.ContractVersion2 && agree
	if prev := d.advertisedReady.Swap(ready); prev != ready {
		slog.Info("Gateway endpoints readiness changed", "ready", ready,
			"capture_probe", st.ProbePassed, "gate_ready", st.GateReady, "gate_contract", st.GateContract,
			"prefix_list_derivations_agree", agree, "err", err)
	}
	return ready
}

// prefixListDerivationsAgree reports whether the gossiped node set gives this
// node its own IPv4 entry, and its entries derived with its bridge address
// equal those every node derives from that set.
func prefixListDerivationsAgree(cc *config.ClusterConfig, mgmtBridgeIP string) bool {
	own := cc != nil && slices.ContainsFunc(config.ServiceEndpoints(cc, ""), func(ep config.ServiceEndpoint) bool {
		return ep.Node == cc.Node && ep.Addr.Is4()
	})
	return own && slices.Equal(prefixlist.Entries(cc, mgmtBridgeIP), prefixlist.Entries(cc, ""))
}

// gatewayEndpointsReady reports whether every configured node has a current
// heartbeat that reports its gateway endpoint checks pass. S3 gateway
// endpoint writes and discovery are served only while it holds.
func (d *Daemon) gatewayEndpointsReady(ctx context.Context) (bool, error) {
	if d.jsManager == nil || d.clusterConfig == nil {
		return false, errors.New("cluster state not initialized")
	}
	nodes := slices.Sorted(maps.Keys(d.clusterConfig.Nodes))
	return allGatewayEndpointsReady(ctx, d.jsManager.ReadHeartbeatContext, nodes, time.Now())
}

func allGatewayEndpointsReady(ctx context.Context, read func(context.Context, string) (*Heartbeat, error), nodes []string, now time.Time) (bool, error) {
	if len(nodes) == 0 {
		return false, nil
	}
	for _, node := range nodes {
		h, err := read(ctx, node)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read heartbeat of %s: %w", node, err)
		}
		if !heartbeatCurrent(h, now) || !h.GatewayEndpointsReady {
			return false, nil
		}
	}
	return true, nil
}
