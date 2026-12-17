package policy

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// Roles of an interface route's rows, and of the entry rows of a VPC with no
// internet gateway.
const (
	InterfaceRouteDropRole = "eni-route-drop"
	InterfaceRerouteRole   = "eni-reroute"
	InterfaceEntryRole     = "eni-entry"
	InterfaceNoRouteRole   = "eni-no-route"
	EndpointRouteDropRole  = "vpce-route-drop"
	EndpointRerouteRole    = "vpce-reroute"
)

// InterfaceReroute delivers a route's destination to an appliance interface.
type InterfaceReroute struct {
	ENIID    string
	Nexthop  netip.Addr
	SubnetID string
}

// InterfaceRouteSpec is one route D → eni on one subnet the table governs.
// Exclude is as for peering. Reroute is nil while the interface is gone.
// EndpointID is set for a route to a gateway load balancer endpoint.
type InterfaceRouteSpec struct {
	RouteTableID string
	SubnetID     string
	Dest         netip.Prefix
	Exclude      []netip.Prefix
	Reroute      *InterfaceReroute
	EndpointID   string
	// EdgeVPC is set, and SubnetID empty, for a route of a table associated
	// with the VPC's internet gateway: it matches traffic entering there.
	EdgeVPC string
}

// InterfaceRouteRows compiles one route to its drop and, while the interface
// exists, a reroute of all of D to it. They rank with peering's route rows.
func InterfaceRouteRows(spec InterfaceRouteSpec) []nbdb.LogicalRouterPolicy {
	dropRole, rerouteRole := InterfaceRouteDropRole, InterfaceRerouteRole
	if spec.EndpointID != "" {
		dropRole, rerouteRole = EndpointRouteDropRole, EndpointRerouteRole
	}
	inport, label := topology.SubnetRouterPort(spec.SubnetID), spec.SubnetID
	if spec.EdgeVPC != "" {
		inport = topology.GatewayRouterPort(spec.EdgeVPC)
		label = inport
	}
	rows := routeRowsAt(inport, spec.RouteTableID, label, spec.Dest, spec.Exclude, dropRole)
	r := spec.Reroute
	if r == nil {
		return rows
	}
	ids := map[string]string{
		"spinifex:rtb_id":      spec.RouteTableID,
		"spinifex:eni_id":      r.ENIID,
		"spinifex:output_port": topology.SubnetRouterPort(r.SubnetID),
		ovn.ExternalIDRole:     rerouteRole,
	}
	if spec.EndpointID != "" {
		ids["spinifex:vpce_id"] = spec.EndpointID
	}
	return append(rows, rerouteRowAt(inport, label, spec.Dest, spec.Dest, spec.Exclude, r.Nexthop, ids))
}

func isInterfaceRouteRow(p *nbdb.LogicalRouterPolicy) bool {
	switch p.ExternalIDs[ovn.ExternalIDRole] {
	case InterfaceRouteDropRole, InterfaceRerouteRole, EndpointRouteDropRole, EndpointRerouteRole:
		return true
	}
	return false
}

func interfaceEntryIDs(vpcID, role string) map[string]string {
	return map[string]string{ovn.ExternalIDENIRouteVPC: vpcID, ovn.ExternalIDRole: role}
}

// InterfaceEntryRoute lets a VPC router with no internet gateway carry dest to
// the policy stage, where the route rows decide it. The appliance is only the
// nexthop that gets the packet there.
func InterfaceEntryRoute(vpcID string, appliance InterfaceReroute, dest netip.Prefix) nbdb.LogicalRouterStaticRoute {
	port := topology.SubnetRouterPort(appliance.SubnetID)
	ids := interfaceEntryIDs(vpcID, InterfaceEntryRole)
	ids["spinifex:eni_id"] = appliance.ENIID
	ids["spinifex:route_dst"] = dest.String()
	return nbdb.LogicalRouterStaticRoute{IPPrefix: dest.String(), Nexthop: appliance.Nexthop.String(), OutputPort: &port, ExternalIDs: ids}
}

// InterfaceNoRoute drops what an entry route sends toward an appliance subnet
// and no reroute claims. Traffic to the subnet itself is connected and passes.
func InterfaceNoRoute(vpcID string, subnet topology.SubnetSpec) nbdb.LogicalRouterPolicy {
	return nbdb.LogicalRouterPolicy{
		Priority: PeeringNoRoutePriority,
		Match: fmt.Sprintf(`outport == %q && ip4.dst != %s`,
			topology.SubnetRouterPort(subnet.SubnetID), subnet.CIDR),
		Action:      "drop",
		Options:     map[string]string{},
		ExternalIDs: interfaceEntryIDs(vpcID, InterfaceNoRouteRole),
	}
}

func (m *peeringRouteManager) SyncInterfaceRoutes(ctx context.Context, vpcID string, want []nbdb.LogicalRouterPolicy) error {
	return m.syncRouteRows(ctx, vpcID, want, isInterfaceRouteRow)
}
