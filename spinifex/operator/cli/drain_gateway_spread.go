package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	"github.com/mulgadc/spinifex/spinifex/foundation/release/featurelevel"
	"github.com/nats-io/nats.go"
)

// gatewaySpreadDrain is level 4's rollback drain. Every vpcd must have observed
// the rollback, so no write using the per-VPC view is still running, and report
// no gateway port left outside the legacy order the old build writes.
type gatewaySpreadDrain struct {
	mu    sync.Mutex
	store *featurelevel.Store
	nodes []string
	proxy func(ctx context.Context, node string) (projection.EndpointProxyStatus, error)
}

var spreadDrain = &gatewaySpreadDrain{}

// connect points the drain at the level store, the configured nodes and each
// node's vpcd.
func (g *gatewaySpreadDrain) connect(store *featurelevel.Store, nodes []string, nc *nats.Conn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.store, g.nodes, g.proxy = store, nodes, func(ctx context.Context, node string) (projection.EndpointProxyStatus, error) {
		return projection.RequestGatewayOrderStatus(ctx, nc, node)
	}
}

// check fails while any vpcd is silent, has not observed the rollback revision,
// reports a gateway port outside the legacy order, or has a chassis order that
// differs from another vpcd's.
func (g *gatewaySpreadDrain) check(ctx context.Context) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.store == nil || g.proxy == nil {
		return 0, errors.New("gateway spread drain is not connected")
	}
	_, rev, err := g.store.Read(ctx)
	if err != nil {
		return 0, fmt.Errorf("read feature level: %w", err)
	}
	var unread []string
	seen := map[string][]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, node := range g.nodes {
		wg.Go(func() {
			pctx, cancel := context.WithTimeout(ctx, proxyStatusWait)
			defer cancel()
			st, err := g.proxy(pctx, node)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				unread = append(unread, "vpcd on "+node+": "+err.Error())
			case st.LevelRevision < rev:
				unread = append(unread, fmt.Sprintf("vpcd on %s: has observed revision %d, need %d", node, st.LevelRevision, rev))
			case st.GatewayOrderPending > 0:
				seen[node] = st.GatewayChassis
				unread = append(unread, fmt.Sprintf("vpcd on %s: %d gateway ports not yet in the legacy order", node, st.GatewayOrderPending))
			default:
				seen[node] = st.GatewayChassis
			}
		})
	}
	wg.Wait()
	unread = append(unread, chassisOrderMismatch(seen)...)
	if len(unread) > 0 {
		return 0, fmt.Errorf("not every vpcd has observed the rollback: %s", strings.Join(unread, "; "))
	}
	return 0, nil
}

// chassisOrderMismatch names the vpcds whose chassis order differs from the
// first one's. Writers with different orders cannot agree on the legacy
// priorities, so the rollback would never drain; clean the stale chassis first.
func chassisOrderMismatch(seen map[string][]string) []string {
	nodes := slices.Sorted(maps.Keys(seen))
	if len(nodes) < 2 {
		return nil
	}
	var out []string
	for _, n := range nodes[1:] {
		if !slices.Equal(seen[n], seen[nodes[0]]) {
			out = append(out, fmt.Sprintf("vpcd on %s has chassis order %v, vpcd on %s has %v: remove stale Southbound chassis and restart vpcd",
				n, seen[n], nodes[0], seen[nodes[0]]))
		}
	}
	return out
}

// precheck runs before a rollback below level 4 is recorded, while the
// per-VPC order is still active: every vpcd must answer with the same chassis
// order, or the rollback would move gateways and then never drain.
func (g *gatewaySpreadDrain) precheck(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.proxy == nil {
		return errors.New("gateway spread drain is not connected")
	}
	var problems []string
	seen := map[string][]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, node := range g.nodes {
		wg.Go(func() {
			pctx, cancel := context.WithTimeout(ctx, proxyStatusWait)
			defer cancel()
			st, err := g.proxy(pctx, node)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				problems = append(problems, "vpcd on "+node+": "+err.Error())
				return
			}
			seen[node] = st.GatewayChassis
		})
	}
	wg.Wait()
	problems = append(problems, chassisOrderMismatch(seen)...)
	if len(problems) > 0 {
		return fmt.Errorf("rollback not started; the vpcds do not agree on the gateway chassis order: %s", strings.Join(problems, "; "))
	}
	return nil
}
