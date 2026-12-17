package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpointservice"
	"github.com/mulgadc/spinifex/spinifex/domains/elbv2"
	"github.com/nats-io/nats.go/jetstream"
)

// gatewayLBDrain is level 5's rollback drain: gateway load balancers, GENEVE
// target groups, endpoint services, their endpoints and the routing that names
// them, which an older release can neither run nor remove.
type gatewayLBDrain struct {
	mu        sync.Mutex
	counts    func(ctx context.Context) (elbv2.GatewayCounts, error)
	services  func(ctx context.Context) (services, connections int, err error)
	endpoints func(ctx context.Context) (int, error)
	routing   func(ctx context.Context) (routes, edges int, err error)
	out       io.Writer
}

var gwlbDrain = &gatewayLBDrain{}

func (d *gatewayLBDrain) connect(js jetstream.JetStream, out io.Writer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.out = out
	d.counts = func(ctx context.Context) (elbv2.GatewayCounts, error) { return elbv2.CountGatewayResources(ctx, js) }
	d.services = func(ctx context.Context) (int, int, error) { return vpcendpointservice.CountRecords(ctx, js) }
	d.endpoints = func(ctx context.Context) (int, error) {
		return vpcendpoint.CountGatewayLoadBalancerEndpoints(ctx, js)
	}
	d.routing = func(ctx context.Context) (int, int, error) {
		return routetable.CountGatewayLoadBalancerRouting(ctx, js)
	}
}

func (d *gatewayLBDrain) check(ctx context.Context) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.counts == nil || d.services == nil || d.endpoints == nil || d.routing == nil {
		return 0, errors.New("gateway load balancer drain is not connected")
	}
	c, err := d.counts(ctx)
	if err != nil {
		return 0, fmt.Errorf("count gateway load balancers: %w", err)
	}
	svcs, conns, err := d.services(ctx)
	if err != nil {
		return 0, fmt.Errorf("count endpoint services: %w", err)
	}
	vpces, err := d.endpoints(ctx)
	if err != nil {
		return 0, fmt.Errorf("count gateway load balancer endpoints: %w", err)
	}
	routes, edges, err := d.routing(ctx)
	if err != nil {
		return 0, fmt.Errorf("count endpoint routes: %w", err)
	}
	total := c.LoadBalancers + c.TargetGroups + svcs + conns + vpces + routes + edges
	if d.out != nil {
		fmt.Fprintf(d.out, "Gateway load balancers: %d load balancer(s), %d GENEVE target group(s), %d endpoint service(s), %d endpoint connection(s), %d endpoint(s), %d endpoint route(s), %d gateway route table association(s).\n",
			c.LoadBalancers, c.TargetGroups, svcs, conns, vpces, routes, edges)
		if total > 0 {
			fmt.Fprintln(d.out, "Delete every endpoint route, gateway route table association, gateway load balancer endpoint, endpoint service, gateway load balancer and GENEVE target group before rolling back: rollback never deletes one.")
		}
	}
	return total, nil
}
