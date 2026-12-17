package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/netip"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// applyInterfaceRoutes makes each local VPC router's interface route rows
// exactly what its tables say, and gives a VPC with no internet gateway its
// entry routes. An incomplete intent can hide an appliance, so it changes nothing.
func (r *reconciler) applyInterfaceRoutes(ctx context.Context, intent IntentState, actual ActualState, res *passResult) {
	if intent.TopologyIncomplete != nil {
		return
	}
	igw := map[string]bool{}
	for _, spec := range intent.IGWs {
		igw[spec.VPCID] = true
	}
	rows := map[string][]nbdb.LogicalRouterPolicy{}
	// givers holds, per VPC and outside destination, the appliance with the lowest ID.
	givers := map[string]map[netip.Prefix]policy.InterfaceReroute{}
	for _, route := range intent.ENIRoutes {
		spec := policy.InterfaceRouteSpec{
			RouteTableID: route.RouteTableID, SubnetID: route.SubnetID, Dest: route.Dest, Exclude: route.Exclude,
			EndpointID: route.EndpointID,
		}
		if route.Edge {
			spec.EdgeVPC = route.VPCID
		}
		if appliance, ok := applianceOf(intent, route); ok {
			spec.Reroute = &appliance
			if !route.Inside && !igw[route.VPCID] {
				if givers[route.VPCID] == nil {
					givers[route.VPCID] = map[netip.Prefix]policy.InterfaceReroute{}
				}
				if cur, ok := givers[route.VPCID][route.Dest]; !ok || appliance.ENIID < cur.ENIID {
					givers[route.VPCID][route.Dest] = appliance
				}
			}
		}
		rows[route.VPCID] = append(rows[route.VPCID], policy.InterfaceRouteRows(spec)...)
	}
	for _, vpcID := range slices.Sorted(maps.Keys(intent.VPCs)) {
		router := topology.VPCRouter(vpcID)
		if _, ok := actual.Routers[router]; !ok {
			continue
		}
		err := r.peeringRoutes.SyncInterfaceRoutes(ctx, vpcID, rows[vpcID])
		if err == nil {
			policies, routes := interfaceEntries(intent, vpcID, givers[vpcID])
			err = r.ovn.SyncInterfaceRouteEntries(ctx, router, vpcID, policies, routes)
		}
		if errors.Is(err, ovn.ErrLogicalRouterNotFound) {
			slog.Debug("reconcile/apply: interface route sync skipped, router gone", "vpc_id", vpcID, "err", err)
			continue
		}
		if err != nil {
			slog.Error("reconcile/apply: interface route sync failed", "vpc_id", vpcID, "err", err)
			res.fail(classENIRoute, vpcID, err)
		}
	}
}

// applianceOf is the route's interface while its record exists in the
// route's VPC and its subnet is known. An endpoint's interface counts only
// while the endpoint is bound and available.
func applianceOf(intent IntentState, route ENIRouteIntent) (policy.InterfaceReroute, bool) {
	if route.EndpointID != "" {
		e, ok := intent.GWLBEndpoints[route.EndpointID]
		if !ok || !e.Available || e.VPCID != route.VPCID {
			return policy.InterfaceReroute{}, false
		}
		if _, ok := intent.Subnets[e.SubnetID]; !ok {
			return policy.InterfaceReroute{}, false
		}
		return policy.InterfaceReroute{ENIID: e.ENIID, Nexthop: e.IP, SubnetID: e.SubnetID}, true
	}
	port, ok := intent.Ports[route.ENIID]
	if !ok || port.VPCID != route.VPCID {
		return policy.InterfaceReroute{}, false
	}
	if _, ok := intent.Subnets[port.SubnetID]; !ok {
		return policy.InterfaceReroute{}, false
	}
	return policy.InterfaceReroute{ENIID: port.PortID, Nexthop: port.PrivateIP, SubnetID: port.SubnetID}, true
}

// interfaceEntries is one entry route per outside destination and one
// no-route drop per appliance subnet that gives an entry route.
func interfaceEntries(intent IntentState, vpcID string, givers map[netip.Prefix]policy.InterfaceReroute) ([]nbdb.LogicalRouterPolicy, []nbdb.LogicalRouterStaticRoute) {
	var routes []nbdb.LogicalRouterStaticRoute
	subnets := map[string]struct{}{}
	for _, dest := range slices.SortedFunc(maps.Keys(givers), comparePrefix) {
		appliance := givers[dest]
		routes = append(routes, policy.InterfaceEntryRoute(vpcID, appliance, dest))
		subnets[appliance.SubnetID] = struct{}{}
	}
	var policies []nbdb.LogicalRouterPolicy
	for _, id := range slices.Sorted(maps.Keys(subnets)) {
		policies = append(policies, policy.InterfaceNoRoute(vpcID, intent.Subnets[id]))
	}
	return policies, routes
}
