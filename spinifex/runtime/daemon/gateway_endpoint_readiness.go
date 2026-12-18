package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/mulgadc/predastore/endpointproxy"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/prefixlist"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	instancecache "github.com/mulgadc/spinifex/spinifex/runtime/compute/cache"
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

// formationReadiness is the last evaluation of every node's readiness. It
// holds until its oldest heartbeat goes stale or the next evaluation is late,
// so a request reads it without reading every node.
type formationReadiness struct {
	mu    sync.Mutex
	ready bool
	until time.Time
}

func (r *formationReadiness) set(ready bool, until time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ready, r.until = ready, until
}

func (r *formationReadiness) holds(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ready && now.Before(r.until)
}

// gatewayEndpointsReady reports whether every configured node had, at the
// last evaluation, a current heartbeat reporting its gateway endpoint checks
// pass. S3 gateway endpoint writes and discovery are served only while it holds.
func (d *Daemon) gatewayEndpointsReady(context.Context) (bool, error) {
	return d.formationReady.holds(time.Now()), nil
}

// runGatewayReadiness evaluates every node's readiness each heartbeat interval
// from the stream leader, so a lagging replica cannot reopen admission.
func (d *Daemon) runGatewayReadiness() {
	t := time.NewTicker(heartbeatInterval)
	defer t.Stop()
	for {
		d.evaluateGatewayReadiness()
		select {
		case <-d.ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (d *Daemon) evaluateGatewayReadiness() {
	ctx, cancel := context.WithTimeout(d.ctx, heartbeatInterval)
	defer cancel()
	now := time.Now()
	nodes := slices.Sorted(maps.Keys(d.clusterConfig.Nodes))
	ready, until, err := allGatewayEndpointsReady(ctx, d.jsManager.ReadHeartbeatLeader, nodes, now)
	if err != nil {
		slog.Warn("Gateway endpoint readiness not evaluated", "error", err)
	}
	if late := now.Add(2 * heartbeatInterval); until.After(late) {
		until = late
	}
	d.formationReady.set(ready, until)
}

// allGatewayEndpointsReady reports whether every node has a current heartbeat
// reporting ready, and until when the oldest of them stays current.
func allGatewayEndpointsReady(ctx context.Context, read func(context.Context, string) (*Heartbeat, error), nodes []string, now time.Time) (bool, time.Time, error) {
	if len(nodes) == 0 {
		return false, time.Time{}, nil
	}
	var until time.Time
	for _, node := range nodes {
		h, err := read(ctx, node)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return false, time.Time{}, nil
		}
		if err != nil {
			return false, time.Time{}, fmt.Errorf("read heartbeat of %s: %w", node, err)
		}
		if !heartbeatCurrent(h, now) || !h.GatewayEndpointsReady {
			return false, time.Time{}, nil
		}
		written, _ := time.Parse(time.RFC3339, h.Timestamp)
		if stale := written.Add(instancecache.NodeStaleAfter); until.IsZero() || stale.Before(until) {
			until = stale
		}
	}
	return true, until, nil
}
