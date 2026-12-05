package reconcile

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// Identity keys of the ordinary VPC router and subnet switch.
const (
	keyVPCID    = "spinifex:vpc_id"
	keySubnetID = "spinifex:subnet_id"
)

// NLBTopologyInput is the explicit closed-topology input of the selected
// mapping: the target's subnet, both /30 transit addresses, the service
// router's address on the target subnet, the gateway chassis and the client
// prefixes the service router returns through the tenant router.
type NLBTopologyInput struct {
	TargetSubnetID string
	TransitTenant  netip.Prefix
	TransitService netip.Prefix
	TargetLeg      netip.Prefix
	GatewayChassis string
	ReturnPrefixes []netip.Prefix
}

// transitHost reports whether p is one of the two usable host addresses of
// an IPv4 /30.
func transitHost(p netip.Prefix) bool {
	host := p.Masked().Addr().Next()
	return p.IsValid() && p.Addr().Is4() && p.Bits() == 30 && (p.Addr() == host || p.Addr() == host.Next())
}

// validateServiceTransit checks only the service router's transit address,
// the next hop of the VIP route.
func (in NLBTopologyInput) validateServiceTransit() error {
	if !transitHost(in.TransitService) {
		return fmt.Errorf("%w: service transit address must be a usable host address of an IPv4 /30", ErrNLBEvidence)
	}
	return nil
}

func (in NLBTopologyInput) validate() error {
	tt, ts := in.TransitTenant, in.TransitService
	switch {
	case in.TargetSubnetID == "":
		return fmt.Errorf("%w: topology input has no target subnet", ErrNLBEvidence)
	case in.GatewayChassis == "":
		return fmt.Errorf("%w: topology input has no gateway chassis", ErrNLBEvidence)
	case !transitHost(tt) || !transitHost(ts) || tt.Masked() != ts.Masked() || tt.Addr() == ts.Addr():
		return fmt.Errorf("%w: transit addresses must be the two usable host addresses of one IPv4 /30", ErrNLBEvidence)
	case !in.TargetLeg.IsValid() || !in.TargetLeg.Addr().Is4():
		return fmt.Errorf("%w: target leg must be an IPv4 interface address", ErrNLBEvidence)
	case len(in.ReturnPrefixes) == 0:
		return fmt.Errorf("%w: topology input has no return prefix", ErrNLBEvidence)
	}
	for i, p := range in.ReturnPrefixes {
		if !p.IsValid() || !p.Addr().Is4() || p != p.Masked() {
			return fmt.Errorf("%w: return prefix %s is not an IPv4 network", ErrNLBEvidence, p)
		}
		if slices.Contains(in.ReturnPrefixes[:i], p) {
			return fmt.Errorf("%w: return prefix %s is repeated", ErrNLBEvidence, p)
		}
	}
	return nil
}

// nlbParents are the shared tenant router and target switch as read and, with
// a policy input, the target's port group and ENI port and the tenant router's
// port on the target subnet.
type nlbParents struct {
	tenant ovn.NLBRouter
	target ovn.NLBSwitch
	group  nbdb.PortGroup
	port   nbdb.LogicalSwitchPort
	ret    nbdb.LogicalRouterPort
}

// readParents reads the mapping's tenant router and the target's subnet switch
// by their ordinary names, and refuses anything but one row of each identity.
// With a policy input, it then reads the target's port group and ports.
func (w *GuardedNLBWriter) readParents(ctx context.Context, c NLBCandidate) (nlbParents, error) {
	tenant, err := w.readTenant(ctx, c.VpcID)
	if err != nil {
		return nlbParents{}, err
	}
	subnet := w.Topology.TargetSubnetID
	switches, err := w.Receiver.ReadSwitches(ctx, topology.SubnetSwitch(subnet))
	if err != nil {
		return nlbParents{}, fmt.Errorf("read target switch: %w", err)
	}
	if len(switches) != 1 || switches[0].ExternalIDs[keySubnetID] != subnet || switches[0].ExternalIDs[keyVPCID] != c.VpcID {
		return nlbParents{}, fmt.Errorf("%w: no single target switch of %s in %s", ErrNLBEvidence, subnet, c.VpcID)
	}
	p := nlbParents{tenant: tenant, target: switches[0]}
	if w.Policy != nil {
		if err := w.readPolicyParents(ctx, c, &p); err != nil {
			return nlbParents{}, err
		}
	}
	return p, nil
}

// readTenant reads the VPC's ordinary router and refuses anything but one row
// of that VPC.
func (w *GuardedNLBWriter) readTenant(ctx context.Context, vpcID string) (ovn.NLBRouter, error) {
	routers, err := w.Receiver.ReadRouters(ctx, topology.VPCRouter(vpcID))
	if err != nil {
		return ovn.NLBRouter{}, fmt.Errorf("read tenant router: %w", err)
	}
	if len(routers) != 1 || routers[0].ExternalIDs[keyVPCID] != vpcID {
		return ovn.NLBRouter{}, fmt.Errorf("%w: no single tenant router of %s", ErrNLBEvidence, vpcID)
	}
	return routers[0], nil
}

func (w *GuardedNLBWriter) closedTopology(scope string, c NLBCandidate) ovn.NLBTopology {
	return topology.NLBClosedTopology(topology.NLBTopologySpec{
		Scope:          scope,
		Tags:           map[string]string{nlbKeyScope: scope, nlbKeyAllocation: c.AllocationToken},
		TransitTenant:  w.Topology.TransitTenant,
		TransitService: w.Topology.TransitService,
		TargetLeg:      w.Topology.TargetLeg,
		GatewayChassis: w.Topology.GatewayChassis,
		ReturnPrefixes: w.Topology.ReturnPrefixes,
	})
}

// topologyPresent reports whether want is exactly realized: true when every
// row, reference and attachment matches, false when no part exists. Any other
// state is evidence the writer cannot order after.
func topologyPresent(want ovn.NLBTopology, g ovn.NLBGraph, witness ovn.NLBRouter, p nlbParents) (bool, error) {
	if g.TopologyEmpty() && len(witness.Ports) == 0 && len(witness.StaticRoutes) == 0 {
		return false, nil
	}
	if err := topologyExact(want, g, witness, p); err != nil {
		return false, fmt.Errorf("%w: owned topology is partial or differs: %w", ErrNLBEvidence, err)
	}
	return true, nil
}

func topologyExact(want ovn.NLBTopology, g ovn.NLBGraph, witness ovn.NLBRouter, p nlbParents) error {
	lsps, err := byName(g.SwitchPorts, func(r nbdb.LogicalSwitchPort) string { return r.Name })
	if err != nil {
		return err
	}
	lrps, err := byName(g.RouterPorts, func(r nbdb.LogicalRouterPort) string { return r.Name })
	if err != nil {
		return err
	}
	gcs := map[string]nbdb.GatewayChassis{}
	for _, gc := range g.Gateways {
		gcs[gc.UUID] = gc
	}

	// A target switch with no UUID is gone, and with it the service port.
	gone := p.target.UUID == ""
	wantLSPs := slices.Clone(want.TransitPorts)
	if !gone {
		wantLSPs = append(wantLSPs, want.TargetPort)
	}
	if len(lsps) != len(wantLSPs) {
		return fmt.Errorf("%d switch ports, want %d", len(lsps), len(wantLSPs))
	}
	for _, w := range wantLSPs {
		got, ok := lsps[w.Name]
		if !ok || got.Type != w.Type || !slices.Equal(got.Addresses, w.Addresses) || !portEnabled(got) ||
			!maps.Equal(got.Options, w.Options) || !maps.Equal(got.ExternalIDs, w.ExternalIDs) {
			return fmt.Errorf("switch port %s differs", w.Name)
		}
	}
	wantLRPs := append([]ovn.NLBRouterPort{want.TenantPort}, want.ServicePorts...)
	if len(lrps) != len(wantLRPs) {
		return fmt.Errorf("%d router ports, want %d", len(lrps), len(wantLRPs))
	}
	gateways := 0
	for _, w := range wantLRPs {
		got, ok := lrps[w.Port.Name]
		if !ok || got.MAC != w.Port.MAC || !slices.Equal(got.Networks, w.Port.Networks) ||
			!maps.Equal(got.Options, w.Port.Options) || !maps.Equal(got.ExternalIDs, w.Port.ExternalIDs) || got.Peer != nil {
			return fmt.Errorf("router port %s differs", w.Port.Name)
		}
		if w.Gateway == nil {
			if len(got.GatewayChassis) != 0 {
				return fmt.Errorf("router port %s has a gateway chassis", w.Port.Name)
			}
			continue
		}
		gateways++
		if len(got.GatewayChassis) != 1 {
			return fmt.Errorf("router port %s has %d gateway chassis", w.Port.Name, len(got.GatewayChassis))
		}
		gc, ok := gcs[got.GatewayChassis[0]]
		if !ok || gc.Name != w.Gateway.Name || gc.ChassisName != w.Gateway.ChassisName ||
			gc.Priority != w.Gateway.Priority || !maps.Equal(gc.ExternalIDs, w.Gateway.ExternalIDs) {
			return fmt.Errorf("router port %s gateway chassis differs", w.Port.Name)
		}
	}
	if len(g.Gateways) != gateways {
		return fmt.Errorf("%d gateway chassis, want %d", len(g.Gateways), gateways)
	}

	if len(g.Switches) != 1 || g.Switches[0].Name != want.Transit.Name || !maps.Equal(g.Switches[0].ExternalIDs, want.Transit.ExternalIDs) {
		return fmt.Errorf("transit switch differs")
	}
	if !sameSet(g.Switches[0].Ports, uuidsOf(lsps, want.TransitPorts)) {
		return fmt.Errorf("transit switch ports differ")
	}
	if !slices.Contains(p.tenant.Ports, lrps[want.TenantPort.Port.Name].UUID) {
		return fmt.Errorf("tenant router does not hold its transit port")
	}
	if !gone && !slices.Contains(p.target.Ports, lsps[want.TargetPort.Name].UUID) {
		return fmt.Errorf("target switch does not hold the service port")
	}
	var servicePorts []string
	for _, w := range want.ServicePorts {
		servicePorts = append(servicePorts, lrps[w.Port.Name].UUID)
	}
	if !sameSet(witness.Ports, servicePorts) {
		return fmt.Errorf("service router ports differ")
	}

	if len(g.StaticRoutes) != len(want.Routes) {
		return fmt.Errorf("%d return routes, want %d", len(g.StaticRoutes), len(want.Routes))
	}
	var routes []string
	for _, w := range want.Routes {
		i := slices.IndexFunc(g.StaticRoutes, func(r nbdb.LogicalRouterStaticRoute) bool {
			return r.IPPrefix == w.IPPrefix && r.Nexthop == w.Nexthop && r.OutputPort == nil &&
				routePolicy(r) == routePolicy(w) && maps.Equal(r.ExternalIDs, w.ExternalIDs)
		})
		if i < 0 {
			return fmt.Errorf("return route %s differs", w.IPPrefix)
		}
		routes = append(routes, g.StaticRoutes[i].UUID)
	}
	if !sameSet(witness.StaticRoutes, routes) {
		return fmt.Errorf("service router routes differ")
	}
	return nil
}

// portEnabled is the effective enabled state: OVN treats an empty value as enabled.
func portEnabled(p nbdb.LogicalSwitchPort) bool { return p.Enabled == nil || *p.Enabled }

// routePolicy is the effective policy: OVN treats an empty value as dst-ip.
func routePolicy(r nbdb.LogicalRouterStaticRoute) string {
	if r.Policy == nil {
		return "dst-ip"
	}
	return *r.Policy
}

func byName[T any](rows []T, name func(T) string) (map[string]T, error) {
	out := make(map[string]T, len(rows))
	for _, r := range rows {
		n := name(r)
		if _, dup := out[n]; dup {
			return nil, fmt.Errorf("two rows named %s", n)
		}
		out[n] = r
	}
	return out, nil
}

func uuidsOf(lsps map[string]nbdb.LogicalSwitchPort, want []nbdb.LogicalSwitchPort) []string {
	out := make([]string, 0, len(want))
	for _, w := range want {
		out = append(out, lsps[w.Name].UUID)
	}
	return out
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
