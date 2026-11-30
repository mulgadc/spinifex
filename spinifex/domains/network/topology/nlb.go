package topology

import (
	"maps"
	"net/netip"

	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
)

// NLBGatewayPriority is the priority of the one gateway chassis that both
// transit ports of a mapping are bound to.
const NLBGatewayPriority = 20

// NLBTopologySpec is the closed service topology of one mapping. Scope is the
// service router name, and every owned row carries Tags as its external IDs.
type NLBTopologySpec struct {
	Scope          string
	Tags           map[string]string
	TransitTenant  netip.Prefix
	TransitService netip.Prefix
	TargetLeg      netip.Prefix
	GatewayChassis string
	ReturnPrefixes []netip.Prefix
}

// NLBClosedTopology gives the rows of spec: the transit switch and its two
// router-type ports, the tenant and service transit ports on one gateway
// chassis, the service router's target port, and one return route per prefix.
func NLBClosedTopology(spec NLBTopologySpec) ovn.NLBTopology {
	tenant, service, target := NLBTenantTransitPort(spec.Scope), NLBServiceTransitPort(spec.Scope), NLBServiceTargetPort(spec.Scope)
	routerPort := func(name string, p netip.Prefix, gateway bool) ovn.NLBRouterPort {
		rp := ovn.NLBRouterPort{Port: nbdb.LogicalRouterPort{
			Name:        name,
			MAC:         networkids.HashMAC(name),
			Networks:    []string{p.String()},
			ExternalIDs: maps.Clone(spec.Tags),
		}}
		if gateway {
			rp.Gateway = &nbdb.GatewayChassis{
				Name:        name + "-" + spec.GatewayChassis,
				ChassisName: spec.GatewayChassis,
				Priority:    NLBGatewayPriority,
				ExternalIDs: maps.Clone(spec.Tags),
			}
		}
		return rp
	}
	switchPort := func(routerPort string) nbdb.LogicalSwitchPort {
		return nbdb.LogicalSwitchPort{
			Name:        NLBSwitchPort(routerPort),
			Type:        "router",
			Addresses:   []string{"router"},
			Options:     map[string]string{"router-port": routerPort},
			ExternalIDs: maps.Clone(spec.Tags),
		}
	}
	t := ovn.NLBTopology{
		Transit:      nbdb.LogicalSwitch{Name: NLBTransitSwitch(spec.Scope), ExternalIDs: maps.Clone(spec.Tags)},
		TransitPorts: []nbdb.LogicalSwitchPort{switchPort(tenant), switchPort(service)},
		TenantPort:   routerPort(tenant, spec.TransitTenant, true),
		ServicePorts: []ovn.NLBRouterPort{routerPort(service, spec.TransitService, true), routerPort(target, spec.TargetLeg, false)},
		TargetPort:   switchPort(target),
	}
	for _, p := range spec.ReturnPrefixes {
		t.Routes = append(t.Routes, nbdb.LogicalRouterStaticRoute{
			IPPrefix:    p.String(),
			Nexthop:     spec.TransitTenant.Addr().String(),
			ExternalIDs: maps.Clone(spec.Tags),
		})
	}
	return t
}
