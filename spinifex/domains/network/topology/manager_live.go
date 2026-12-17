package topology

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strconv"
	"strings"

	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
)

// Option configures a liveManager at construction.
type Option func(*liveManager)

// WithDNSServer overrides the DHCP dns_server option emitted with each subnet's DHCPOptions row.
func WithDNSServer(fn func() string) Option {
	return func(m *liveManager) { m.dnsServer = fn }
}

// WithIPSec sets whether the overlay is IPsec-protected, which narrows the MTU
// advertised over DHCP. Defaults to true, matching network.ipsec_enabled.
func WithIPSec(enabled bool) Option {
	return func(m *liveManager) { m.ipsecEnabled = enabled }
}

// WithUnderlayMTU sets the fabric MTU the advertised guest MTU is derived from.
// Defaults to DefaultUnderlayMTU.
func WithUnderlayMTU(mtu int) Option {
	return func(m *liveManager) { m.underlayMTU = mtu }
}

// NewLiveManager returns a topology.Manager driving OVN via the given client.
func NewLiveManager(client ovn.Client, opts ...Option) Manager {
	m := &liveManager{
		ovn:          client,
		dnsServer:    defaultDNSServer,
		ipsecEnabled: true,
		underlayMTU:  DefaultUnderlayMTU,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

type liveManager struct {
	ovn          ovn.Client
	dnsServer    func() string
	ipsecEnabled bool
	underlayMTU  int
}

var _ Manager = (*liveManager)(nil)

func defaultDNSServer() string { return "{8.8.8.8, 1.1.1.1}" }

// EnsureVPC idempotently creates the OVN logical router for the VPC.
// Backfills ExternalIDs if the surviving row was created with empty metadata.
func (m *liveManager) EnsureVPC(ctx context.Context, spec VPCSpec) error {
	if m.ovn == nil {
		return fmt.Errorf("OVN client not connected")
	}
	if spec.VPCID == "" {
		return fmt.Errorf("EnsureVPC: empty VPCID")
	}
	routerName := VPCRouter(spec.VPCID)
	cidr := ""
	if spec.CIDR.IsValid() {
		cidr = spec.CIDR.String()
	}
	lr := &nbdb.LogicalRouter{
		Name: routerName,
		ExternalIDs: map[string]string{
			"spinifex:vpc_id": spec.VPCID,
			"spinifex:vni":    strconv.FormatInt(spec.VNI, 10),
			"spinifex:cidr":   cidr,
		},
	}
	existing, created, err := m.ovn.EnsureLogicalRouter(ctx, lr)
	if err != nil {
		return fmt.Errorf("ensure logical router %q: %w", routerName, err)
	}
	if created {
		slog.Info("topology: EnsureVPC created router", "router", routerName, "vpc_id", spec.VPCID, "cidr", cidr)
		return nil
	}
	if err := m.backfillRouterMetadata(ctx, existing, lr.ExternalIDs); err != nil {
		slog.Warn("topology: EnsureVPC metadata backfill failed",
			"router", routerName, "vpc_id", spec.VPCID, "err", err)
	}
	return nil
}

// backfillRouterMetadata fills empty ExternalIDs on the existing row so metadata
// from the race-loser isn't lost.
func (m *liveManager) backfillRouterMetadata(ctx context.Context, existing *nbdb.LogicalRouter, spec map[string]string) error {
	if existing.ExternalIDs == nil {
		existing.ExternalIDs = map[string]string{}
	}
	changed := false
	for k, v := range spec {
		if v == "" {
			continue
		}
		if cur := existing.ExternalIDs[k]; cur == "" {
			existing.ExternalIDs[k] = v
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return m.ovn.UpdateLogicalRouterExternalIDs(ctx, existing.Name, existing.ExternalIDs)
}

// DeleteVPC removes the OVN logical router for the VPC and cascades through
// any subnets that belong to it.
func (m *liveManager) DeleteVPC(ctx context.Context, vpcID string) error {
	if m.ovn == nil {
		return fmt.Errorf("OVN client not connected")
	}
	routerName := VPCRouter(vpcID)

	switches, err := m.ovn.ListLogicalSwitches(ctx)
	if err != nil {
		slog.Warn("topology: DeleteVPC list switches", "err", err)
	} else {
		for _, ls := range switches {
			if ls.ExternalIDs["spinifex:vpc_id"] != vpcID {
				continue
			}
			if err := m.ovn.DeleteLogicalSwitch(ctx, ls.Name); err != nil {
				slog.Warn("topology: DeleteVPC cascade switch", "switch", ls.Name, "err", err)
			}
		}
	}

	dhcpOpts, err := m.ovn.ListDHCPOptions(ctx)
	if err != nil {
		slog.Warn("topology: DeleteVPC list DHCP options", "err", err)
	} else {
		for _, opts := range dhcpOpts {
			if opts.ExternalIDs["spinifex:vpc_id"] != vpcID {
				continue
			}
			if err := m.ovn.DeleteDHCPOptions(ctx, opts.UUID); err != nil {
				slog.Warn("topology: DeleteVPC cascade DHCP", "uuid", opts.UUID, "err", err)
			}
		}
	}

	// The gateway switch port lives on the shared external switch, which the
	// vpc_id cascade above intentionally skips; remove it explicitly so deleting
	// the router below does not leave a dangling router-type LSP behind.
	gwSwitchPort := GatewaySwitchPort(vpcID)
	if err := m.ovn.DeleteLogicalSwitchPort(ctx, ExternalSwitchShared(), gwSwitchPort); err != nil {
		slog.Warn("topology: DeleteVPC remove gateway switch port", "port", gwSwitchPort, "err", err)
	}

	if err := m.ovn.DeleteLogicalRouter(ctx, routerName); err != nil {
		return fmt.Errorf("delete logical router %q: %w", routerName, err)
	}
	slog.Info("topology: DeleteVPC removed router", "router", routerName, "vpc_id", vpcID)
	return nil
}

// EnsureSubnet creates the OVN logical switch, subnet→VPC router port pair,
// and DHCP options for the subnet.
func (m *liveManager) EnsureSubnet(ctx context.Context, spec SubnetSpec) error {
	if m.ovn == nil {
		return fmt.Errorf("OVN client not connected")
	}
	if spec.SubnetID == "" || spec.VPCID == "" {
		return fmt.Errorf("EnsureSubnet: SubnetID/VPCID required")
	}
	if !spec.CIDR.IsValid() {
		return fmt.Errorf("EnsureSubnet: invalid CIDR for subnet %q", spec.SubnetID)
	}
	gwIP, prefixBits, err := SubnetGatewayCIDR(spec.CIDR)
	if err != nil {
		return fmt.Errorf("invalid subnet CIDR %q: %w", spec.CIDR, err)
	}
	cidr := spec.CIDR.String()
	gwCIDR := fmt.Sprintf("%s/%d", gwIP, prefixBits)
	routerMAC := networkids.HashMAC(spec.SubnetID)
	switchName := SubnetSwitch(spec.SubnetID)
	routerName := VPCRouter(spec.VPCID)
	routerPortName := SubnetRouterPort(spec.SubnetID)
	switchRouterPortName := SubnetSwitchRouterPort(spec.SubnetID)

	ls := &nbdb.LogicalSwitch{
		Name: switchName,
		ExternalIDs: map[string]string{
			"spinifex:subnet_id": spec.SubnetID,
			"spinifex:vpc_id":    spec.VPCID,
		},
	}
	_, created, err := m.ovn.EnsureLogicalSwitch(ctx, ls)
	if err != nil {
		return fmt.Errorf("ensure logical switch %q: %w", switchName, err)
	}
	if !created {
		return nil
	}

	lrp := &nbdb.LogicalRouterPort{
		Name:     routerPortName,
		MAC:      routerMAC,
		Networks: []string{gwCIDR},
		ExternalIDs: map[string]string{
			"spinifex:subnet_id": spec.SubnetID,
			"spinifex:vpc_id":    spec.VPCID,
		},
	}
	if err := m.ovn.CreateLogicalRouterPort(ctx, routerName, lrp); err != nil {
		_ = m.ovn.DeleteLogicalSwitch(ctx, switchName)
		return fmt.Errorf("create router port %q: %w", routerPortName, err)
	}

	lsp := &nbdb.LogicalSwitchPort{
		Name:      switchRouterPortName,
		Type:      "router",
		Addresses: []string{"router"},
		Options: map[string]string{
			"router-port": routerPortName,
		},
		ExternalIDs: map[string]string{
			"spinifex:subnet_id": spec.SubnetID,
			"spinifex:vpc_id":    spec.VPCID,
		},
	}
	if err := m.ovn.CreateLogicalSwitchPort(ctx, switchName, lsp); err != nil {
		_ = m.ovn.DeleteLogicalRouterPort(ctx, routerName, routerPortName)
		_ = m.ovn.DeleteLogicalSwitch(ctx, switchName)
		return fmt.Errorf("create switch router port %q: %w", switchRouterPortName, err)
	}

	dhcpOpts := &nbdb.DHCPOptions{
		Cidr:    cidr,
		Options: BuildSubnetDHCPOptions(gwIP, routerMAC, m.dnsServer(), m.underlayMTU, m.ipsecEnabled),
		ExternalIDs: map[string]string{
			"spinifex:subnet_id": spec.SubnetID,
			"spinifex:vpc_id":    spec.VPCID,
		},
	}
	if _, err := m.ovn.CreateDHCPOptions(ctx, dhcpOpts); err != nil {
		slog.Warn("topology: EnsureSubnet DHCP options create failed", "cidr", cidr, "err", err)
	}

	slog.Info("topology: EnsureSubnet created topology",
		"switch", switchName,
		"router_port", routerPortName,
		"gateway", gwCIDR,
		"subnet_id", spec.SubnetID,
	)
	return nil
}

// DeleteSubnet tears down the subnet's logical switch, router port, switch
// router port, and DHCP options.
func (m *liveManager) DeleteSubnet(ctx context.Context, spec SubnetSpec) error {
	if m.ovn == nil {
		return fmt.Errorf("OVN client not connected")
	}
	switchName := SubnetSwitch(spec.SubnetID)
	routerName := VPCRouter(spec.VPCID)
	routerPortName := SubnetRouterPort(spec.SubnetID)
	switchRouterPortName := SubnetSwitchRouterPort(spec.SubnetID)

	if err := m.ovn.DeleteLogicalSwitchPort(ctx, switchName, switchRouterPortName); err != nil {
		slog.Warn("topology: DeleteSubnet switch router port", "port", switchRouterPortName, "err", err)
	}
	if err := m.ovn.DeleteLogicalRouterPort(ctx, routerName, routerPortName); err != nil {
		slog.Warn("topology: DeleteSubnet router port", "port", routerPortName, "err", err)
	}
	// Subnet CIDRs overlap across VPCs and accounts, so only the subnet_id
	// external ID identifies this subnet's DHCP_Options rows.
	if spec.SubnetID != "" {
		dhcpOpts, err := m.ovn.ListDHCPOptions(ctx)
		if err != nil {
			slog.Warn("topology: DeleteSubnet list DHCP options", "subnet_id", spec.SubnetID, "err", err)
		}
		for _, opts := range dhcpOpts {
			if opts.ExternalIDs["spinifex:subnet_id"] != spec.SubnetID {
				continue
			}
			if err := m.ovn.DeleteDHCPOptions(ctx, opts.UUID); err != nil {
				slog.Warn("topology: DeleteSubnet DHCP options", "uuid", opts.UUID, "subnet_id", spec.SubnetID, "err", err)
			}
		}
	}
	if err := m.ovn.DeleteLogicalSwitch(ctx, switchName); err != nil {
		return fmt.Errorf("delete logical switch %q: %w", switchName, err)
	}
	slog.Info("topology: DeleteSubnet removed topology", "switch", switchName, "subnet_id", spec.SubnetID)
	return nil
}

// EnsurePort creates the ENI's LSP and joins initial SG port groups atomically.
// If the LSP already exists, converges SG memberships to avoid zero-ACL gaps.
func (m *liveManager) EnsurePort(ctx context.Context, spec PortSpec) error {
	if m.ovn == nil {
		return fmt.Errorf("OVN client not connected")
	}
	if spec.PortID == "" || spec.SubnetID == "" {
		return fmt.Errorf("EnsurePort: PortID/SubnetID required")
	}
	// A port in no port group matches no SG ACL, including the per-group
	// default-denies, so it would come up unrestricted.
	if len(spec.SGIDs) == 0 {
		return fmt.Errorf("EnsurePort: %q has no security groups", spec.PortID)
	}
	portName := Port(spec.PortID)
	switchName := SubnetSwitch(spec.SubnetID)

	if _, err := m.ovn.GetLogicalSwitchPort(ctx, portName); err == nil {
		if _, err := m.reconcilePortSGs(ctx, portName, spec.SGIDs); err != nil {
			return fmt.Errorf("reconcile SGs for existing port %q: %w", portName, err)
		}
		return nil
	}

	// This path cannot see the external guard, so it always sets the full
	// lock; the reconciler relaxes it once the guard is in place.
	addrStr := PortAddress(spec)
	lsp := &nbdb.LogicalSwitchPort{
		Name:         portName,
		Addresses:    []string{addrStr},
		PortSecurity: PortLock(spec, false),
		ExternalIDs: map[string]string{
			"spinifex:eni_id":    spec.PortID,
			"spinifex:subnet_id": spec.SubnetID,
			"spinifex:vpc_id":    spec.VPCID,
		},
	}
	if !spec.SuppressDHCP {
		if dhcpOpts, err := m.ovn.FindDHCPOptionsByExternalID(ctx, "spinifex:subnet_id", spec.SubnetID); err == nil {
			lsp.Dhcpv4Options = &dhcpOpts.UUID
		}
	}

	pgNames := make([]string, 0, len(spec.SGIDs))
	for _, sgID := range spec.SGIDs {
		pgNames = append(pgNames, SecurityGroupPortGroup(sgID))
	}
	if err := m.ovn.CreateLogicalSwitchPortInGroups(ctx, switchName, lsp, pgNames); err != nil {
		return fmt.Errorf("create logical switch port %q on %q: %w", portName, switchName, err)
	}
	slog.Info("topology: EnsurePort created LSP",
		"port", portName,
		"switch", switchName,
		"eni_id", spec.PortID,
		"ip", spec.PrivateIP.String(),
		"mac", spec.MAC.String(),
		"addr_str", addrStr,
		"sgs", spec.SGIDs,
		"port_groups", pgNames,
	)
	return nil
}

// DeletePort clears the ENI's port-group memberships and removes the LSP.
// Idempotent: an already-absent LSP (a retry, or a race with the reconciler's
// orphan prune) is a no-op success, not an error — mirrors owner ENI teardown
// tolerating an already-gone ENI.
func (m *liveManager) DeletePort(ctx context.Context, spec PortSpec) error {
	if m.ovn == nil {
		return fmt.Errorf("OVN client not connected")
	}
	portName := Port(spec.PortID)
	switchName := SubnetSwitch(spec.SubnetID)

	// Mirror EnsurePort's existence check: a Get that returns no error means
	// the port is present, so delete it; any error means it is already gone
	// (a retry, or a race with the reconciler's orphan prune) and we no-op.
	if _, err := m.ovn.GetLogicalSwitchPort(ctx, portName); err == nil {
		if _, err := m.reconcilePortSGs(ctx, portName, nil); err != nil {
			return fmt.Errorf("clear port group memberships for %q: %w", portName, err)
		}
		if err := m.ovn.DeleteLogicalSwitchPort(ctx, switchName, portName); err != nil {
			return fmt.Errorf("delete logical switch port %q on %q: %w", portName, switchName, err)
		}
		slog.Info("topology: DeletePort removed LSP",
			"port", portName,
			"switch", switchName,
			"eni_id", spec.PortID,
		)
		return nil
	}

	slog.Info("topology: DeletePort found no LSP, already gone", "port", portName, "eni_id", spec.PortID)
	return nil
}

// EnsureSGPortGroup idempotently creates the empty OVN port-group row for an SG.
// ACL programming is owned by network/policy.SecurityGroupManager.
func (m *liveManager) EnsureSGPortGroup(ctx context.Context, groupID string) error {
	if m.ovn == nil {
		return fmt.Errorf("OVN client not connected")
	}
	if groupID == "" {
		return fmt.Errorf("EnsureSGPortGroup: empty groupID")
	}
	pgName := SecurityGroupPortGroup(groupID)
	if _, _, err := m.ovn.EnsurePortGroup(ctx, pgName, nil); err != nil {
		return fmt.Errorf("ensure port group %s: %w", pgName, err)
	}
	slog.Info("topology: ensured SG port group", "pg", pgName, "group_id", groupID)
	return nil
}

// DeleteSGPortGroup clears ACLs then removes the port-group row; idempotent.
// ClearACLs must run first — libovsdb rejects dangling refs.
func (m *liveManager) DeleteSGPortGroup(ctx context.Context, groupID string) error {
	if groupID == "" {
		return fmt.Errorf("DeleteSGPortGroup: empty groupID")
	}
	return m.DeleteSGPortGroupByName(ctx, SecurityGroupPortGroup(groupID))
}

// DeleteSGPortGroupByName is the raw-name variant of DeleteSGPortGroup.
func (m *liveManager) DeleteSGPortGroupByName(ctx context.Context, pgName string) error {
	if m.ovn == nil {
		return fmt.Errorf("OVN client not connected")
	}
	if pgName == "" {
		return fmt.Errorf("DeleteSGPortGroupByName: empty pgName")
	}
	if _, err := m.ovn.GetPortGroup(ctx, pgName); err != nil {
		if errors.Is(err, ovn.ErrPortGroupNotFound) {
			return nil
		}
		return fmt.Errorf("get port group %s: %w", pgName, err)
	}
	if err := m.ovn.ClearACLs(ctx, pgName); err != nil {
		return fmt.Errorf("clear ACLs on %s: %w", pgName, err)
	}
	if err := m.ovn.DeletePortGroup(ctx, pgName); err != nil {
		return fmt.Errorf("delete port group %s: %w", pgName, err)
	}
	slog.Info("topology: deleted SG port group", "pg", pgName)
	return nil
}

// SetPortSecurityGroups reconciles the port's port-group memberships against
// the declared list.
func (m *liveManager) SetPortSecurityGroups(ctx context.Context, portID string, sgIDs []string) error {
	if m.ovn == nil {
		return fmt.Errorf("OVN client not connected")
	}
	// Stripping the last group would leave a live port unrestricted; teardown
	// goes through DeletePort, which clears memberships and removes the LSP.
	if len(sgIDs) == 0 {
		return fmt.Errorf("SetPortSecurityGroups: %q would be left in no port group", portID)
	}
	portName := Port(portID)
	if _, err := m.reconcilePortSGs(ctx, portName, sgIDs); err != nil {
		return fmt.Errorf("reconcile SGs for port %q: %w", portName, err)
	}
	return nil
}

// reconcilePortSGs applies the SG diff atomically to avoid zero-ACL gaps. Returns true if changed.
func (m *liveManager) reconcilePortSGs(ctx context.Context, lspName string, desiredSGs []string) (bool, error) {
	desired := make(map[string]struct{}, len(desiredSGs))
	for _, sgID := range desiredSGs {
		desired[SecurityGroupPortGroup(sgID)] = struct{}{}
	}

	currentNames, err := m.ovn.ListPortGroupsForPort(ctx, lspName)
	if err != nil {
		return false, fmt.Errorf("list current port groups for %s: %w", lspName, err)
	}
	current := make(map[string]struct{}, len(currentNames))
	for _, name := range currentNames {
		current[name] = struct{}{}
	}

	addPGs := make([]string, 0)
	for name := range desired {
		if _, ok := current[name]; !ok {
			addPGs = append(addPGs, name)
		}
	}
	removePGs := make([]string, 0)
	for name := range current {
		if _, ok := desired[name]; !ok {
			removePGs = append(removePGs, name)
		}
	}

	if len(addPGs) == 0 && len(removePGs) == 0 {
		return false, nil
	}

	if err := m.ovn.UpdatePortGroupMemberships(ctx, lspName, addPGs, removePGs); err != nil {
		return false, err
	}
	slog.Info("topology: reconciled port group memberships",
		"port", lspName,
		"added", addPGs,
		"removed", removePGs,
		"desired", desiredSGs,
	)
	return true, nil
}

// SubnetGatewayCIDR returns the .1 host IP and prefix length for an IPv4 subnet.
func SubnetGatewayCIDR(prefix netip.Prefix) (string, int, error) {
	if !prefix.IsValid() {
		return "", 0, fmt.Errorf("invalid prefix")
	}
	addr := prefix.Masked().Addr()
	if !addr.Is4() {
		return "", 0, fmt.Errorf("only IPv4 supported: %s", prefix)
	}
	bytes := addr.As4()
	bytes[3]++
	return netip.AddrFrom4(bytes).String(), prefix.Bits(), nil
}

// FormatDNSServerList renders an OVN dns_server value: "{ip1, ip2}".
func FormatDNSServerList(ips []string) string {
	if len(ips) == 0 {
		return defaultDNSServer()
	}
	return "{" + strings.Join(ips, ", ") + "}"
}
