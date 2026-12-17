package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/release/featurelevel"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// interfaceRouteDrain is level 4's rollback drain: routes naming a network
// interface, interfaces with the source/destination check disabled, and the
// NB rows they leave, none of which an older release keeps or removes.
type interfaceRouteDrain struct {
	mu       sync.Mutex
	routes   func(ctx context.Context) (int, error)
	disabled func(ctx context.Context) (int, error)
	// rows is one vpcd's count of the NB rows, taken under the reconcile lease.
	rows func(ctx context.Context) (projection.EndpointProxyStatus, error)
	out  io.Writer
}

var eniRouteDrain = &interfaceRouteDrain{}

func (d *interfaceRouteDrain) connect(js jetstream.JetStream, nodes []string, nc *nats.Conn, out io.Writer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.out = out
	d.routes = func(ctx context.Context) (int, error) { return routetable.CountInterfaceRoutes(ctx, js) }
	d.disabled = func(ctx context.Context) (int, error) { return ec2vpc.CountSourceDestCheckDisabled(ctx, js) }
	d.rows = firstVpcdCount(nodes, func(ctx context.Context, node string) (projection.EndpointProxyStatus, error) {
		return projection.RequestInterfaceRouteStatus(ctx, nc, node)
	})
}

// firstVpcdCount asks each node's vpcd in turn and returns the first count from
// a vpcd at the level. Every vpcd reads the one NB database, so one is enough.
func firstVpcdCount(nodes []string, ask func(ctx context.Context, node string) (projection.EndpointProxyStatus, error)) func(ctx context.Context) (projection.EndpointProxyStatus, error) {
	return func(ctx context.Context) (projection.EndpointProxyStatus, error) {
		var unread []string
		for _, node := range nodes {
			pctx, cancel := context.WithTimeout(ctx, proxyStatusWait)
			st, err := ask(pctx, node)
			cancel()
			switch {
			case err != nil:
				unread = append(unread, "vpcd on "+node+": "+err.Error())
			case st.Build < featurelevel.InterfaceRoutes:
				unread = append(unread, fmt.Sprintf("vpcd on %s: reports build %d, which cannot count interface-route rows", node, st.Build))
			default:
				return st, nil
			}
		}
		return projection.EndpointProxyStatus{}, fmt.Errorf("no vpcd counted the interface-route rows: %s", strings.Join(unread, "; "))
	}
}

func (d *interfaceRouteDrain) check(ctx context.Context) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.routes == nil || d.disabled == nil || d.rows == nil {
		return 0, errors.New("interface route drain is not connected")
	}
	routes, err := d.routes(ctx)
	if err != nil {
		return 0, fmt.Errorf("count interface routes: %w", err)
	}
	disabled, err := d.disabled(ctx)
	if err != nil {
		return 0, fmt.Errorf("count disabled source/destination checks: %w", err)
	}
	st, err := d.rows(ctx)
	if err != nil {
		return 0, fmt.Errorf("count interface-route rows: %w", err)
	}
	if d.out != nil {
		fmt.Fprintf(d.out, "Interface routes: %d route(s) naming a network interface, %d interface(s) with the source/destination check disabled.\n",
			routes, disabled)
		fmt.Fprintf(d.out, "Network rows: %d interface-route row(s), %d source/destination guard(s), %d port(s) with only a MAC lock.\n",
			st.InterfaceRouteRows, st.SourceDestGuards, st.RelaxedPorts)
		if routes > 0 {
			fmt.Fprintln(d.out, "Delete every route to a network interface before rolling back: rollback never deletes one.")
		}
		if disabled > 0 {
			fmt.Fprintln(d.out, "Set SourceDestCheck to true on each such interface before rolling back.")
		}
		if routes+disabled == 0 && st.InterfaceRouteRows+st.SourceDestGuards+st.RelaxedPorts > 0 {
			fmt.Fprintln(d.out, "The network reconcile has not removed these rows yet; run the rollback again.")
		}
	}
	return routes + disabled + st.InterfaceRouteRows + st.SourceDestGuards + st.RelaxedPorts, nil
}
