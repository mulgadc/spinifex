package topology

import (
	"fmt"
	"maps"
	"net/netip"
	"strconv"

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
		Transit:      ovn.NLBSwitch{Name: NLBTransitSwitch(spec.Scope), ExternalIDs: maps.Clone(spec.Tags)},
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

// Priorities of the policy rows of a mapping. The listener allow is above the
// VIP drop on the transit switch, and the target ingress is at the tenant allow tier.
const (
	NLBTransitDropPriority   = 1000
	NLBTransitAllowPriority  = 1100
	NLBTargetIngressPriority = 1000
	NLBReplyMarkPriority     = 100
	NLBReturnPolicyPriority  = 100
)

// NLBPolicySpec is the policy of one mapping's closed path: the listener's one
// IPv4 source prefix, the one authorized backend tuple, the target's port
// group and port, and the label that marks the target's replies.
type NLBPolicySpec struct {
	Scope          string
	Tags           map[string]string
	VIP            netip.Addr
	ListenerPort   int64
	Source         netip.Prefix
	Backend        netip.Addr
	BackendPort    int64
	TargetGroup    string
	TargetPort     string
	TargetSubnetID string
	ServiceTransit netip.Addr
	Label          int
}

// NLBServicePolicy gives the policy rows of spec. The transit switch drops the
// VIP from the tenant unless the listener rule allows it. The target ingress
// admits only the service port and labels the connection; the target switch
// marks its labelled replies, and the tenant router returns them to the service router.
// Each ACL is in tier 0 and has no options, and the mark has no bandwidth limit.
func NLBServicePolicy(spec NLBPolicySpec) ovn.NLBPolicy {
	tenant := fmt.Sprintf("inport == %q && ip4.dst == %s", NLBSwitchPort(NLBTenantTransitPort(spec.Scope)), spec.VIP)
	label := strconv.Itoa(spec.Label)
	return ovn.NLBPolicy{
		TransitACLs: []ovn.NLBACL{
			{Direction: "from-lport", Priority: NLBTransitDropPriority, Match: tenant, Action: "drop",
				Options: map[string]string{}, ExternalIDs: maps.Clone(spec.Tags)},
			{Direction: "from-lport", Priority: NLBTransitAllowPriority, Action: "allow", Options: map[string]string{},
				ExternalIDs: maps.Clone(spec.Tags),
				Match:       fmt.Sprintf("%s && ip4.src == %s && tcp && tcp.dst == %d", tenant, spec.Source, spec.ListenerPort)},
		},
		TargetACL: ovn.NLBACL{Direction: "to-lport", Priority: NLBTargetIngressPriority, Action: "allow-related",
			Label: spec.Label, Options: map[string]string{}, ExternalIDs: maps.Clone(spec.Tags),
			Match: fmt.Sprintf("outport == @%s && inport == %q && ip4.dst == %s && tcp && tcp.dst == %d",
				spec.TargetGroup, NLBSwitchPort(NLBServiceTargetPort(spec.Scope)), spec.Backend, spec.BackendPort)},
		Mark: ovn.NLBQoS{Direction: "from-lport", Priority: NLBReplyMarkPriority, Action: map[string]int{"mark": spec.Label},
			Bandwidth: map[string]int{}, ExternalIDs: maps.Clone(spec.Tags),
			Match: fmt.Sprintf("inport == %q && ct.est && ct.rpl && ct_label.label == %s", spec.TargetPort, label)},
		Return: nbdb.LogicalRouterPolicy{Priority: NLBReturnPolicyPriority, Action: "reroute", Nexthops: []string{spec.ServiceTransit.String()},
			ExternalIDs: maps.Clone(spec.Tags),
			Match:       fmt.Sprintf("inport == %q && pkt.mark == %s", SubnetRouterPort(spec.TargetSubnetID), label)},
	}
}

// NLBVIPRoute is the tenant router's route to a published VIP: the VIP /32
// through the service router's transit address.
func NLBVIPRoute(vip, serviceTransit netip.Addr, tags map[string]string) nbdb.LogicalRouterStaticRoute {
	return nbdb.LogicalRouterStaticRoute{
		IPPrefix:    netip.PrefixFrom(vip, 32).String(),
		Nexthop:     serviceTransit.String(),
		ExternalIDs: maps.Clone(tags),
	}
}
