package cli

import (
	"context"
	"errors"
	"fmt"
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
	g.store, g.nodes, g.proxy = store, nodes, requestProxyStatus(nc)
}

// check fails while any vpcd is silent or has not observed the rollback
// revision; it reports no outstanding obligation once every vpcd has.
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
				unread = append(unread, fmt.Sprintf("vpcd on %s: %d gateway ports not yet in the legacy order", node, st.GatewayOrderPending))
			}
		})
	}
	wg.Wait()
	if len(unread) > 0 {
		return 0, fmt.Errorf("not every vpcd has observed the rollback: %s", strings.Join(unread, "; "))
	}
	return 0, nil
}
