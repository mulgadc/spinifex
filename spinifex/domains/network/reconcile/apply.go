package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
)

// Bounds for the post-rebind SB chassis-claim wait. Package vars so tests can shorten.
var (
	gatewayClaimTimeout  = 30 * time.Second
	gatewayClaimInterval = 2 * time.Second
)

// Bounds for the post-claim datapath-reachability wait. Package vars so tests can shorten.
var (
	gatewayDatapathTimeout  = 30 * time.Second
	gatewayDatapathInterval = 2 * time.Second
)

// Bounds for the guest-port SB Port_Binding convergence wait. Long enough to span
// a guest's post-reboot boot: the tap is replumbed several seconds after the host
// reconcile starts, so the window must outlast that. Package vars so tests shorten.
var (
	guestPortDatapathTimeout  = 45 * time.Second
	guestPortDatapathInterval = 5 * time.Second
)

// How many guest ports may wait for convergence at once. Bounded because each
// miss nudges a recompute, and an unbounded fan-out would nudge once per port.
var guestPortDatapathConcurrency = 8

// After this many recompute misses with a binding still down, the readiness loops
// check SB connectivity and, if the local ovn-controller is not "connected",
// escalate once to sb-cluster-state-reset. A recompute re-evaluates flows from the
// controller's current SB view, so it is a no-op against a stale-SB wedge — the
// reset re-syncs that view. Package var so tests can shrink it.
var sbResetEscalateAfter = 3

// Minimum gap between two sb-cluster-state-resets. Package var so tests shrink it.
var sbResetMinInterval = 2 * time.Minute

// Backoff applied to a guest port that burned its convergence deadline. Doubles
// per consecutive failure from the base and holds at the cap. Package vars so
// tests shorten them.
var (
	guestPortBackoffBase = time.Minute
	guestPortBackoffMax  = 30 * time.Minute
)

// portBackoffUntil reports whether lspName is inside its convergence backoff,
// and when that expires.
func (r *reconciler) portBackoffUntil(lspName string) (time.Time, bool) {
	r.portBackoffMu.Lock()
	defer r.portBackoffMu.Unlock()
	state, ok := r.portBackoff[lspName]
	if !ok || !time.Now().Before(state.until) {
		return time.Time{}, false
	}
	return state.until, true
}

// recordPortFailure counts another failed convergence for lspName and returns
// the new consecutive-failure count and the backoff now in force.
func (r *reconciler) recordPortFailure(lspName string) (int, time.Duration) {
	r.portBackoffMu.Lock()
	defer r.portBackoffMu.Unlock()
	if r.portBackoff == nil {
		r.portBackoff = map[string]portBackoffState{}
	}
	state := r.portBackoff[lspName]
	state.failures++
	backoff := guestPortBackoffBase << min(state.failures-1, 16)
	if backoff > guestPortBackoffMax || backoff <= 0 {
		backoff = guestPortBackoffMax
	}
	state.until = time.Now().Add(backoff)
	r.portBackoff[lspName] = state
	return state.failures, backoff
}

// clearPortBackoff drops any backoff for lspName, reporting whether one was held
// so the caller can log the recovery rather than a routine convergence.
func (r *reconciler) clearPortBackoff(lspName string) bool {
	r.portBackoffMu.Lock()
	defer r.portBackoffMu.Unlock()
	if _, ok := r.portBackoff[lspName]; !ok {
		return false
	}
	delete(r.portBackoff, lspName)
	return true
}

// eniIDFromPort recovers the ENI a guest port belongs to. Telemetry carried only
// the LSP name, which no operator can map back to a guest.
func eniIDFromPort(lspName string) string {
	return strings.TrimPrefix(lspName, "port-")
}

// errEmptyIntentSweep marks a sweep declined because the keep set it would have
// deleted against was wholly empty. Recorded on the pass so the refusal is
// visible as an unconverged class rather than only as a log line.
var errEmptyIntentSweep = errors.New("intent holds no records of this class; sweep would delete every live row")

// pluggedPorts lists the guest LSPs with a live tap on this host. An unwired
// hook returns an empty set, not an error: callers with no OVS (unit tests) then
// fall back to the empty-intent refusal alone.
func (r *reconciler) pluggedPorts(ctx context.Context) (map[string]struct{}, error) {
	if r.localPorts == nil {
		return nil, nil
	}
	return r.localPorts(ctx)
}

// reloadForPrune re-reads intent for an orphan sweep to compare against. Every
// sweep matches live OVN rows against the start-of-pass snapshot, which the apply
// phase can leave tens of seconds behind KV, so a resource created mid-pass looks
// orphaned. Callers union the result into their keep set and skip the sweep on
// error. A zero IntentState when no loader is wired unions nothing.
func (r *reconciler) reloadForPrune(ctx context.Context) (IntentState, error) {
	if r.reloadIntent == nil {
		return IntentState{}, nil
	}
	return r.reloadIntent(ctx)
}

// applyVPCs ensures every intent VPC has a LogicalRouter. Stray OVN-only
// routers are left alone.
func (r *reconciler) applyVPCs(ctx context.Context, intent IntentState, actual ActualState, res *passResult) {
	for vpcID, spec := range intent.VPCs {
		routerName := topology.VPCRouter(vpcID)
		if _, ok := actual.Routers[routerName]; !ok {
			lr := &nbdb.LogicalRouter{
				Name: routerName,
				ExternalIDs: map[string]string{
					"spinifex:vpc_id": vpcID,
					"spinifex:cidr":   spec.CIDR.String(),
				},
			}
			if _, _, err := r.ovn.EnsureLogicalRouter(ctx, lr); err != nil {
				slog.Error("reconcile/apply: ensure VPC router failed", "vpc_id", vpcID, "err", err)
				res.fail(classVPC, vpcID, err)
				continue
			}
			actual.Routers[routerName] = struct{}{}
			slog.Info("reconcile/apply: ensured VPC router", "vpc_id", vpcID, "router", routerName)
		}
	}
}

// applySubnets ensures every intent subnet has a LogicalSwitch, LRP, router LSP,
// and DHCPOptions row. Each step is idempotent.
func (r *reconciler) applySubnets(ctx context.Context, intent IntentState, actual ActualState, res *passResult) {
	for subnetID, spec := range intent.Subnets {
		switchName := topology.SubnetSwitch(subnetID)
		routerName := topology.VPCRouter(spec.VPCID)
		routerPortName := topology.SubnetRouterPort(subnetID)
		switchRouterPortName := topology.SubnetSwitchRouterPort(subnetID)

		gwIP, prefixBits, err := topology.SubnetGatewayCIDR(spec.CIDR)
		if err != nil {
			slog.Error("reconcile/apply: subnet gateway calc failed", "subnet_id", subnetID, "err", err)
			res.fail(classSubnet, subnetID, err)
			continue
		}
		gwCIDRString := fmt.Sprintf("%s/%d", gwIP, prefixBits)
		routerMAC := networkids.HashMAC(subnetID)

		if _, ok := actual.Switches[switchName]; !ok {
			ls := &nbdb.LogicalSwitch{
				Name: switchName,
				ExternalIDs: map[string]string{
					"spinifex:subnet_id": subnetID,
					"spinifex:vpc_id":    spec.VPCID,
				},
			}
			if _, _, err := r.ovn.EnsureLogicalSwitch(ctx, ls); err != nil {
				slog.Error("reconcile/apply: ensure subnet switch failed", "subnet_id", subnetID, "err", err)
				res.fail(classSubnet, subnetID, err)
				continue
			}
			actual.Switches[switchName] = struct{}{}
		}

		if _, ok := actual.RouterPorts[routerPortName]; !ok {
			lrp := &nbdb.LogicalRouterPort{
				Name:     routerPortName,
				MAC:      routerMAC,
				Networks: []string{gwCIDRString},
				ExternalIDs: map[string]string{
					"spinifex:subnet_id": subnetID,
					"spinifex:vpc_id":    spec.VPCID,
				},
			}
			if err := r.ovn.CreateLogicalRouterPort(ctx, routerName, lrp); err != nil {
				slog.Error("reconcile/apply: create subnet LRP failed", "subnet_id", subnetID, "err", err)
				res.fail(classSubnet, subnetID, err)
				continue
			}
			actual.RouterPorts[routerPortName] = struct{}{}
		}

		if _, err := r.ovn.GetLogicalSwitchPort(ctx, switchRouterPortName); err != nil {
			lsp := &nbdb.LogicalSwitchPort{
				Name:      switchRouterPortName,
				Type:      "router",
				Addresses: []string{"router"},
				Options: map[string]string{
					"router-port": routerPortName,
				},
				ExternalIDs: map[string]string{
					"spinifex:subnet_id": subnetID,
					"spinifex:vpc_id":    spec.VPCID,
				},
			}
			if err := r.ovn.CreateLogicalSwitchPort(ctx, switchName, lsp); err != nil {
				slog.Error("reconcile/apply: create subnet router-LSP failed", "subnet_id", subnetID, "err", err)
				res.fail(classSubnet, subnetID, err)
				continue
			}
		}

		want := topology.BuildSubnetDHCPOptions(gwIP, routerMAC, r.dnsServer, r.underlayMTU, r.ipsecEnabled)
		existing, err := r.ovn.FindDHCPOptionsByExternalID(ctx, "spinifex:subnet_id", subnetID)
		switch {
		case err != nil || existing == nil:
			opts := &nbdb.DHCPOptions{
				Cidr:    spec.CIDR.String(),
				Options: want,
				ExternalIDs: map[string]string{
					"spinifex:subnet_id": subnetID,
					"spinifex:vpc_id":    spec.VPCID,
				},
			}
			if _, dErr := r.ovn.CreateDHCPOptions(ctx, opts); dErr != nil {
				slog.Warn("reconcile/apply: create DHCP options failed (non-fatal)", "subnet_id", subnetID, "err", dErr)
				res.fail(classSubnet, subnetID, dErr)
			}
		case !maps.Equal(existing.Options, want):
			// Converge, don't leave create-time values in place. Toggling
			// network.ipsec_enabled moves the MTU, and a subnet left advertising
			// the wide figure on an encrypted path blackholes large segments.
			if dErr := r.ovn.UpdateDHCPOptionsOptions(ctx, existing.UUID, want); dErr != nil {
				slog.Warn("reconcile/apply: update DHCP options failed (non-fatal)", "subnet_id", subnetID, "err", dErr)
				res.fail(classSubnet, subnetID, dErr)
			} else {
				slog.Info("reconcile/apply: converged DHCP options", "subnet_id", subnetID, "mtu", want["mtu"])
			}
		}

		slog.Info("reconcile/apply: ensured subnet topology",
			"subnet_id", subnetID, "switch", switchName, "router_port", routerPortName)
	}
}

// applySGs ensures every intent SG has a port group; when pruneOrphans is true,
// deletes sg_* PGs with no matching intent SG. Startup passes false to avoid
// deleting in-flight resources before peer subscribers have converged.
func (r *reconciler) applySGs(ctx context.Context, intent IntentState, actual ActualState, pruneOrphans bool, res *passResult) {
	// The pass is the prefix-list sets' only membership writer, so it fills them
	// before applying the groups whose ACLs name them.
	if err := r.sg.ConvergePrefixLists(ctx); err != nil {
		slog.Error("reconcile/apply: ConvergePrefixLists failed", "err", err)
		res.fail(classSG, "prefix-lists", err)
	}
	for groupID, spec := range intent.SGs {
		if err := r.topology.EnsureSGPortGroup(ctx, groupID); err != nil {
			slog.Error("reconcile/apply: EnsureSGPortGroup failed", "sg", groupID, "err", err)
			res.fail(classSG, groupID, err)
			continue
		}
		actual.PortGroups[topology.SecurityGroupPortGroup(groupID)] = struct{}{}
		if err := r.sg.EnsureSG(ctx, spec); err != nil {
			slog.Error("reconcile/apply: EnsureSG failed", "sg", groupID, "err", err)
			res.fail(classSG, groupID, err)
		}
	}

	if !pruneOrphans {
		return
	}

	// An SG created after this pass snapshotted its intent is live but absent from
	// that snapshot, and sweeping its port group breaks every later ENI create in
	// the VPC. Union a re-read into the keep set; skip the sweep if it fails.
	fresh, err := r.reloadForPrune(ctx)
	if err != nil {
		slog.Error("reconcile/apply: fresh intent re-read failed; stopping the pass before the orphan port group prune", "err", err)
		res.halt(classSG, "orphan-prune", err)
		return
	}
	// The pass gate saw complete intent, but this later read may not be.
	if err := fresh.TopologyIncomplete; err != nil {
		slog.Error("reconcile/apply: refusing orphan port group sweep against partial intent", "err", err)
		res.halt(classSG, "orphan-prune", err)
		return
	}

	wantPGs := make(map[string]struct{}, len(intent.SGs)+len(fresh.SGs))
	for groupID := range intent.SGs {
		wantPGs[topology.SecurityGroupPortGroup(groupID)] = struct{}{}
	}
	for groupID := range fresh.SGs {
		wantPGs[topology.SecurityGroupPortGroup(groupID)] = struct{}{}
	}
	orphanPGs := make([]string, 0, len(actual.PortGroups))
	for pgName := range actual.PortGroups {
		if !portGroupIsManaged(pgName) {
			continue
		}
		if _, ok := wantPGs[pgName]; ok {
			continue
		}
		orphanPGs = append(orphanPGs, pgName)
	}
	// Same shape as the ENI port sweep: every VPC has a default SG, so no SGs at
	// all alongside live port groups is an unreadable bucket, not a real state.
	if len(orphanPGs) > 0 && len(wantPGs) == 0 {
		slog.Error("reconcile/apply: refusing orphan port group sweep — intent holds no SGs at all",
			"live_port_groups", len(orphanPGs))
		res.fail(classSG, "orphan-prune", errEmptyIntentSweep)
		return
	}
	for _, pgName := range orphanPGs {
		if err := r.topology.DeleteSGPortGroupByName(ctx, pgName); err != nil {
			slog.Warn("reconcile/apply: orphan DeleteSGPortGroupByName failed", "pg", pgName, "err", err)
			res.fail(classSG, pgName, err)
			continue
		}
		delete(actual.PortGroups, pgName)
		slog.Info("reconcile/apply: removed orphan port group", "pg", pgName)
	}
}

// desiredPortGroups maps an ENI's SGs to OVN port group names, erroring unless
// every one of them exists. An empty result is never valid: a port in no port
// group matches no SG ACL, including the per-group default-denies, so it would
// come up unrestricted.
func desiredPortGroups(spec topology.PortSpec, actual ActualState) ([]string, error) {
	if len(spec.SGIDs) == 0 {
		return nil, errors.New("ENI has no security groups")
	}
	pgNames := make([]string, 0, len(spec.SGIDs))
	var missing []string
	for _, sgID := range spec.SGIDs {
		pgName := topology.SecurityGroupPortGroup(sgID)
		if _, ok := actual.PortGroups[pgName]; !ok {
			missing = append(missing, pgName)
			continue
		}
		pgNames = append(pgNames, pgName)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("security group port groups missing in OVN: %s", strings.Join(missing, ", "))
	}
	return pgNames, nil
}

// applyPorts ensures each intent ENI has an LSP with PG memberships matching its
// SGIDs. Existing ports use diff-based UpdatePortGroupMemberships to avoid gaps.
// When pruneOrphans is true, ENI LSPs with no matching intent ENI are torn down;
// startup passes false so in-flight ports survive until subscribers converge.
// guarded names the VPCs whose external guard is in place; only their ports
// may drop the address lock.
func (r *reconciler) applyPorts(ctx context.Context, intent IntentState, actual ActualState, guarded map[string]bool, pruneOrphans bool, res *passResult) {
	for portID, spec := range intent.Ports {
		portName := topology.Port(portID)
		switchName := topology.SubnetSwitch(spec.SubnetID)
		desiredPGs, err := desiredPortGroups(spec, actual)
		if err != nil {
			// Fail closed. Every SG ACL, including the default-denies, hangs off
			// a port group, so a port in none of them is unrestricted.
			slog.Error("reconcile/apply: refusing port with unprogrammable policy", "port", portName, "err", err)
			res.fail(classPort, portName, err)
			continue
		}

		lock := topology.PortLock(spec, guarded[spec.VPCID])
		if spec.SourceDestCheckDisabled && !guarded[spec.VPCID] {
			res.fail(classPort, portName, fmt.Errorf("external guard of %s not in place; port keeps its address lock", spec.VPCID))
		}

		existing, err := r.ovn.GetLogicalSwitchPort(ctx, portName)
		if err != nil {
			addrStr := topology.PortAddress(spec)
			lsp := &nbdb.LogicalSwitchPort{
				Name:         portName,
				Addresses:    []string{addrStr},
				PortSecurity: lock,
				ExternalIDs: map[string]string{
					"spinifex:eni_id":    portID,
					"spinifex:subnet_id": spec.SubnetID,
					"spinifex:vpc_id":    spec.VPCID,
				},
			}
			if !spec.SuppressDHCP {
				if dhcpOpts, derr := r.ovn.FindDHCPOptionsByExternalID(ctx, "spinifex:subnet_id", spec.SubnetID); derr == nil && dhcpOpts != nil {
					lsp.Dhcpv4Options = &dhcpOpts.UUID
				}
			}
			if err := r.ovn.CreateLogicalSwitchPortInGroups(ctx, switchName, lsp, desiredPGs); err != nil {
				slog.Error("reconcile/apply: create ENI port failed", "port", portName, "err", err)
				res.fail(classPort, portName, err)
			}
			continue
		}

		if !spec.SuppressDHCP {
			r.convergePortDHCP(ctx, existing, spec.SubnetID, res)
		}
		r.convergePortSecurity(ctx, existing, lock, res)

		currentPGs, err := r.ovn.ListPortGroupsForPort(ctx, portName)
		if err != nil {
			slog.Warn("reconcile/apply: list port groups for port failed", "port", portName, "err", err)
			res.fail(classPort, portName, err)
			continue
		}
		addPGs, removePGs := diffSets(desiredPGs, currentPGs)
		if len(addPGs) == 0 && len(removePGs) == 0 {
			continue
		}
		if err := r.ovn.UpdatePortGroupMemberships(ctx, portName, addPGs, removePGs); err != nil {
			slog.Warn("reconcile/apply: update port group memberships failed", "port", portName, "err", err)
			res.fail(classPort, portName, err)
		}
	}

	if !pruneOrphans {
		return
	}
	r.pruneOrphanPorts(ctx, intent, res)
}

// convergePortDHCP points an existing LSP's dhcpv4_options at its subnet's
// current DHCP_Options row. The reference is weak, so deleting or recreating
// the row leaves the port without OVN DHCP until it is re-linked here.
func (r *reconciler) convergePortDHCP(ctx context.Context, lsp *nbdb.LogicalSwitchPort, subnetID string, res *passResult) {
	dhcpOpts, err := r.ovn.FindDHCPOptionsByExternalID(ctx, "spinifex:subnet_id", subnetID)
	if err != nil || dhcpOpts == nil {
		return
	}
	if lsp.Dhcpv4Options != nil && *lsp.Dhcpv4Options == dhcpOpts.UUID {
		return
	}
	lsp.Dhcpv4Options = &dhcpOpts.UUID
	if err := r.ovn.UpdateLogicalSwitchPort(ctx, lsp); err != nil {
		slog.Warn("reconcile/apply: re-link port DHCP options failed", "port", lsp.Name, "subnet_id", subnetID, "err", err)
		res.fail(classPort, lsp.Name, err)
		return
	}
	slog.Info("reconcile/apply: re-linked port DHCP options", "port", lsp.Name, "subnet_id", subnetID)
}

// convergePortSecurity sets an existing LSP's port_security to lock. It is
// written only at create, so a later change of the check reaches OVN here.
func (r *reconciler) convergePortSecurity(ctx context.Context, lsp *nbdb.LogicalSwitchPort, lock []string, res *passResult) {
	if slices.Equal(lsp.PortSecurity, lock) {
		return
	}
	lsp.PortSecurity = lock
	if err := r.ovn.UpdateLogicalSwitchPort(ctx, lsp); err != nil {
		slog.Warn("reconcile/apply: port security update failed", "port", lsp.Name, "err", err)
		res.fail(classPort, lsp.Name, err)
		return
	}
	slog.Info("reconcile/apply: converged port security", "port", lsp.Name, "port_security", lock)
}

// pruneOrphanPorts deletes guest LSPs whose spinifex:eni_id has no matching
// intent ENI, closing the create-only gap that leaks ports across instance
// terminate and host reinstall. DeletePort clears PG memberships then removes
// the LSP (composed cascade).
//
// The listing is live but intent is the start-of-pass snapshot, so an ENI created
// mid-pass looks orphaned against it. Re-read intent and union its ports into the
// keep set, skipping the sweep when the re-read fails.
func (r *reconciler) pruneOrphanPorts(ctx context.Context, intent IntentState, res *passResult) {
	lsps, err := r.ovn.ListLogicalSwitchPorts(ctx)
	if err != nil {
		slog.Warn("reconcile/apply: list LSPs for orphan prune failed", "err", err)
		res.fail(classPort, "orphan-prune", err)
		return
	}
	// Re-read after the listing, never before: the create path writes KV before it
	// creates the LSP, so intent read later than the listing covers every row in
	// it. Reading first leaves a window where a new ENI is listed but unknown.
	fresh, err := r.reloadForPrune(ctx)
	if err != nil {
		slog.Error("reconcile/apply: fresh intent re-read failed; stopping the pass before the orphan ENI port prune", "err", err)
		res.halt(classPort, "orphan-prune", err)
		return
	}
	if err := fresh.TopologyIncomplete; err != nil {
		slog.Error("reconcile/apply: refusing orphan ENI port sweep against partial intent", "err", err)
		res.halt(classPort, "orphan-prune", err)
		return
	}
	// Local OVS is the one liveness signal that does not come through the KV read
	// path this sweep is otherwise entirely driven by, so it is what catches a
	// read that failed rather than genuinely returning nothing. Skip the sweep if
	// it cannot be read: the fallback is deleting on intent alone.
	plugged, err := r.pluggedPorts(ctx)
	if err != nil {
		slog.Warn("reconcile/apply: local OVS port list failed; skipping orphan ENI port prune", "err", err)
		res.fail(classPort, "orphan-prune", err)
		return
	}

	orphans := make([]int, 0, len(lsps))
	for i := range lsps {
		eniID := lsps[i].ExternalIDs["spinifex:eni_id"]
		if eniID == "" {
			continue
		}
		if _, ok := intent.Ports[eniID]; ok {
			continue
		}
		if _, ok := fresh.Ports[eniID]; ok {
			continue
		}
		// A tap on this host means a running guest, which no absence from intent
		// can outvote.
		if _, live := plugged[lsps[i].Name]; live {
			slog.Warn("reconcile/apply: ENI absent from intent but its tap is plugged in here; keeping the port",
				"port", lsps[i].Name, "eni_id", eniID)
			continue
		}
		orphans = append(orphans, i)
	}
	// A failed read is indistinguishable from an empty bucket — a wedged KV
	// returned no keys while writes were still landing, and this swept every
	// guest. Every port orphaned at once against no ENIs at all is that, not a
	// fleet that vanished; leaking a stale row is the recoverable half.
	if len(orphans) > 0 && len(intent.Ports) == 0 && len(fresh.Ports) == 0 {
		slog.Error("reconcile/apply: refusing orphan ENI port sweep — intent holds no ENIs at all",
			"live_guest_ports", len(orphans))
		res.fail(classPort, "orphan-prune", errEmptyIntentSweep)
		return
	}
	for _, i := range orphans {
		eniID := lsps[i].ExternalIDs["spinifex:eni_id"]
		spec := topology.PortSpec{PortID: eniID, SubnetID: lsps[i].ExternalIDs["spinifex:subnet_id"]}
		if err := r.topology.DeletePort(ctx, spec); err != nil {
			slog.Warn("reconcile/apply: orphan ENI DeletePort failed", "port", lsps[i].Name, "err", err)
			res.fail(classPort, lsps[i].Name, err)
			continue
		}
		slog.Info("reconcile/apply: removed orphan ENI port", "port", lsps[i].Name, "eni_id", eniID)
	}
}

// applyIGWs ensures every intent IGW has OVN topology and rebinds chassis on
// existing IGWs. AttachIGW is idempotent and must run even when the gateway
// switch port already exists: its already-attached path re-ensures host state
// (routed-NAT ingress routes) that survives in OVN but not across reboots.
func (r *reconciler) applyIGWs(ctx context.Context, intent IntentState, actual ActualState, res *passResult) {
	for vpcID, spec := range intent.IGWs {
		if err := r.igw.AttachIGW(ctx, spec); err != nil {
			slog.Error("reconcile/apply: AttachIGW failed", "vpc_id", vpcID, "err", err)
			res.fail(classIGW, vpcID, err)
			continue
		}
		actual.ExternalSwch[vpcID] = struct{}{}
		// Confirmed only once the chassis rebind, the SB claim and the datapath
		// probe all report converged: AttachIGW returning nil is not proof the
		// gateway forwards, and the confirmation is one-way.
		if r.rebindGatewayChassis(ctx, vpcID, eipProbeIP(intent, vpcID), res) {
			r.reportIGWAttached(ctx, spec)
		}
	}
}

// reportIGWAttached confirms the attachment to the control plane so describes
// stop reporting one before it exists. Not a pass failure: the gateway is up,
// and a failed report is retried by the next pass rather than driving backoff.
func (r *reconciler) reportIGWAttached(ctx context.Context, spec external.IGWSpec) {
	// Steady state is every pass after the first, so a record already confirmed
	// must not cost a KV round trip per pass.
	if r.markAttached == nil || !spec.AttachPending {
		return
	}
	// A spec built outside the store carries no address to report against, so
	// its attachment would stay unconfirmed with no other signal.
	if spec.RecordKey == "" {
		slog.Warn("reconcile/apply: IGW spec has no record key; attachment cannot be confirmed",
			"vpc_id", spec.VPCID, "igw_id", spec.InternetGatewayID)
		return
	}
	if err := r.markAttached(ctx, spec.RecordKey, spec.VPCID); err != nil {
		slog.Warn("reconcile/apply: marking IGW attached failed",
			"vpc_id", spec.VPCID, "igw_id", spec.InternetGatewayID, "err", err)
	}
}

// eipProbeIP returns an associated EIP's external IP for vpcID, or "" if the VPC
// has none. Used as the gateway datapath probe target: an EIP exercises the NAT
// pipeline + WAN uplink, unlike the gateway LRP IP which OVN answers natively.
// Any associated EIP suffices; map order is irrelevant.
func eipProbeIP(intent IntentState, vpcID string) string {
	for _, spec := range intent.EIPs {
		if spec.VPCID == vpcID && spec.ExternalIP != "" {
			return spec.ExternalIP
		}
	}
	return ""
}

// rebindGatewayChassis re-asserts chassis priority tuples on the gateway LRP.
// Reports whether the gateway converged: no chassis to bind is not convergence,
// it is a node with nothing to verify against.
func (r *reconciler) rebindGatewayChassis(ctx context.Context, vpcID, eipIP string, res *passResult) bool {
	if len(r.chassis) == 0 {
		return false
	}
	gwPortName := topology.GatewayRouterPort(vpcID)
	lrp, err := r.ovn.GetLogicalRouterPort(ctx, gwPortName)
	if err != nil {
		slog.Warn("reconcile/apply: gateway LRP read failed; skipping chassis rebind and datapath gate",
			"vpc_id", vpcID, "port", gwPortName, "err", err)
		res.fail(classIGW, vpcID, err)
		return false
	}
	bound := true
	if err := r.ovn.SetGatewayChassisPriorities(ctx, gwPortName,
		topology.GatewayChassisPriorities(vpcID, r.chassis)); err != nil {
		slog.Warn("reconcile/apply: SetGatewayChassisPriorities failed", "vpc_id", vpcID, "chassis", r.chassis, "err", err)
		res.fail(classIGW, vpcID, err)
		bound = false
	}
	crPortName := topology.GatewayChassisRedirectPort(vpcID)
	claimed := r.ensureGatewayClaimed(ctx, crPortName)
	forwarding := r.ensureGatewayDatapath(ctx, vpcID, crPortName, gatewayLRPIP(lrp), eipIP)
	return bound && claimed && forwarding
}

// gatewayLRPIP returns the bare IPv4 of the gateway router port, parsed from its
// first CIDR network (e.g. "192.168.1.241/23" -> "192.168.1.241"). Empty when the
// LRP is nil or carries no network, which makes the datapath gate a no-op.
func gatewayLRPIP(lrp *nbdb.LogicalRouterPort) string {
	if lrp == nil || len(lrp.Networks) == 0 {
		return ""
	}
	ip, _, ok := strings.Cut(lrp.Networks[0], "/")
	if !ok {
		return ""
	}
	// A distributed-NAT gateway LRP is link-local and sits on no host-reachable
	// segment, so it is not a probe target — reporting none gates the check off.
	if addr, err := netip.ParseAddr(ip); err == nil && addr.IsLinkLocalUnicast() {
		return ""
	}
	return ip
}

// ensureGatewayDatapath verifies the external datapath actually forwards after the
// SB claim converges. A claimed chassisredirect binding is not proof the flows are
// installed: a boot race or a later ovn-controller restart can leave the WAN-glue
// veth admin-down or the EIP NAT flows stale, leaving every control-plane signal
// green while EIPs stay unreachable. Prefer probing an associated EIP — forcing an
// ARP of the dnat_and_snat external IP exercises the NAT pipeline + WAN uplink
// without a guest dependency, whereas the gateway LRP IP OVN answers natively and
// stays green even when the EIP datapath is dead. Fall back to the LRP IP when the
// VPC has no EIP. On a miss repair the uplink + recompute, then re-probe until a
// short deadline. Reports whether the datapath was observed forwarding; an
// unwired verifier, an unresolved probe target or a gateway on another chassis
// gates the check off and passes.
func (r *reconciler) ensureGatewayDatapath(ctx context.Context, vpcID, crPortName, gwIP, eipIP string) bool {
	if r.gwClaim == nil || (gwIP == "" && eipIP == "") {
		return true
	}
	// Both probes leave from this host's own uplink, so off the gateway chassis
	// they answer about the wrong node. Probing anyway is worse than not probing:
	// a repair would be aimed at a datapath this node does not own.
	local, err := r.gwClaim.GatewayPortLocal(ctx, crPortName)
	if err != nil {
		slog.Warn("reconcile/apply: gateway chassis locality check failed", "vpc_id", vpcID, "port", crPortName, "err", err)
		return true
	}
	if !local {
		slog.Info("reconcile/apply: gateway is on another chassis; skipping host-local datapath probe",
			"vpc_id", vpcID, "port", crPortName)
		return true
	}
	// The probe ARPs its target, so it has to name the address that is on the
	// wire — the same mapping the NAT rule is built from. On OCI the public half
	// of an allocation is on no interface anywhere and never answers.
	if eipIP != "" && r.datapathIP != nil {
		wire, err := r.datapathIP(ctx, eipIP)
		if err != nil {
			slog.Warn("reconcile/apply: resolving EIP datapath address failed; skipping datapath probe",
				"vpc_id", vpcID, "eip", eipIP, "err", err)
			return true
		}
		eipIP = wire
	}
	target := eipIP
	if target == "" {
		target = gwIP
	}
	probe := func() (bool, error) {
		if eipIP != "" {
			return r.gwClaim.EIPReachable(ctx, eipIP)
		}
		return r.gwClaim.GatewayReachable(ctx, gwIP)
	}
	deadline := time.Now().Add(gatewayDatapathTimeout)
	repaired := false
	for {
		reachable, err := probe()
		if err != nil {
			slog.Warn("reconcile/apply: gateway datapath probe failed", "vpc_id", vpcID, "target", target, "err", err)
			return false
		}
		if reachable {
			if repaired {
				slog.Info("reconcile/apply: gateway datapath recovered after uplink repair", "vpc_id", vpcID, "target", target)
			}
			return true
		}
		if !repaired {
			slog.Warn("reconcile/apply: gateway datapath unreachable despite SB claim; repairing uplink + forcing recompute",
				"vpc_id", vpcID, "target", target)
			if err := r.gwClaim.RepairDatapath(ctx); err != nil {
				slog.Warn("reconcile/apply: gateway datapath repair failed", "vpc_id", vpcID, "target", target, "err", err)
			}
			repaired = true
		}
		if time.Now().After(deadline) {
			slog.Error("reconcile/apply: gateway datapath did not recover after uplink repair; external connectivity degraded",
				"vpc_id", vpcID, "target", target, "timeout_ms", otelsetup.Millis(gatewayDatapathTimeout))
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(gatewayDatapathInterval):
		}
	}
}

// escalateSBReset issues a one-shot sb-cluster-state-reset when the local
// ovn-controller's SB client is wedged (status not "connected"). A recompute nudge
// cannot clear a stale-SB wedge — it re-evaluates flows from the same stale SB view
// — so a readiness loop that keeps missing checks connectivity and resets once.
// Returns true when a reset was issued (caller stops escalating); false when the SB
// is connected (recompute is the right tool) or the probe failed (retry next miss).
func (r *reconciler) escalateSBReset(ctx context.Context, logKV ...any) bool {
	r.sbResetMu.Lock()
	defer r.sbResetMu.Unlock()
	// One reset re-syncs the SB view for every port, so a second one moments
	// later answers a question the first already answered.
	if time.Since(r.sbResetLast) < sbResetMinInterval {
		return true
	}

	status, err := r.gwClaim.SBConnectionState(ctx)
	if err != nil {
		slog.Warn("reconcile/apply: SB connection-status probe failed during escalation", append(logKV, "err", err)...)
		return false
	}
	if status == "connected" {
		return false
	}
	slog.Warn("reconcile/apply: recompute not converging and SB not connected; escalating to sb-cluster-state-reset",
		append(logKV, "sb_status", status)...)
	if err := r.gwClaim.ResetSBClusterState(ctx); err != nil {
		slog.Warn("reconcile/apply: sb-cluster-state-reset failed", append(logKV, "err", err)...)
	}
	r.sbResetLast = time.Now()
	return true
}

// ensureGatewayClaimed polls the SB chassisredirect binding after SetGatewayChassis.
// An unclaimed binding after reboot makes floating IPs unreachable. Recompute on
// every miss, not once: after a fresh-VPC bring-up or a chassis flap a single early
// nudge fires before ovn-controller has processed the gateway_chassis update (or
// before the flapped chassis re-registers), so it never binds. Mirrors
// ensureGuestPortDatapath. Reports whether the binding is claimed; an unwired
// verifier gates the check off and passes.
func (r *reconciler) ensureGatewayClaimed(ctx context.Context, crPortName string) bool {
	if r.gwClaim == nil {
		return true
	}
	deadline := time.Now().Add(gatewayClaimTimeout)
	nudged := false
	misses := 0
	resetEscalated := false
	for {
		claimed, err := r.gwClaim.GatewayPortClaimed(ctx, crPortName)
		if err != nil {
			slog.Warn("reconcile/apply: gateway SB claim check failed", "port", crPortName, "err", err)
			return false
		}
		if claimed {
			if nudged {
				slog.Info("reconcile/apply: gateway SB chassis claim converged after recompute", "port", crPortName)
			}
			return true
		}
		slog.Warn("reconcile/apply: gateway SB binding unclaimed; nudging ovn-controller recompute", "port", crPortName)
		if err := r.gwClaim.NudgeRecompute(ctx); err != nil {
			slog.Warn("reconcile/apply: ovn-controller recompute nudge failed", "port", crPortName, "err", err)
		}
		nudged = true
		misses++
		if !resetEscalated && misses >= sbResetEscalateAfter {
			resetEscalated = r.escalateSBReset(ctx, "port", crPortName)
		}
		if time.Now().After(deadline) {
			slog.Error("reconcile/apply: gateway SB chassis claim did not converge; floating IPs may be unreachable",
				"port", crPortName, "timeout_ms", otelsetup.Millis(gatewayClaimTimeout))
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(gatewayClaimInterval):
		}
	}
}

// applyEIPs runs every floating IP through NATManager.AddEIP; idempotent. After the
// DNAT row is in place it gates on the guest ENI's SB Port_Binding: AddEIP only
// proves the gateway-chassis flow exists, not the gatewayLRP->guest hop, so a guest
// whose port has not converged (e.g. just after a host reboot) stays dark while
// every other signal is green.
func (r *reconciler) applyEIPs(ctx context.Context, intent IntentState, _ ActualState, res *passResult) {
	specs := r.floatingIPSpecs(intent)

	// The DNAT rows go in first and in order: AddEIP mutates NB and is the cheap
	// half, so serialising it costs nothing and keeps NB writes single-threaded.
	for _, spec := range specs {
		if err := r.nat.AddEIP(ctx, spec); err != nil {
			slog.Error("reconcile/apply: AddEIP failed", "external_ip", spec.ExternalIP, "logical_ip", spec.LogicalIP, "err", err)
			res.fail(classEIP, spec.ExternalIP, err)
		}
	}

	// The convergence waits run together. Each one can burn the full
	// guestPortDatapathTimeout, so serialising them made every port wait out
	// every port ahead of it: a guest whose neighbours are gone was dark for
	// N x 45s before its own probe even started.
	sem := make(chan struct{}, guestPortDatapathConcurrency)
	var wg sync.WaitGroup
	for _, spec := range specs {
		if r.guestPortIdle(spec, intent.IdlePorts) {
			continue
		}
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case sem <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-sem }()
			r.ensureGuestPortDatapath(ctx, spec)
		})
	}
	wg.Wait()
	r.forgetIdlePorts(specs)
}

// guestPortIdle reports whether spec's port belongs to a stopped or terminated
// instance, logging at Info only when that changes. Entering idle drops any held
// backoff, so the port is probed on the first pass after the instance starts.
func (r *reconciler) guestPortIdle(spec policy.EIPSpec, idle map[string]string) bool {
	if spec.PortName == "" {
		return false
	}
	instanceID, isIdle := idle[spec.PortName]

	r.portBackoffMu.Lock()
	_, wasIdle := r.idlePorts[spec.PortName]
	switch {
	case isIdle && !wasIdle:
		if r.idlePorts == nil {
			r.idlePorts = map[string]struct{}{}
		}
		r.idlePorts[spec.PortName] = struct{}{}
		delete(r.portBackoff, spec.PortName)
	case !isIdle && wasIdle:
		delete(r.idlePorts, spec.PortName)
	}
	r.portBackoffMu.Unlock()

	logKV := []any{"vpc_id", spec.VPCID, "lsp", spec.PortName, "eni_id", eniIDFromPort(spec.PortName),
		"external_ip", spec.ExternalIP, "logical_ip", spec.LogicalIP}
	switch {
	case isIdle && !wasIdle:
		slog.Info("reconcile/apply: guest port's instance is not running; not probing its datapath",
			append(logKV, "instance_id", instanceID)...)
	case isIdle:
		slog.Debug("reconcile/apply: guest port's instance still not running; not probing", logKV...)
	case wasIdle:
		slog.Info("reconcile/apply: guest port's instance is no longer stopped; probing its datapath again", logKV...)
	}
	return isIdle
}

// forgetIdlePorts drops idle marks for ports that no longer carry a public IP, so
// the set tracks live EIPs rather than every port ever seen.
func (r *reconciler) forgetIdlePorts(specs []policy.EIPSpec) {
	live := make(map[string]struct{}, len(specs))
	for _, spec := range specs {
		live[spec.PortName] = struct{}{}
	}
	r.portBackoffMu.Lock()
	defer r.portBackoffMu.Unlock()
	for lsp := range r.idlePorts {
		if _, ok := live[lsp]; !ok {
			delete(r.idlePorts, lsp)
		}
	}
}

// floatingIPSpecs is every dnat_and_snat the datapath must carry: user EIPs
// (intent.EIPs) plus auto-assigned/ELB public IPs recorded on ENIs (intent.Ports).
// Both need the same DNAT row and gatewayLRP->guest convergence, but only user EIPs
// were reconciled before — an auto-assigned IP's rule was created once at launch and
// never re-asserted, so a vpcd/OVN rebuild dropped it and its guest-port hop never
// converged (inbound DNATs at the gateway but never reaches the guest; ICMP is
// answered by the gateway LR, so ping works while TCP hangs). A user EIP on the same
// private IP in the same VPC wins; the auto-assigned entry is skipped to avoid a
// duplicate rule.
func (r *reconciler) floatingIPSpecs(intent IntentState) []policy.EIPSpec {
	specs := make([]policy.EIPSpec, 0, len(intent.EIPs)+len(intent.Ports))
	for _, spec := range intent.EIPs {
		specs = append(specs, spec)
	}
	for _, p := range intent.Ports {
		if !p.PublicIP.IsValid() {
			continue
		}
		logicalIP := p.PrivateIP.String()
		if _, hasEIP := intent.EIPs[eipIntentKey(p.VPCID, logicalIP)]; hasEIP {
			continue
		}
		specs = append(specs, policy.EIPSpec{
			VPCID:      p.VPCID,
			ExternalIP: p.PublicIP.String(),
			LogicalIP:  logicalIP,
			PortName:   topology.Port(p.PortID),
			MAC:        p.MAC.String(),
		})
	}
	return specs
}

// hostBindSpecs is every public address this node must plumb host state for:
// the floating IPs above, plus each NAT gateway's public address.
//
// A NAT gateway's address needs the same /32 route into OVN and the same
// proxy-ARP on the uplink as an EIP, and got neither: its OVN snat row was the
// only thing installed, so an egressing packet left with a source the host
// held no route back to and the masquerade rule — which matches the transit
// /24 alone — never saw. It is centralised by construction, carrying no port
// or MAC, so it takes the gateway-LRP path and every node plumbs it.
//
// Kept apart from floatingIPSpecs deliberately: that set is the complete list
// of addresses allowed to hold a dnat_and_snat row, and a NAT gateway holds an
// snat instead. Widening it would stop the sweep reclaiming a stale row on an
// address later reused as a gateway's.
func (r *reconciler) hostBindSpecs(intent IntentState) []policy.EIPSpec {
	specs := r.floatingIPSpecs(intent)

	seen := make(map[string]struct{}, len(specs))
	for _, s := range specs {
		seen[s.ExternalIP] = struct{}{}
	}
	// One NAT gateway emits a spec per associated subnet, so the same address
	// arrives repeatedly; bind it once.
	for _, gw := range intent.NATGWs {
		if gw.PublicIP == "" {
			continue
		}
		if _, dup := seen[gw.PublicIP]; dup {
			continue
		}
		seen[gw.PublicIP] = struct{}{}
		specs = append(specs, policy.EIPSpec{
			VPCID:       gw.VPCID,
			ExternalIP:  gw.PublicIP,
			GatewayHeld: true,
		})
	}
	// A public load balancer address is held by the gateway in the same way.
	for _, ip := range slices.Sorted(maps.Keys(intent.NLBPublic)) {
		if _, dup := seen[ip]; dup {
			continue
		}
		seen[ip] = struct{}{}
		specs = append(specs, policy.EIPSpec{VPCID: intent.NLBPublic[ip].VPCID, ExternalIP: ip, GatewayHeld: true})
	}
	return specs
}

// pruneOrphanEIPs sweeps dnat_and_snat rows intent no longer accounts for.
// vpc.delete-nat is fire-and-forget and can be lost, so a row survives its own
// teardown in two shapes: the whole ENI went away (VPC torn down, instance
// terminated), or the ENI is still running and only the address was released.
// The owner set catches the first; the external-IP set catches the second, which
// a live-port test alone can never see — a disassociate is exactly the case where
// the port stays live. AddEIP is the sole writer of dnat_and_snat, so
// floatingIPSpecs is the complete set of addresses that may legitimately hold one.
//
// Ports are keyed the same way floatingIPSpecs derives PortName
// (topology.Port(p.PortID) for auto-assigned ports, e.PortName for user EIPs), so a
// currently-live auto-assigned EIP is never pruned.
//
// PruneOrphanEIPs lists OVN NAT rows live, but the intent handed to a prune pass is
// snapshotted at the start of the pass and the apply phase can block for tens of
// seconds (guest-port datapath waits). A guest launched during that window has a
// live dnat_and_snat row — created synchronously at launch — that the stale snapshot
// does not carry, so matching live rows against the snapshot alone sweeps the fresh
// row and blackholes the guest's public IP. Re-read intent (when a loader is wired)
// and union it in so a mid-pass launch counts as live; skip the prune entirely if the
// re-read fails rather than risk a false sweep against a snapshot known to be stale.
func (r *reconciler) pruneOrphanEIPs(ctx context.Context, intent IntentState, res *passResult) {
	live := policy.LiveEIPs{
		Ports:       make(map[string]struct{}, len(intent.Ports)+len(intent.EIPs)),
		ExternalIPs: make(map[string]struct{}, len(intent.Ports)+len(intent.EIPs)),
	}
	r.addLive(live, intent)
	fresh, err := r.reloadForPrune(ctx)
	if err != nil {
		slog.Error("reconcile/apply: fresh intent re-read failed; stopping the pass before the orphan EIP prune", "err", err)
		res.halt(classEIP, "orphan-prune", err)
		return
	}
	// The NAT sweep also removes host bindings, so this guards both.
	if err := fresh.TopologyIncomplete; err != nil {
		slog.Error("reconcile/apply: refusing orphan EIP sweep against partial intent", "err", err)
		res.halt(classEIP, "orphan-prune", err)
		return
	}
	r.addLive(live, fresh)
	if pruned, err := r.nat.PruneOrphanEIPs(ctx, live); err != nil {
		slog.Warn("reconcile/apply: orphan EIP prune failed", "err", err)
		res.fail(classEIP, "orphan-prune", err)
	} else if pruned > 0 {
		slog.Info("reconcile/apply: pruned orphan dnat_and_snat rows", "count", pruned)
	}
}

// addLive unions intent into the prune's live set: every owning-port name —
// auto-assigned/ELB ports keyed as topology.Port(portID), user EIP ports by their
// stamped PortName — and every external IP floatingIPSpecs would install. Keyed
// identically to the dnat_and_snat spinifex:logical_port stamp so the prune matches
// a live row to its owner.
func (r *reconciler) addLive(live policy.LiveEIPs, intent IntentState) {
	for portID := range intent.Ports {
		live.Ports[topology.Port(portID)] = struct{}{}
	}
	for _, e := range intent.EIPs {
		if e.PortName != "" {
			live.Ports[e.PortName] = struct{}{}
		}
	}
	// hostBindSpecs, not floatingIPSpecs: the set also gates the host-ingress
	// sweep this prune runs, and a NAT gateway's address holds host state with
	// no ENI and no dnat_and_snat row behind it. Built from the narrower set it
	// read as absent from intent, so every drift pass tore down the ingress of
	// every live NAT gateway and left it dark until the next host EIP tick.
	for _, spec := range r.hostBindSpecs(intent) {
		live.ExternalIPs[spec.ExternalIP] = struct{}{}
	}
}

// applyPublicInstanceEgress exempts every public-IP instance from its subnet egress
// drop gate. Public IPs come from two disjoint sources: auto-assigned and ELB
// addresses recorded on the ENI (intent.Ports) and user EIPs in the EIP bucket
// (intent.EIPs). Both need the same /32 reroute above the gate.
func (r *reconciler) applyPublicInstanceEgress(ctx context.Context, intent IntentState, _ ActualState, res *passResult) {
	for _, p := range intent.Ports {
		if p.PublicIP.IsValid() {
			r.ensureEIPEgressExemption(ctx, intent, p.VPCID, p.SubnetID, p.PrivateIP.String(), res)
		}
	}
	for _, e := range intent.EIPs {
		r.ensureEIPEgressExemption(ctx, intent, e.VPCID, subnetIDForIP(intent.Subnets, e.VPCID, e.LogicalIP), e.LogicalIP, res)
	}
}

// ensureEIPEgressExemption punches a public-IP instance through its subnet's egress
// drop gate. The drop gate (installed for an IGW-attached subnet with no 0.0.0.0/0
// route) drops the instance's WAN-bound traffic — including the reply leg of an
// inbound connection, since lr_in_policy runs before lr_out un-DNAT/SNAT so the reply
// still carries its private source at the gate. A /32 reroute above the gate restores
// the datapath; the instance's dnat_and_snat supplies SNAT. Scoped to subnets that
// actually carry a drop gate: routed subnets egress via their priority-1000 reroute
// and need no exemption, so the gate presence bounds the blast radius.
func (r *reconciler) ensureEIPEgressExemption(ctx context.Context, intent IntentState, vpcID, subnetID, instanceIP string, res *passResult) {
	if subnetID == "" {
		slog.Warn("reconcile/apply: public instance maps to no subnet; skipping egress exemption",
			"vpc_id", vpcID, "instance_ip", instanceIP)
		return
	}
	if _, gated := intent.DropGates[subnetEgressKey(subnetID, netip.MustParsePrefix("0.0.0.0/0"))]; !gated {
		return
	}
	if err := r.igw.EnsureEIPInstanceEgress(ctx, vpcID, subnetID, instanceIP); err != nil {
		slog.Error("reconcile/apply: EnsureEIPInstanceEgress failed",
			"vpc_id", vpcID, "subnet_id", subnetID, "instance_ip", instanceIP, "err", err)
		res.fail(classPublicEgress, instanceIP, err)
	}
}

// subnetIDForIP returns the SubnetID in vpcID whose CIDR contains ip, or "" if
// none match. VPC CIDRs overlap across tenants, so the CIDR alone is ambiguous.
func subnetIDForIP(subnets map[string]topology.SubnetSpec, vpcID, ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ""
	}
	for _, s := range subnets {
		if s.VPCID == vpcID && s.CIDR.IsValid() && s.CIDR.Contains(addr) {
			return s.SubnetID
		}
	}
	return ""
}

// ensureGuestPortDatapath verifies the guest ENI behind an EIP is reachable on the
// ingress path. AddEIP installs the DNAT and primes the host neigh, but until the
// guest port's SB Port_Binding is up the gatewayLRP->guest flow is missing and the
// DNAT-translated packet blackholes. Probe the binding; on a miss force an
// ovn-controller recompute and re-probe until a deadline. Recompute on every miss,
// not once: post-reboot the guest tap is replumbed seconds after this runs, so a
// single early nudge fires before the port exists and never binds it. No-op when no
// verifier is wired or the EIP carries no guest port.
func (r *reconciler) ensureGuestPortDatapath(ctx context.Context, spec policy.EIPSpec) {
	vpcID, lspName := spec.VPCID, spec.PortName
	if r.gwClaim == nil || lspName == "" {
		return
	}
	// A port with no tap behind it never binds, so without this every cycle pays
	// the full nudge sequence and files another ERROR for a guest that is gone.
	if until, held := r.portBackoffUntil(lspName); held {
		slog.Debug("reconcile/apply: guest port still in convergence backoff; not re-probing",
			"vpc_id", vpcID, "lsp", lspName, "eni_id", eniIDFromPort(lspName),
			"retry_in_ms", otelsetup.Millis(time.Until(until)))
		return
	}
	// No LSP, nothing to bind: a recompute cannot conjure one, so probing would
	// burn the whole deadline. applyPorts refuses a port whose SG policy is
	// unprogrammable, which lands here for every public-IP guest it skipped.
	if _, err := r.ovn.GetLogicalSwitchPort(ctx, lspName); err != nil {
		slog.Warn("reconcile/apply: guest LSP absent; skipping datapath probe",
			"vpc_id", vpcID, "lsp", lspName, "eni_id", eniIDFromPort(lspName), "err", err)
		return
	}
	deadline := time.Now().Add(guestPortDatapathTimeout)
	nudged := false
	misses := 0
	resetEscalated := false
	for {
		up, err := r.gwClaim.GuestPortUp(ctx, lspName)
		if err != nil {
			slog.Warn("reconcile/apply: guest port datapath probe failed", "vpc_id", vpcID, "lsp", lspName, "err", err)
			return
		}
		if up {
			if r.clearPortBackoff(lspName) {
				slog.Info("reconcile/apply: guest port datapath recovered after repeated failures",
					"vpc_id", vpcID, "lsp", lspName, "eni_id", eniIDFromPort(lspName),
					"external_ip", spec.ExternalIP, "logical_ip", spec.LogicalIP)
			} else if nudged {
				slog.Info("reconcile/apply: guest port datapath converged after recompute", "vpc_id", vpcID, "lsp", lspName)
			}
			return
		}
		slog.Warn("reconcile/apply: guest port SB binding not up; nudging ovn-controller recompute",
			"vpc_id", vpcID, "lsp", lspName)
		if err := r.gwClaim.NudgeRecompute(ctx); err != nil {
			slog.Warn("reconcile/apply: ovn-controller recompute nudge failed", "vpc_id", vpcID, "lsp", lspName, "err", err)
		}
		nudged = true
		misses++
		if !resetEscalated && misses >= sbResetEscalateAfter {
			resetEscalated = r.escalateSBReset(ctx, "vpc_id", vpcID, "lsp", lspName)
		}
		if time.Now().After(deadline) {
			failures, backoff := r.recordPortFailure(lspName)
			slog.Error("reconcile/apply: guest port datapath did not converge; EIP ingress may be unreachable",
				"vpc_id", vpcID, "lsp", lspName, "eni_id", eniIDFromPort(lspName),
				"external_ip", spec.ExternalIP, "logical_ip", spec.LogicalIP,
				"consecutive_failures", failures,
				"timeout_ms", otelsetup.Millis(guestPortDatapathTimeout),
				"retry_in_ms", otelsetup.Millis(backoff))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(guestPortDatapathInterval):
		}
	}
}

// applyNATGWs runs every intent NAT gateway through NATManager.AddNATGateway,
// and records which VPC each gateway's address serves. The address is the SNAT
// source for a logical router rather than a guest, so this is the only thing
// that says which node it has to be delivered to.
func (r *reconciler) applyNATGWs(ctx context.Context, intent IntentState, _ ActualState, res *passResult) {
	for _, spec := range intent.NATGWs {
		if err := r.nat.AddNATGateway(ctx, spec); err != nil {
			slog.Warn("reconcile/apply: AddNATGateway failed (likely already exists)",
				"natgw_id", spec.NATGatewayID, "subnet_cidr", spec.SubnetCIDR, "err", err)
			res.fail(classNATGW, spec.NATGatewayID, err)
		}
		r.bindGatewayVPC(ctx, spec.PublicIP, spec.VPCID, "", "natgw_id", spec.NATGatewayID)
	}
}

// applyNLBPublic records the VPC of each public load balancer address with its
// pool, so the provider delivers the address to the VPC's gateway chassis.
func (r *reconciler) applyNLBPublic(ctx context.Context, intent IntentState) {
	for _, ip := range slices.Sorted(maps.Keys(intent.NLBPublic)) {
		spec := intent.NLBPublic[ip]
		r.bindGatewayVPC(ctx, ip, spec.VPCID, spec.Owner, "nlb_id", spec.LoadBalancerID)
	}
}

// bindGatewayVPC tells the address pool which VPC's gateway answers on a
// gateway-held address. A non-empty owner must still hold the address. Logged
// rather than failed: the next pass writes it again.
func (r *reconciler) bindGatewayVPC(ctx context.Context, publicIP, vpcID, owner, idKey, id string) {
	if r.bindGateway == nil || publicIP == "" || vpcID == "" {
		return
	}
	if err := r.bindGateway(ctx, publicIP, vpcID, owner); err != nil {
		slog.Warn("reconcile/apply: recording the gateway VPC of an address with its pool failed",
			idKey, id, "public_ip", publicIP, "vpc_id", vpcID, "err", err)
	}
}

// applyIGWRoutes installs per-subnet egress reroute policies from intent.
// Closes the bootstrap race: events fire before subscribers attach; KV retains the route.
func (r *reconciler) applyIGWRoutes(ctx context.Context, intent IntentState, _ ActualState, res *passResult) {
	for _, spec := range intent.IGWRoutes {
		if err := r.igw.EnsureSubnetEgress(ctx, spec.VPCID, spec.SubnetID, spec.DestCIDR); err != nil {
			slog.Error("reconcile/apply: EnsureSubnetEgress failed",
				"vpc_id", spec.VPCID, "subnet_id", spec.SubnetID, "cidr", spec.DestCIDR.String(), "err", err)
			res.fail(classIGWRoute, spec.SubnetID, err)
		}
	}
}

// applyNATGWRoutes is the NATGW priority sibling of applyIGWRoutes.
func (r *reconciler) applyNATGWRoutes(ctx context.Context, intent IntentState, _ ActualState, res *passResult) {
	for _, spec := range intent.NATGWRoutes {
		if err := r.igw.EnsureNATGatewaySubnetEgress(ctx, spec.VPCID, spec.SubnetID, spec.DestCIDR); err != nil {
			slog.Error("reconcile/apply: EnsureNATGatewaySubnetEgress failed",
				"vpc_id", spec.VPCID, "subnet_id", spec.SubnetID, "cidr", spec.DestCIDR.String(), "err", err)
			res.fail(classNATGWRoute, spec.SubnetID, err)
		}
	}
}

// applyDropGates installs DROP policies for subnets with an attached IGW but
// no 0.0.0.0/0 route, preventing unintended egress via the VPC default route.
func (r *reconciler) applyDropGates(ctx context.Context, intent IntentState, _ ActualState, res *passResult) {
	for _, spec := range intent.DropGates {
		if err := r.igw.EnsureSubnetEgressDrop(ctx, spec.VPCID, spec.SubnetID, spec.DestCIDR); err != nil {
			slog.Error("reconcile/apply: EnsureSubnetEgressDrop failed",
				"vpc_id", spec.VPCID, "subnet_id", spec.SubnetID, "cidr", spec.DestCIDR.String(), "err", err)
			res.fail(classDropGate, spec.SubnetID, err)
		}
	}
}

// diffSets returns (desired - current, current - desired).
func diffSets(desired, current []string) (add, remove []string) {
	desiredSet := make(map[string]struct{}, len(desired))
	for _, s := range desired {
		desiredSet[s] = struct{}{}
	}
	currentSet := make(map[string]struct{}, len(current))
	for _, s := range current {
		currentSet[s] = struct{}{}
	}
	for s := range desiredSet {
		if _, ok := currentSet[s]; !ok {
			add = append(add, s)
		}
	}
	for s := range currentSet {
		if _, ok := desiredSet[s]; !ok {
			remove = append(remove, s)
		}
	}
	return add, remove
}
