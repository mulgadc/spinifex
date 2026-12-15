package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/nats-io/nats.go/jetstream"
)

// interfaceRouteDrain is level 4's rollback drain: routes naming a network
// interface, and interfaces with the source/destination check disabled, each
// of which an older daemon would drop.
type interfaceRouteDrain struct {
	mu       sync.Mutex
	routes   func(ctx context.Context) (int, error)
	disabled func(ctx context.Context) (int, error)
	out      io.Writer
}

var eniRouteDrain = &interfaceRouteDrain{}

func (d *interfaceRouteDrain) connect(js jetstream.JetStream, out io.Writer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.out = out
	d.routes = func(ctx context.Context) (int, error) { return routetable.CountInterfaceRoutes(ctx, js) }
	d.disabled = func(ctx context.Context) (int, error) { return ec2vpc.CountSourceDestCheckDisabled(ctx, js) }
}

func (d *interfaceRouteDrain) check(ctx context.Context) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.routes == nil || d.disabled == nil {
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
	if d.out != nil {
		fmt.Fprintf(d.out, "Interface routes: %d route(s) naming a network interface, %d interface(s) with the source/destination check disabled.\n",
			routes, disabled)
		if routes > 0 {
			fmt.Fprintln(d.out, "Delete every route to a network interface before rolling back: rollback never deletes one.")
		}
		if disabled > 0 {
			fmt.Fprintln(d.out, "Set SourceDestCheck to true on each such interface before rolling back.")
		}
	}
	return routes + disabled, nil
}
