package reconcile

import (
	"cmp"
	"log/slog"
	"maps"
	"net/netip"
	"slices"

	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// ENIRouteIntent is one route Dest → eni on one subnet its table governs.
// Inside is set for a subnet-CIDR destination, which is connected.
type ENIRouteIntent struct {
	VPCID        string
	RouteTableID string
	SubnetID     string
	Dest         netip.Prefix
	Exclude      []netip.Prefix
	Inside       bool
	ENIID        string
	// EndpointID is set, and ENIID empty, for a route to a gateway load
	// balancer endpoint.
	EndpointID string
	// Edge is set, and SubnetID empty, for a route of the table associated
	// with the VPC's internet gateway.
	Edge bool
}

// loadInterfaceRoutes fans every interface route out over the subnets its
// table governs. A destination outside the VPC excludes the VPC range and the
// more specific gateway routes; a subnet-CIDR destination excludes nothing.
func loadInterfaceRoutes(
	vpcs map[string]topology.VPCSpec,
	subnets map[string]topology.SubnetSpec,
	routeTables []ec2routetable.RouteTableRecord,
) []ENIRouteIntent {
	targets := routeTableSubnets(subnets, routeTables)
	var out []ENIRouteIntent
	for _, rt := range routeTables {
		vpc, ok := vpcs[rt.VpcId]
		if !ok {
			continue
		}
		for _, r := range rt.Routes {
			if r.NetworkInterfaceId == "" && r.VpcEndpointId == "" {
				continue
			}
			dest, err := netip.ParsePrefix(r.DestinationCidrBlock)
			if err != nil {
				slog.Warn("reconcile/intent: interface route CIDR parse failed",
					"route_table_id", rt.RouteTableId, "cidr", r.DestinationCidrBlock, "err", err)
				continue
			}
			dest = dest.Masked()
			inside := dest.Bits() >= vpc.CIDR.Bits() && vpc.CIDR.Contains(dest.Addr())
			var exclude []netip.Prefix
			if !inside {
				exclude = gatewayExcludes(vpc.CIDR, dest, rt.Routes)
			}
			for _, subnetID := range slices.Sorted(maps.Keys(targets[rt.RouteTableId])) {
				out = append(out, ENIRouteIntent{
					VPCID: rt.VpcId, RouteTableID: rt.RouteTableId, SubnetID: subnetID,
					Dest: dest, Exclude: exclude, Inside: inside, ENIID: r.NetworkInterfaceId, EndpointID: r.VpcEndpointId,
				})
			}
			if ec2routetable.EdgeGateway(&rt) != "" && inside {
				out = append(out, ENIRouteIntent{
					VPCID: rt.VpcId, RouteTableID: rt.RouteTableId, Dest: dest, Inside: true,
					ENIID: r.NetworkInterfaceId, EndpointID: r.VpcEndpointId, Edge: true,
				})
			}
		}
	}
	slices.SortFunc(out, func(a, b ENIRouteIntent) int {
		return cmp.Or(cmp.Compare(a.SubnetID, b.SubnetID), comparePrefix(a.Dest, b.Dest))
	})
	return out
}
