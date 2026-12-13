package external

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"strconv"

	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// FlowsBarrier blocks until ovn-northd compiles NB→SB and chassis install flows.
// Production wraps `ovn-nbctl --wait=hv sync`; tests stub.
type FlowsBarrier func() error

// IGWManager attaches/detaches Internet Gateways to VPCs. Idempotent.
type IGWManager interface {
	AttachIGW(ctx context.Context, spec IGWSpec) error
	DetachIGW(ctx context.Context, vpcID string) error
	// EnsureSubnetEgress installs a Logical_Router_Policy rerouting traffic
	// from subnetID matching prefix via the IGW's gateway port. Idempotent.
	EnsureSubnetEgress(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error
	// RemoveSubnetEgress is the inverse. Idempotent.
	RemoveSubnetEgress(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error
	// EnsureNATGatewaySubnetEgress installs the NATGW egress policy at
	// SubnetEgressPriorityNATGW (lower than IGW). Requires AttachIGW first.
	EnsureNATGatewaySubnetEgress(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error
	// RemoveNATGatewaySubnetEgress is the inverse. Idempotent.
	RemoveNATGatewaySubnetEgress(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error
	// EnsureSubnetEgressDrop installs a DROP policy for subnets lacking a
	// 0.0.0.0/0 route table entry. Fires after lr_in_ip_routing. Idempotent.
	EnsureSubnetEgressDrop(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error
	// RemoveSubnetEgressDrop is the inverse. Idempotent.
	RemoveSubnetEgressDrop(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error
	// EnsureSystemInstanceEgress wires SNAT-only egress for a single instance
	// (instanceIP → externalIP). Installs a /32 reroute above the drop gate.
	// Requires AttachIGW first. Idempotent.
	EnsureSystemInstanceEgress(ctx context.Context, vpcID, subnetID, instanceIP, externalIP string) error
	// RemoveSystemInstanceEgress is the inverse. Idempotent.
	RemoveSystemInstanceEgress(ctx context.Context, vpcID, subnetID, instanceIP, externalIP string) error
	// EnsureEIPInstanceEgress installs a /32 reroute above the drop gate for an
	// EIP-backed instance — reroute only, no SNAT. The EIP's dnat_and_snat already
	// SNATs the instance, so the reroute alone lets the inbound connection's reply
	// (and instance-initiated egress) bypass the subnet drop gate. Idempotent.
	EnsureEIPInstanceEgress(ctx context.Context, vpcID, subnetID, instanceIP string) error
	// RebindGatewayIP moves the VPC gateway LRP onto a new external address
	// after its DHCP lease came back on a different IP. Idempotent; a no-op
	// when no gateway port is attached.
	RebindGatewayIP(ctx context.Context, vpcID, newIP string, prefixLen int) error
}

// RoutedIngressHooks report routed-NAT ingress changes to the host: Ensure when
// a VPC's gateway transit IP is set or re-asserted, Remove on detach. Both must
// be idempotent. Nil hooks (all other modes) are never called.
type RoutedIngressHooks struct {
	Ensure func(ctx context.Context, vpcID, vpcCIDR, gwLrpIP string) error
	Remove func(ctx context.Context, vpcID, vpcCIDR, gwLrpIP string) error
}

// IGWManagerConfig is the construction-time bag for igwManager.
// FlowsBarrier defaults to a no-op when nil.
type IGWManagerConfig struct {
	OVN           ovn.Client
	Routes        policy.RouteManager
	NAT           policy.NATManager
	Pool          *ExternalPoolConfig
	Allocator     GatewayIPAllocator
	Chassis       []string
	NATMode       policy.NATMode
	FlowsBarrier  FlowsBarrier
	RoutedIngress *RoutedIngressHooks
	// NexthopSeed installs a static OVN MAC binding for the gateway router's
	// upstream nexthop, removing the dependency on lazy dynamic ARP. Optional;
	// nil skips seeding.
	NexthopSeed func(ctx context.Context, lrpName, nexthopIP string) error
	// NexthopClear removes the static MAC bindings NexthopSeed wrote for the
	// gateway LRP. Optional; nil skips the removal.
	NexthopClear func(ctx context.Context, lrpName string) error
	// GatewayMTU is written to the gateway LRP's gateway_mtu option so OVN
	// emits ICMP frag-needed for oversized packets. 0 = do not manage the option.
	GatewayMTU int
}

type igwManager struct {
	ovn           ovn.Client
	routes        policy.RouteManager
	nat           policy.NATManager
	pool          *ExternalPoolConfig
	allocator     GatewayIPAllocator
	chassis       []string
	natMode       policy.NATMode
	barrier       FlowsBarrier
	routedIngress *RoutedIngressHooks
	nexthopSeed   func(ctx context.Context, lrpName, nexthopIP string) error
	nexthopClear  func(ctx context.Context, lrpName string) error
	gatewayMTU    int
}

var _ IGWManager = (*igwManager)(nil)

// NewIGWManager constructs an IGWManager from cfg.
func NewIGWManager(cfg IGWManagerConfig) (IGWManager, error) {
	switch {
	case cfg.OVN == nil:
		return nil, errors.New("IGWManager: OVN client required")
	case cfg.Routes == nil:
		return nil, errors.New("IGWManager: RouteManager required")
	case cfg.NAT == nil:
		return nil, errors.New("IGWManager: NATManager required")
	case cfg.Allocator == nil:
		return nil, errors.New("IGWManager: GatewayIPAllocator required")
	case cfg.NATMode == policy.NATModeUnknown:
		return nil, errors.New("IGWManager: NATMode unknown; resolve from host.Wiring.UplinkMode()")
	}
	barrier := cfg.FlowsBarrier
	if barrier == nil {
		barrier = func() error { return nil }
	}
	return &igwManager{
		ovn:           cfg.OVN,
		routes:        cfg.Routes,
		nat:           cfg.NAT,
		pool:          cfg.Pool,
		allocator:     cfg.Allocator,
		chassis:       cfg.Chassis,
		natMode:       cfg.NATMode,
		barrier:       barrier,
		routedIngress: cfg.RoutedIngress,
		nexthopSeed:   cfg.NexthopSeed,
		nexthopClear:  cfg.NexthopClear,
		gatewayMTU:    cfg.GatewayMTU,
	}, nil
}

// gatewayOwnsNAT reports whether the gateway chassis owns NAT for VM egress —
// true for centralized and routed modes, where the gateway LRP gets a real IP
// from the pool and the localnet advertises router NAT addresses.
func (m *igwManager) gatewayOwnsNAT() bool {
	return m.natMode == policy.NATModeCentralized || m.natMode == policy.NATModeRouted
}

// AttachIGW wires external connectivity for spec.VPCID onto the shared external
// switch: it ensures the singleton external switch + localnet, attaches the VPC
// gateway LRP via its own router-type switch port, installs the default route,
// binds gateway chassis, and waits on the flows barrier. Idempotent, and
// migration-safe: a VPC still bound to a legacy per-VPC switch re-attaches to the
// shared switch once the legacy switch is pruned.
func (m *igwManager) AttachIGW(ctx context.Context, spec IGWSpec) error {
	if spec.VPCID == "" {
		return errors.New("AttachIGW: VPCID required")
	}

	extSwitchName := topology.ExternalSwitchShared()
	extPortName := topology.ExternalLocalnetPortShared()
	gwPortName := topology.GatewayRouterPort(spec.VPCID)
	switchGWPortName := topology.GatewaySwitchPort(spec.VPCID)
	routerName := topology.VPCRouter(spec.VPCID)

	if err := m.ensureSharedExternal(ctx, extSwitchName, extPortName); err != nil {
		return err
	}

	// The gateway switch port on the shared switch is the per-VPC attach marker.
	if existing, err := m.ovn.GetLogicalSwitchPort(ctx, switchGWPortName); err == nil {
		// Converge rather than early-return: a VPC attached before EIPs were
		// advertised carries no nat-addresses, and nothing else recreates this
		// port, so its EIPs would stay invisible to the physical network.
		if err := m.ensureNATAdvertisement(ctx, existing); err != nil {
			return err
		}
		if err := m.ensureGatewayMTU(ctx, gwPortName); err != nil {
			return err
		}
		// OVN state survives reboots but host routes do not: re-run the routed
		// leg so reconcile's replayed attach re-ensures ingress + SNAT.
		if m.natMode == policy.NATModeRouted {
			if err := m.ensureRoutedLeg(ctx, spec.VPCID, m.gatewayLRPIP(ctx, spec.VPCID)); err != nil {
				return err
			}
		}
		slog.Debug("external: IGW already attached for VPC, skipping",
			"vpc_id", spec.VPCID, "gw_port", switchGWPortName)
		return nil
	}

	gwNetwork, wanNexthop, gwLrpIP, err := m.resolveGatewayNetwork(ctx, spec.VPCID)
	if err != nil {
		return err
	}

	// The gateway LRP may already exist (e.g. migrating off a legacy per-VPC
	// switch); create it only when absent so its allocated IP is preserved.
	createdLRP := false
	if _, err := m.ovn.GetLogicalRouterPort(ctx, gwPortName); err != nil {
		lrpExtIDs := map[string]string{
			"spinifex:vpc_id": spec.VPCID,
			"spinifex:igw_id": spec.InternetGatewayID,
			"spinifex:role":   "gateway",
		}
		if gwLrpIP != "" {
			lrpExtIDs[gatewayIPExtIDKey] = gwLrpIP
		}
		var lrpOpts map[string]string
		if m.gatewayMTU > 0 {
			lrpOpts = map[string]string{gatewayMTUOption: strconv.Itoa(m.gatewayMTU)}
		}
		if err := m.ovn.CreateLogicalRouterPort(ctx, routerName, &nbdb.LogicalRouterPort{
			Name:        gwPortName,
			MAC:         networkids.HashMAC(gwPortName),
			Networks:    []string{gwNetwork},
			ExternalIDs: lrpExtIDs,
			Options:     lrpOpts,
		}); err != nil {
			return fmt.Errorf("create gateway router port %s: %w", gwPortName, err)
		}
		createdLRP = true
	} else if err := m.ensureGatewayMTU(ctx, gwPortName); err != nil {
		return err
	}

	// nat-addresses is only honoured on a router-type port; OVN silently ignores
	// it on the localnet, which leaves EIPs unadvertised on the physical network.
	gwPortOpts := map[string]string{"router-port": gwPortName, natAdvertiseOption: "router"}
	if err := m.ovn.CreateLogicalSwitchPort(ctx, extSwitchName, &nbdb.LogicalSwitchPort{
		Name:      switchGWPortName,
		Type:      "router",
		Addresses: []string{"router"},
		Options:   gwPortOpts,
		ExternalIDs: map[string]string{
			"spinifex:vpc_id": spec.VPCID,
			"spinifex:igw_id": spec.InternetGatewayID,
			"spinifex:role":   "gateway",
		},
	}); err != nil {
		if createdLRP {
			_ = m.ovn.DeleteLogicalRouterPort(ctx, routerName, gwPortName)
		}
		return fmt.Errorf("create switch gateway port %s: %w", switchGWPortName, err)
	}

	if err := m.routes.AddDefaultRoute(ctx, spec.VPCID, wanNexthop, gwPortName); err != nil {
		return fmt.Errorf("add default route on %s: %w", routerName, err)
	}

	// Seed in every mode: in distributed mode the gateway LRP is link-local, and
	// some LAN routers ignore ARP from it. The link-local nexthop needs no seed.
	if m.nexthopSeed != nil && wanNexthop != "" && wanNexthop != linkLocalGatewayNexthop {
		if err := m.nexthopSeed(ctx, gwPortName, wanNexthop); err != nil {
			// Routed mode's nexthop is host-local, so nothing answers an ARP for
			// it and the seed is the only way egress ever resolves.
			if m.natMode == policy.NATModeRouted {
				slog.Error("external: seed nexthop MAC binding failed; routed-NAT egress will black-hole",
					"vpc_id", spec.VPCID, "gw_port", gwPortName, "nexthop", wanNexthop, "err", err)
			} else {
				slog.Warn("external: seed nexthop MAC binding failed; egress relies on dynamic ARP",
					"vpc_id", spec.VPCID, "gw_port", gwPortName, "nexthop", wanNexthop, "err", err)
			}
		}
	}

	// Routed mode: egress SNATs the VPC CIDR to the gateway LRP transit IP so
	// the host only ever masquerades the transit /24, and the host gets an
	// ingress route to the VPC CIDR. DetachIGW reverses both.
	if err := m.ensureRoutedLeg(ctx, spec.VPCID, gwLrpIP); err != nil {
		return err
	}

	if len(m.chassis) == 0 {
		slog.Warn("external: no chassis configured — gateway port has no chassis binding, external traffic will not flow",
			"vpc_id", spec.VPCID, "gw_port", gwPortName)
	}
	for i, chassis := range m.chassis {
		priority := max(20-(i*5), 1)
		if err := m.ovn.SetGatewayChassis(ctx, gwPortName, chassis, priority); err != nil {
			slog.Warn("external: failed to set gateway chassis",
				"gw_port", gwPortName, "chassis", chassis, "priority", priority, "err", err)
		}
	}

	slog.Info("external: attached internet gateway",
		"vpc_id", spec.VPCID,
		"igw_id", spec.InternetGatewayID,
		"ext_switch", extSwitchName,
		"gw_port", gwPortName,
		"lrp_network", gwNetwork,
		"wan_nexthop", wanNexthop,
		"chassis_count", len(m.chassis),
	)

	_ = m.barrier()
	return nil
}

// ensureRoutedLeg installs the routed-mode datapath legs for a VPC: the OVN
// SNAT (VPC CIDR → gateway LRP transit IP) and the host ingress route into
// it. No-op outside routed mode or without a gateway IP. Idempotent — the
// reconcile loop replays AttachIGW to re-ensure the SNAT.
func (m *igwManager) ensureRoutedLeg(ctx context.Context, vpcID, gwLrpIP string) error {
	if m.natMode != policy.NATModeRouted || gwLrpIP == "" {
		return nil
	}
	routerName := topology.VPCRouter(vpcID)
	router, err := m.ovn.GetLogicalRouter(ctx, routerName)
	if err != nil {
		return fmt.Errorf("get router %s for routed SNAT: %w", routerName, err)
	}
	vpcCIDR := router.ExternalIDs["spinifex:cidr"]
	if vpcCIDR == "" {
		return fmt.Errorf("routed NAT: router %s has no spinifex:cidr external_id", routerName)
	}
	if err := m.nat.AddSNAT(ctx, vpcID, vpcCIDR, gwLrpIP); err != nil {
		return fmt.Errorf("install routed SNAT %s -> %s: %w", vpcCIDR, gwLrpIP, err)
	}
	if m.routedIngress != nil && m.routedIngress.Ensure != nil {
		if err := m.routedIngress.Ensure(ctx, vpcID, vpcCIDR, gwLrpIP); err != nil {
			return fmt.Errorf("install routed ingress route %s via %s: %w", vpcCIDR, gwLrpIP, err)
		}
	}
	return nil
}

// RebindGatewayIP repoints the VPC gateway LRP at newIP. The LRP address is
// otherwise written once at attach and never revisited, so a lease re-issued on
// a different IP would leave the port answering ARP for an address nothing
// renews — burning it upstream and losing egress once the server reassigns it.
func (m *igwManager) RebindGatewayIP(ctx context.Context, vpcID, newIP string, prefixLen int) error {
	switch {
	case vpcID == "":
		return errors.New("RebindGatewayIP: vpcID required")
	case newIP == "":
		return errors.New("RebindGatewayIP: newIP required")
	case prefixLen <= 0:
		return fmt.Errorf("RebindGatewayIP: vpc %s: prefixLen must be positive, got %d", vpcID, prefixLen)
	}

	// A gw-lrp lease only exists because AttachIGW allocated one, so a missing
	// port means either an unreachable OVSDB or a detach that kept the lease —
	// both leave an address held with no owner, so neither is swallowed here.
	gwPortName := topology.GatewayRouterPort(vpcID)
	lrp, err := m.ovn.GetLogicalRouterPort(ctx, gwPortName)
	if err != nil {
		return fmt.Errorf("get gateway port %s to rebind onto %s: %w", gwPortName, newIP, err)
	}
	if lrp == nil {
		return fmt.Errorf("gateway port %s absent; cannot rebind vpc %s onto %s", gwPortName, vpcID, newIP)
	}

	network := fmt.Sprintf("%s/%d", newIP, prefixLen)
	if len(lrp.Networks) == 1 && lrp.Networks[0] == network && lrp.ExternalIDs[gatewayIPExtIDKey] == newIP {
		return nil
	}
	oldNetworks := lrp.Networks
	lrp.Networks = []string{network}
	if lrp.ExternalIDs == nil {
		lrp.ExternalIDs = map[string]string{}
	}
	lrp.ExternalIDs[gatewayIPExtIDKey] = newIP
	if err := m.ovn.UpdateLogicalRouterPort(ctx, lrp); err != nil {
		return fmt.Errorf("rebind gateway port %s to %s: %w", gwPortName, network, err)
	}

	// Routed mode pins the VPC SNAT and the host ingress route to the transit
	// IP. AddSNAT scrubs a stale row whose external IP changed, and the ingress
	// hook rewrites its route, so re-running the leg is enough.
	if err := m.ensureRoutedLeg(ctx, vpcID, newIP); err != nil {
		return err
	}
	if err := m.barrier(); err != nil {
		slog.Warn("external: flows barrier after gateway rebind failed", "vpc_id", vpcID, "gw_port", gwPortName, "err", err)
	}
	slog.Warn("external: gateway LRP rebound after DHCP lease moved",
		"vpc_id", vpcID, "gw_port", gwPortName, "old_networks", oldNetworks, "new_network", network)
	return nil
}

// gatewayLRPIP returns the transit IP of the VPC's gateway LRP — the stamped
// external_id, falling back to the host part of Networks[0]. Empty on miss.
func (m *igwManager) gatewayLRPIP(ctx context.Context, vpcID string) string {
	lrp, err := m.ovn.GetLogicalRouterPort(ctx, topology.GatewayRouterPort(vpcID))
	if err != nil || lrp == nil {
		return ""
	}
	if ip := lrp.ExternalIDs[gatewayIPExtIDKey]; ip != "" {
		return ip
	}
	if len(lrp.Networks) > 0 {
		if pfx, err := netip.ParsePrefix(lrp.Networks[0]); err == nil {
			return pfx.Addr().String()
		}
	}
	return ""
}

// natAdvertiseOption asks ovn-northd to publish the router's NAT external
// addresses on this port, which is what makes ovn-controller send a gratuitous
// ARP for an EIP.
//
// Needed in every NAT mode, not only the centralised ones. For a distributed
// dnat_and_snat northd scopes each entry with is_chassis_resident(<vif port>),
// so the GARP leaves from the chassis running the instance rather than the
// gateway — which is exactly right, and only happens if this is set.
const natAdvertiseOption = "nat-addresses"

// ensureNATAdvertisement adds the NAT advertisement option to a gateway switch
// port that predates it. Without it nothing announces an EIP when it moves, so
// any host on the segment keeps resolving it to the previous holder's MAC until
// its ARP cache ages out — a recycled EIP is unreachable for that whole window.
func (m *igwManager) ensureNATAdvertisement(ctx context.Context, port *nbdb.LogicalSwitchPort) error {
	if port == nil || port.Options[natAdvertiseOption] == "router" {
		return nil
	}
	if port.Options == nil {
		port.Options = map[string]string{}
	}
	port.Options[natAdvertiseOption] = "router"
	if err := m.ovn.UpdateLogicalSwitchPort(ctx, port); err != nil {
		return fmt.Errorf("set %s on %s: %w", natAdvertiseOption, port.Name, err)
	}
	slog.Info("external: enabled EIP advertisement on gateway port", "port", port.Name)
	return nil
}

// gatewayMTUOption makes OVN answer packets larger than this with ICMP
// frag-needed instead of silently dropping them at the gateway router.
const gatewayMTUOption = "gateway_mtu"

// ensureGatewayMTU converges the gateway_mtu option on a gateway LRP, leaving
// its other options untouched. A no-op when no gateway MTU is configured.
func (m *igwManager) ensureGatewayMTU(ctx context.Context, lrpName string) error {
	if m.gatewayMTU == 0 {
		return nil
	}
	lrp, err := m.ovn.GetLogicalRouterPort(ctx, lrpName)
	if err != nil {
		return fmt.Errorf("get gateway port %s to set %s: %w", lrpName, gatewayMTUOption, err)
	}
	want := strconv.Itoa(m.gatewayMTU)
	if lrp.Options[gatewayMTUOption] == want {
		return nil
	}
	opts := make(map[string]string, len(lrp.Options)+1)
	maps.Copy(opts, lrp.Options)
	opts[gatewayMTUOption] = want
	lrp.Options = opts
	if err := m.ovn.UpdateLogicalRouterPort(ctx, lrp); err != nil {
		return fmt.Errorf("set %s on %s: %w", gatewayMTUOption, lrpName, err)
	}
	slog.Info("external: set gateway MTU on gateway port", "port", lrpName, "mtu", m.gatewayMTU)
	return nil
}

// ensureSharedExternal idempotently creates the singleton shared external switch
// and its single localnet port. NAT advertisement lives on the per-VPC gateway
// port, not here — OVN ignores nat-addresses on a localnet port.
func (m *igwManager) ensureSharedExternal(ctx context.Context, switchName, portName string) error {
	extSwitch := &nbdb.LogicalSwitch{
		Name:        switchName,
		ExternalIDs: map[string]string{"spinifex:role": "external"},
	}
	if _, _, err := m.ovn.EnsureLogicalSwitch(ctx, extSwitch); err != nil {
		return fmt.Errorf("ensure shared external switch %s: %w", switchName, err)
	}
	// Converge rather than early-return: deployments created before NAT
	// advertisement moved to the gateway port still carry a stale nat-addresses
	// here, and it must not survive an upgrade.
	if existing, err := m.ovn.GetLogicalSwitchPort(ctx, portName); err == nil {
		if _, stale := existing.Options[natAdvertiseOption]; !stale {
			return nil
		}
		delete(existing.Options, natAdvertiseOption)
		if err := m.ovn.UpdateLogicalSwitchPort(ctx, existing); err != nil {
			return fmt.Errorf("clear stale %s on %s: %w", natAdvertiseOption, portName, err)
		}
		slog.Info("external: cleared stale nat-addresses from localnet port", "port", portName)
		return nil
	}
	if err := m.ovn.CreateLogicalSwitchPort(ctx, switchName, &nbdb.LogicalSwitchPort{
		Name:        portName,
		Type:        "localnet",
		Addresses:   []string{"unknown"},
		Options:     map[string]string{"network_name": "external"},
		ExternalIDs: map[string]string{"spinifex:role": "external-localnet"},
	}); err != nil {
		return fmt.Errorf("create shared localnet port %s: %w", portName, err)
	}
	return nil
}

// DetachIGW removes the VPC's gateway attachment — its switch port on the shared
// external switch, gateway LRP, default route, and SNAT — while preserving the
// shared external switch and localnet for other VPCs. Idempotent.
func (m *igwManager) DetachIGW(ctx context.Context, vpcID string) error {
	if vpcID == "" {
		return errors.New("DetachIGW: vpcID required")
	}

	extSwitchName := topology.ExternalSwitchShared()
	gwPortName := topology.GatewayRouterPort(vpcID)
	switchGWPortName := topology.GatewaySwitchPort(vpcID)
	routerName := topology.VPCRouter(vpcID)

	if err := m.routes.DeleteDefaultRoute(ctx, vpcID); err != nil {
		slog.Warn("external: delete default route failed", "router", routerName, "err", err)
	}

	if router, err := m.ovn.GetLogicalRouter(ctx, routerName); err == nil {
		vpcCIDR := router.ExternalIDs["spinifex:cidr"]
		if vpcCIDR != "" {
			if err := m.nat.DeleteSNAT(ctx, vpcID, vpcCIDR); err != nil {
				slog.Warn("external: delete IGW SNAT failed", "router", routerName, "cidr", vpcCIDR, "err", err)
			}
			if m.routedIngress != nil && m.routedIngress.Remove != nil {
				// gwLrpIP resolved before the LRP is deleted below — Remove
				// needs it to prove this VPC owns the host route it deletes.
				gwLrpIP := m.gatewayLRPIP(ctx, vpcID)
				if err := m.routedIngress.Remove(ctx, vpcID, vpcCIDR, gwLrpIP); err != nil {
					slog.Warn("external: remove routed ingress route failed", "cidr", vpcCIDR, "err", err)
				}
			}
		}
	} else {
		slog.Warn("external: get router for NAT cleanup failed", "router", routerName, "err", err)
	}

	// Static_MAC_Binding is a root table, so deleting the port leaves its rows.
	// Clear them while the port still marks the attachment, so a reattach that
	// runs after the port deletes keeps its new binding.
	if m.nexthopClear != nil {
		if err := m.nexthopClear(ctx, gwPortName); err != nil {
			slog.Warn("external: clear nexthop MAC bindings failed", "port", gwPortName, "err", err)
		}
	}
	if err := m.ovn.DeleteLogicalSwitchPort(ctx, extSwitchName, switchGWPortName); err != nil {
		slog.Warn("external: delete switch gateway port failed", "port", switchGWPortName, "err", err)
	}
	if err := m.ovn.DeleteLogicalRouterPort(ctx, routerName, gwPortName); err != nil {
		slog.Warn("external: delete gateway router port failed", "port", gwPortName, "err", err)
	}

	if err := m.allocator.Release(ctx, vpcID); err != nil {
		slog.Warn("external: allocator release failed", "vpc_id", vpcID, "err", err)
	}

	slog.Info("external: detached internet gateway", "vpc_id", vpcID)
	return nil
}

// EnsureSubnetEgress installs a per-subnet egress reroute policy on the VPC router.
// Idempotent.
func (m *igwManager) EnsureSubnetEgress(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error {
	return m.ensureSubnetEgressAtPriority(ctx, vpcID, subnetID, prefix, policy.SubnetEgressPriorityIGW, "EnsureSubnetEgress")
}

// RemoveSubnetEgress deletes the policy installed by EnsureSubnetEgress.
// Idempotent.
func (m *igwManager) RemoveSubnetEgress(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error {
	if vpcID == "" || subnetID == "" {
		return errors.New("RemoveSubnetEgress: vpcID and subnetID required")
	}
	return m.routes.DeleteSubnetEgress(ctx, vpcID, subnetID, prefix, m.rerouteExcludeCIDRs(ctx, vpcID))
}

// EnsureNATGatewaySubnetEgress installs the NATGW-priority egress policy
// (lower than IGW so IGW wins if both apply).
func (m *igwManager) EnsureNATGatewaySubnetEgress(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error {
	return m.ensureSubnetEgressAtPriority(ctx, vpcID, subnetID, prefix, policy.SubnetEgressPriorityNATGW, "EnsureNATGatewaySubnetEgress")
}

// RemoveNATGatewaySubnetEgress deletes the egress policy for (subnetID, prefix).
// Idempotent.
func (m *igwManager) RemoveNATGatewaySubnetEgress(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error {
	if vpcID == "" || subnetID == "" {
		return errors.New("RemoveNATGatewaySubnetEgress: vpcID and subnetID required")
	}
	return m.routes.DeleteSubnetEgress(ctx, vpcID, subnetID, prefix, m.rerouteExcludeCIDRs(ctx, vpcID))
}

// EnsureSubnetEgressDrop installs a drop policy for subnets lacking a 0.0.0.0/0
// route. Fires in lr_in_policy after routing; excludes VPC CIDR, link-local, multicast.
func (m *igwManager) EnsureSubnetEgressDrop(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error {
	if vpcID == "" || subnetID == "" {
		return errors.New("EnsureSubnetEgressDrop: vpcID and subnetID required")
	}
	return m.routes.AddSubnetEgressDrop(ctx, vpcID, policy.SubnetEgressDropSpec{
		SubnetID:     subnetID,
		Prefix:       prefix,
		ExcludeCIDRs: m.dropExcludeCIDRs(ctx, vpcID),
	})
}

// RemoveSubnetEgressDrop deletes the policy installed by
// EnsureSubnetEgressDrop. Idempotent.
func (m *igwManager) RemoveSubnetEgressDrop(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix) error {
	if vpcID == "" || subnetID == "" {
		return errors.New("RemoveSubnetEgressDrop: vpcID and subnetID required")
	}
	return m.routes.DeleteSubnetEgressDrop(ctx, vpcID, subnetID, prefix, m.dropExcludeCIDRs(ctx, vpcID))
}

func (m *igwManager) ensureSubnetEgressAtPriority(ctx context.Context, vpcID, subnetID string, prefix netip.Prefix, priority int, opName string) error {
	if vpcID == "" || subnetID == "" {
		return fmt.Errorf("%s: vpcID and subnetID required", opName)
	}
	_, nexthop, _, err := m.resolveGatewayNetwork(ctx, vpcID)
	if err != nil {
		return fmt.Errorf("resolve gateway network for %s: %w", vpcID, err)
	}
	if nexthop == "" {
		return fmt.Errorf("%s: no gateway nexthop available for %s (IGW not attached?)", opName, vpcID)
	}
	if err := m.routes.AddSubnetEgress(ctx, vpcID, policy.SubnetEgressSpec{
		SubnetID:     subnetID,
		Prefix:       prefix,
		Nexthop:      nexthop,
		OutputPort:   topology.GatewayRouterPort(vpcID),
		Priority:     priority,
		ExcludeCIDRs: m.rerouteExcludeCIDRs(ctx, vpcID),
	}); err != nil {
		return err
	}
	// The priority-1100 drop gate is installed while a subnet is routeless and
	// outranks both reroutes (IGW 1000, NATGW 900), so a gate left in place once
	// a route lands black-holes the subnet's egress before it reaches routing or
	// SNAT. Clear it now that this prefix has a reroute. Idempotent and
	// prefix-scoped: gates only exist for the default route, so a specific-prefix
	// reroute is a no-op and leaves the default gate intact.
	if err := m.RemoveSubnetEgressDrop(ctx, vpcID, subnetID, prefix); err != nil {
		return fmt.Errorf("%s: clear drop gate for %s: %w", opName, subnetID, err)
	}
	return nil
}

// EnsureSystemInstanceEgress installs a /32 reroute above the drop gate plus a plain
// snat (instanceIP → externalIP). No DNAT: the instance is not reachable inbound.
func (m *igwManager) EnsureSystemInstanceEgress(ctx context.Context, vpcID, subnetID, instanceIP, externalIP string) error {
	if vpcID == "" || subnetID == "" {
		return errors.New("EnsureSystemInstanceEgress: vpcID and subnetID required")
	}
	srcIP, err := netip.ParseAddr(instanceIP)
	if err != nil {
		return fmt.Errorf("EnsureSystemInstanceEgress: parse instance IP %q: %w", instanceIP, err)
	}
	if externalIP == "" {
		return errors.New("EnsureSystemInstanceEgress: externalIP required")
	}

	_, nexthop, _, err := m.resolveGatewayNetwork(ctx, vpcID)
	if err != nil {
		return fmt.Errorf("resolve gateway network for %s: %w", vpcID, err)
	}
	if nexthop == "" {
		return fmt.Errorf("EnsureSystemInstanceEgress: no gateway nexthop for %s (IGW not attached?)", vpcID)
	}

	if err := m.routes.AddSystemInstanceEgress(ctx, vpcID, policy.SystemInstanceEgressSpec{
		SubnetID:     subnetID,
		SrcIP:        srcIP,
		Prefix:       defaultRoutePrefix,
		Nexthop:      nexthop,
		OutputPort:   topology.GatewayRouterPort(vpcID),
		ExcludeCIDRs: m.vpcExcludeCIDRs(ctx, vpcID),
	}); err != nil {
		return fmt.Errorf("add system instance egress reroute: %w", err)
	}
	if err := m.nat.AddSystemInstanceSNAT(ctx, vpcID, instanceIP+"/32", externalIP); err != nil {
		return fmt.Errorf("add system instance egress snat: %w", err)
	}
	return nil
}

// RemoveSystemInstanceEgress deletes the policy + snat installed by
// EnsureSystemInstanceEgress. Idempotent.
func (m *igwManager) RemoveSystemInstanceEgress(ctx context.Context, vpcID, subnetID, instanceIP, externalIP string) error {
	if vpcID == "" || subnetID == "" {
		return errors.New("RemoveSystemInstanceEgress: vpcID and subnetID required")
	}
	srcIP, err := netip.ParseAddr(instanceIP)
	if err != nil {
		return fmt.Errorf("RemoveSystemInstanceEgress: parse instance IP %q: %w", instanceIP, err)
	}
	var firstErr error
	if err := m.routes.DeleteSystemInstanceEgress(ctx, vpcID, subnetID, srcIP, defaultRoutePrefix, m.vpcExcludeCIDRs(ctx, vpcID)); err != nil {
		firstErr = fmt.Errorf("delete system instance egress reroute: %w", err)
	}
	if err := m.nat.DeleteSystemInstanceSNAT(ctx, vpcID, instanceIP+"/32"); err != nil && firstErr == nil {
		firstErr = fmt.Errorf("delete system instance egress snat: %w", err)
	}
	return firstErr
}

// EnsureEIPInstanceEgress installs the /32 reroute above the drop gate for an EIP
// instance, without the plain SNAT EnsureSystemInstanceEgress adds: the EIP's
// dnat_and_snat already SNATs the instance, so the reroute alone is what lets the
// inbound connection's reply bypass the subnet drop gate (lr_in_policy runs before
// lr_out un-DNAT/SNAT, so the reply still carries its private source at the gate).
// Idempotent.
func (m *igwManager) EnsureEIPInstanceEgress(ctx context.Context, vpcID, subnetID, instanceIP string) error {
	if vpcID == "" || subnetID == "" {
		return errors.New("EnsureEIPInstanceEgress: vpcID and subnetID required")
	}
	srcIP, err := netip.ParseAddr(instanceIP)
	if err != nil {
		return fmt.Errorf("EnsureEIPInstanceEgress: parse instance IP %q: %w", instanceIP, err)
	}
	_, nexthop, _, err := m.resolveGatewayNetwork(ctx, vpcID)
	if err != nil {
		return fmt.Errorf("resolve gateway network for %s: %w", vpcID, err)
	}
	if nexthop == "" {
		return fmt.Errorf("EnsureEIPInstanceEgress: no gateway nexthop for %s (IGW not attached?)", vpcID)
	}
	return m.routes.AddSystemInstanceEgress(ctx, vpcID, policy.SystemInstanceEgressSpec{
		SubnetID:     subnetID,
		SrcIP:        srcIP,
		Prefix:       defaultRoutePrefix,
		Nexthop:      nexthop,
		OutputPort:   topology.GatewayRouterPort(vpcID),
		ExcludeCIDRs: m.vpcExcludeCIDRs(ctx, vpcID),
	})
}

// linkLocalCIDR / multicastCIDR are appended to drop-policy excludes so link-local
// and multicast are not killed by the per-subnet drop gate.
var (
	linkLocalCIDR      = netip.MustParsePrefix("169.254.0.0/16")
	multicastCIDR      = netip.MustParsePrefix("224.0.0.0/4")
	defaultRoutePrefix = netip.MustParsePrefix("0.0.0.0/0")
)

// dropExcludeCIDRs returns the exclusion list for a drop policy: VPC CIDR,
// link-local, and multicast.
func (m *igwManager) dropExcludeCIDRs(ctx context.Context, vpcID string) []netip.Prefix {
	excludes := []netip.Prefix{linkLocalCIDR, multicastCIDR}
	if vpc := m.vpcExcludeCIDRs(ctx, vpcID); len(vpc) > 0 {
		excludes = append(vpc, excludes...)
	}
	return excludes
}

// rerouteExcludeCIDRs returns the exclusion list for an egress reroute policy:
// VPC CIDR plus link-local (0.0.0.0/0 would otherwise divert link-local out the gateway).
func (m *igwManager) rerouteExcludeCIDRs(ctx context.Context, vpcID string) []netip.Prefix {
	excludes := m.vpcExcludeCIDRs(ctx, vpcID)
	return append(excludes, linkLocalCIDR)
}

// vpcExcludeCIDRs returns the VPC's primary CIDR from the LR ExternalIDs.
// Returns nil on lookup failure; caller installs policy without exclusions.
func (m *igwManager) vpcExcludeCIDRs(ctx context.Context, vpcID string) []netip.Prefix {
	router, err := m.ovn.GetLogicalRouter(ctx, topology.VPCRouter(vpcID))
	if err != nil || router == nil {
		return nil
	}
	cidr := router.ExternalIDs["spinifex:cidr"]
	if cidr == "" {
		return nil
	}
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return nil
	}
	return []netip.Prefix{prefix}
}

// resolveGatewayNetwork resolves the LRP network/nexthop/IP for the VPC gateway port.
func (m *igwManager) resolveGatewayNetwork(ctx context.Context, vpcID string) (network, nexthop, gwIP string, err error) {
	network = linkLocalGatewayNetwork
	nexthop = linkLocalGatewayNexthop

	if m.pool != nil && m.pool.Gateway != "" {
		nexthop = m.pool.Gateway
	}

	if !m.gatewayOwnsNAT() || m.pool == nil {
		return network, nexthop, "", nil
	}

	ip, prefix, allocNexthop, ok, allocErr := m.allocator.Allocate(ctx, vpcID, m.pool)
	if allocErr != nil {
		return "", "", "", fmt.Errorf("allocate gateway LRP IP: %w", allocErr)
	}
	if !ok {
		return network, nexthop, "", nil
	}
	if allocNexthop != "" {
		nexthop = allocNexthop
	}
	return fmt.Sprintf("%s/%d", ip, prefix), nexthop, ip, nil
}
