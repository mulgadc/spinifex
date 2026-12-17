// Package reconcile is the network stack's intent-actual reconciliation layer.
// It loads desired state from JetStream KV and applies the diff against OVN NB
// in topological order (VPC→Subnet→SG→Port→IGW→EIP→NATGW). Drift every 5m.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// ErrPassIncomplete marks a pass that applied what it could but left at least
// one resource unconverged. A pass keeps applying past a per-resource failure,
// so without this the caller cannot tell a clean pass from one that dropped ten
// resources on the floor. DriftLoop tests for it with errors.Is and requeues on
// a short backoff instead of waiting a full DriftInterval.
var ErrPassIncomplete = errors.New("reconcile: pass incomplete")

// Reconciler converges OVN NB DB to a declared IntentState. Implementations
// are idempotent: a second call with the same IntentState is a no-op.
type Reconciler interface {
	// Reconcile returns a scan failure as-is, and wraps ErrPassIncomplete when
	// the scan succeeded but some resources did not converge.
	Reconcile(ctx context.Context, intent IntentState) error
	// ReconcileApplyOnly skips the port-group and ENI-port orphan sweeps, which
	// startup uses to avoid racing peer subscribers that haven't processed
	// in-flight create events yet; those orphans are pruned on the next drift
	// tick. The EIP sweep still runs: it re-reads intent immediately before
	// deciding and abandons the sweep if that read fails, and a stale row there
	// is a released public address still delivering traffic.
	ReconcileApplyOnly(ctx context.Context, intent IntentState) error
	// ReconcileHostEIPs plumbs this node's host-side EIP state — routes,
	// proxy-ARP, filter rules — from freshly read intent. Unlike the two above
	// it runs on every node, because what it writes is node-local.
	ReconcileHostEIPs(ctx context.Context) error
}

// GatewayClaimVerifier confirms ovn-controller has claimed the SB chassisredirect
// Port_Binding and nudges recompute if not. After a reboot the SB binding can be
// unclaimed while NB intent is correct, making VPC floating IPs unreachable.
type GatewayClaimVerifier interface {
	// GatewayPortClaimed reports whether the SB Port_Binding for crPortName (the
	// chassisredirect port) has a non-empty chassis.
	GatewayPortClaimed(ctx context.Context, crPortName string) (bool, error)
	// GatewayPortLocal reports whether crPortName is claimed by *this* chassis.
	// The datapath probes below are host-local — a ping and an ARP off this
	// node's own uplink — so on any node but the gateway's they measure nothing.
	GatewayPortLocal(ctx context.Context, crPortName string) (bool, error)
	// NudgeRecompute asks the local ovn-controller to re-evaluate logical flows.
	NudgeRecompute(ctx context.Context) error
	// GatewayReachable reports whether the external datapath actually forwards to
	// gwIP (the gateway LRP IP). A claimed SB binding does not prove flows are
	// installed: post-reboot ovn-controller can claim the chassisredirect port yet
	// leave stale gateway/localnet flows, so every control-plane signal is green
	// while EIPs stay unreachable. Used as a fallback for VPCs with no EIP; the LRP
	// IP OVN answers natively, so it cannot detect a stranded EIP NAT pipeline.
	GatewayReachable(ctx context.Context, gwIP string) (bool, error)
	// EIPReachable reports whether the NAT external-IP datapath for eip is live, by
	// forcing a fresh ARP resolution of the EIP. OVN answers ARP for a dnat_and_snat
	// external IP from the gateway chassis independent of the guest behind it, so a
	// resolved MAC proves the WAN uplink forwards and the EIP NAT flows are installed
	// — the signal the gateway LRP IP cannot give. Preferred over GatewayReachable.
	EIPReachable(ctx context.Context, eip string) (bool, error)
	// RepairDatapath re-asserts the host external uplink, then forces a recompute.
	// The post-reboot boot race that strands the datapath has two shapes: the veth
	// gluing br-ext to the WAN bridge comes up admin-down (a recompute cannot revive
	// a dead link), or its OVS ofport renumbered and the gateway flows went stale (a
	// recompute fixes that). Bringing the veth up (a no-op in physical mode where the
	// device is absent) then recomputing covers both, idempotently.
	RepairDatapath(ctx context.Context) error
	// GuestPortUp reports whether the SB Port_Binding for a guest ENI LSP is up
	// (bound to a chassis with flows installed). A guest port that is not up means
	// the gatewayLRP->guest flow is not installed, so the ingress EIP datapath
	// blackholes after DNAT and the public IP is dark against an otherwise-running
	// instance — the post-reboot state until an ovn-controller recompute binds it.
	GuestPortUp(ctx context.Context, lspName string) (bool, error)
	// SBConnectionState returns ovn-controller's Southbound OVSDB connection status
	// ("connected" when healthy). A sustained non-"connected" status is the stale-SB
	// RAFT wedge that stops new Port_Binding realisation; a recompute cannot clear it
	// because it re-evaluates flows from the same stale SB view.
	SBConnectionState(ctx context.Context) (string, error)
	// ResetSBClusterState forces ovn-controller to re-sync its SB cluster state,
	// clearing a stale-index wedge without a process restart or a flow wipe. Escalated
	// to when a recompute nudge cannot converge a binding and the SB is not connected.
	ResetSBClusterState(ctx context.Context) error
}

// Config is the construction-time bag for the reconciler. All fields except
// Chassis are required.
type Config struct {
	OVN      ovn.Client
	SG       policy.SecurityGroupManager
	NAT      policy.NATManager
	Routes   policy.RouteManager
	IGW      external.IGWManager
	Topology topology.Manager
	LocalAZ  string
	// NodeHostname is the holder identity for leader-election CAS.
	NodeHostname string
	// Chassis is the SBDB-discovered chassis list for gateway LRP rebinding.
	Chassis []string
	// GatewayClaim verifies/repairs the SB chassis claim after rebinding. Optional.
	GatewayClaim GatewayClaimVerifier
	// DNSServer is the OVN dhcp_options dns_server value (a single IP or
	// "{a, b}"). Empty falls back to the topology default to keep both code
	// paths in sync.
	DNSServer string
	// IPSecDisabled mirrors network.ipsec_enabled = false. It widens the MTU
	// advertised over DHCP, since a plaintext overlay has no 34-byte ESP header
	// to budget for. Inverted so the zero value is the conservative MTU: a
	// caller that leaves it unset advertises small, which is merely slower,
	// where advertising large on an encrypted path blackholes big segments.
	IPSecDisabled bool
	// UnderlayMTU is the fabric MTU the advertised guest MTU is derived from.
	// Zero falls back to the 1500 default, same as an unset config key.
	UnderlayMTU int
	// FreshIntent re-reads intent from the control-plane store on demand. Every
	// orphan sweep — NAT rows, SG port groups, guest LSPs — lists OVN live but is
	// otherwise driven by the intent snapshot captured at the start of the pass,
	// and the apply phase can block for tens of seconds. A resource created
	// mid-pass is therefore live but absent from that snapshot, and matching
	// against the snapshot alone sweeps it: a guest's public IP blackholes, or an
	// SG port group vanishes and every later ENI create in the VPC fails.
	// Optional: nil leaves the start-of-pass snapshot as the sole liveness source
	// (unit tests, or callers with no store).
	FreshIntent func(ctx context.Context) (IntentState, error)
	// LocalPorts returns the LSP names plugged into OVS on this host, keyed by
	// external_ids:iface-id. A port with a live tap belongs to a running guest and
	// can never be an orphan, whatever intent says — which is the one liveness
	// signal that does not go through the KV read path the orphan sweep is
	// otherwise entirely driven by. Optional: nil leaves intent as the sole source
	// and the sweep falls back to refusing a wholly-empty one.
	LocalPorts func(ctx context.Context) (map[string]struct{}, error)
	// MarkIGWAttached reports a confirmed IGW attachment back to the control
	// plane, so DescribeInternetGateways stops claiming an attachment exists
	// before one does. Called with the record key and VPC carried on the IGW
	// spec. Optional: nil leaves the record untouched.
	MarkIGWAttached func(ctx context.Context, recordKey, vpcID string) error

	// DatapathIP maps an external IP to the address that rides the wire, the
	// same mapping the NAT manager applies. The EIP datapath probe ARPs its
	// target, so on OCI it has to ask about the private half of the pair: the
	// public half is NAT'd upstream and is on no interface anywhere, so probing
	// it reports a working gateway as dead. Optional: nil means identity.
	DatapathIP policy.DatapathResolver

	// BindGatewayVPC records which VPC's gateway answers on an external IP. A
	// NAT gateway's address is never attached to an ENI, so on OCI nothing else
	// says which node it has to be delivered to, and the answer is the gateway
	// chassis this pass is what decides. Optional: nil is every environment
	// where an address is on the wire from any node.
	BindGatewayVPC func(ctx context.Context, externalIP, vpcID string) error

	// PeeringRoutes converges peering route policies. Optional: nil builds one
	// on OVN.
	PeeringRoutes policy.PeeringRouteManager
	// FlowsBarrier returns once every chassis has installed the NB changes made
	// so far. Optional: nil confirms a peering link as soon as NB holds it.
	FlowsBarrier func() error
	// MarkPeeringActive reports that generation of a connection is realised.
	// Optional: nil leaves records unchanged and lets every link deliver.
	MarkPeeringActive func(ctx context.Context, pcxID string, generation int64) error
	// MarkPeeringCleaned reports that a deleted connection's rows are gone.
	// Optional: nil leaves the cleanup obligation recorded.
	MarkPeeringCleaned func(ctx context.Context, pcxID string) error
	// MarkGWLBPortReleased reports that a deleting endpoint's child port is
	// gone. Optional: nil leaves the endpoint's ENI and VLAN held.
	MarkGWLBPortReleased func(ctx context.Context, accountID, endpointID string) error
	// TransitGateways reports Transit Gateway realization. Optional: the zero
	// value changes no record and lets every link deliver.
	TransitGateways TransitGatewayHooks
	// NLB is the network load balancer stage of an elected drift pass.
	// Optional: nil runs no such stage.
	NLB *NLBStage
}

type reconciler struct {
	ovn          ovn.Client
	sg           policy.SecurityGroupManager
	nat          policy.NATManager
	routes       policy.RouteManager
	igw          external.IGWManager
	topology     topology.Manager
	localAZ      string
	host         string
	chassis      []string
	gwClaim      GatewayClaimVerifier
	dnsServer    string
	ipsecEnabled bool
	underlayMTU  int
	reloadIntent func(ctx context.Context) (IntentState, error)
	localPorts   func(ctx context.Context) (map[string]struct{}, error)
	markAttached func(ctx context.Context, recordKey, vpcID string) error
	datapathIP   policy.DatapathResolver
	bindGateway  func(ctx context.Context, externalIP, vpcID string) error

	peeringRoutes        policy.PeeringRouteManager
	flowsBarrier         func() error
	markPeeringActive    func(ctx context.Context, pcxID string, generation int64) error
	markPeeringCleaned   func(ctx context.Context, pcxID string) error
	markGWLBPortReleased func(ctx context.Context, accountID, endpointID string) error
	tgwHooks             TransitGatewayHooks
	nlb                  *NLBStage

	// Guest ports that burned their convergence deadline, so a port whose guest
	// is gone stops paying the full nudge sequence every cycle.
	portBackoffMu sync.Mutex
	portBackoff   map[string]portBackoffState
	// Guest ports last seen idle, so the skip is logged once per state change.
	idlePorts map[string]struct{}

	// Serialises sb-cluster-state-reset. It is cluster-wide and re-syncs every
	// chassis, so concurrent guest-port probes must not each fire one.
	sbResetMu   sync.Mutex
	sbResetLast time.Time
}

// portBackoffState is one guest port's consecutive failure count and the instant
// its backoff expires.
type portBackoffState struct {
	failures int
	until    time.Time
}

var _ Reconciler = (*reconciler)(nil)

// New constructs a Reconciler from cfg. Returns an error when any required
// field is missing.
func New(cfg Config) (Reconciler, error) {
	switch {
	case cfg.OVN == nil:
		return nil, errors.New("reconcile: OVN client required")
	case cfg.SG == nil:
		return nil, errors.New("reconcile: SecurityGroupManager required")
	case cfg.NAT == nil:
		return nil, errors.New("reconcile: NATManager required")
	case cfg.Routes == nil:
		return nil, errors.New("reconcile: RouteManager required")
	case cfg.IGW == nil:
		return nil, errors.New("reconcile: IGWManager required")
	case cfg.Topology == nil:
		return nil, errors.New("reconcile: Topology manager required")
	case cfg.NodeHostname == "":
		return nil, errors.New("reconcile: NodeHostname required")
	case cfg.NLB != nil && (cfg.NLB.Source == nil || (cfg.NLB.Observer == nil && cfg.NLB.Writer == nil)):
		return nil, errors.New("reconcile: NLB stage needs a source and an observer or a writer")
	case cfg.NLB != nil && (cfg.NLB.Withdrawals == nil) != (cfg.NLB.Unpublisher == nil):
		return nil, errors.New("reconcile: NLB withdrawal needs both a withdrawal source and an unpublisher")
	}
	dnsServer := cfg.DNSServer
	if dnsServer == "" {
		dnsServer = topology.FormatDNSServerList(nil)
	}
	datapathIP := cfg.DatapathIP
	if datapathIP == nil {
		datapathIP = func(_ context.Context, ip string) (string, error) { return ip, nil }
	}
	peeringRoutes := cfg.PeeringRoutes
	if peeringRoutes == nil {
		peeringRoutes = policy.NewPeeringRouteManager(cfg.OVN)
	}
	return &reconciler{
		ovn:          cfg.OVN,
		sg:           cfg.SG,
		nat:          cfg.NAT,
		routes:       cfg.Routes,
		igw:          cfg.IGW,
		topology:     cfg.Topology,
		localAZ:      cfg.LocalAZ,
		host:         cfg.NodeHostname,
		chassis:      cfg.Chassis,
		gwClaim:      cfg.GatewayClaim,
		dnsServer:    dnsServer,
		ipsecEnabled: !cfg.IPSecDisabled,
		underlayMTU:  cfg.UnderlayMTU,
		reloadIntent: cfg.FreshIntent,
		localPorts:   cfg.LocalPorts,
		markAttached: cfg.MarkIGWAttached,
		datapathIP:   datapathIP,
		bindGateway:  cfg.BindGatewayVPC,

		peeringRoutes:        peeringRoutes,
		flowsBarrier:         cfg.FlowsBarrier,
		markPeeringActive:    cfg.MarkPeeringActive,
		markPeeringCleaned:   cfg.MarkPeeringCleaned,
		markGWLBPortReleased: cfg.MarkGWLBPortReleased,
		tgwHooks:             cfg.TransitGateways,
		nlb:                  cfg.NLB,
	}, nil
}

// passFailure is one resource an apply stage could not converge.
type passFailure struct {
	class string
	id    string
	err   error
}

// passResult accumulates per-resource apply failures so a pass that logged and
// continued past them still reports itself as incomplete to the drift loop.
type passResult struct {
	failures []passFailure
	// halted is set when a re-read fails or finds intent partial; no later stage runs.
	halted bool
}

// fail records that id in class did not converge.
func (p *passResult) fail(class, id string, err error) {
	p.failures = append(p.failures, passFailure{class: class, id: id, err: err})
}

// halt records the failure and stops the pass after the current stage.
func (p *passResult) halt(class, id string, err error) {
	p.fail(class, id, err)
	p.halted = true
}

// summaryKV renders per-class failure counts as slog key/values, class-sorted so
// the summary line is stable across passes.
func (p *passResult) summaryKV() []any {
	counts := make(map[string]int, len(p.failures))
	for _, f := range p.failures {
		counts[f.class]++
	}
	kv := make([]any, 0, 2+2*len(counts))
	kv = append(kv, "unconverged", len(p.failures))
	for _, class := range slices.Sorted(maps.Keys(counts)) {
		kv = append(kv, class, counts[class])
	}
	return kv
}

// Failure classes for the per-pass convergence summary, one per apply stage so
// the summary names the stage that did not converge.
const (
	classVPC          = "vpc"
	classSubnet       = "subnet"
	classSG           = "sg"
	classPort         = "port"
	classIGW          = "igw"
	classEIP          = "eip"
	classNATGW        = "natgw"
	classIGWRoute     = "igw_route"
	classNATGWRoute   = "natgw_route"
	classDropGate     = "drop_gate"
	classPublicEgress = "public_egress"
	classPeeringLink  = "peering_link"
	classPeeringRoute = "peering_route"
	classTGW          = "transit_gateway"
	classTGWLink      = "tgw_link"
	classTGWRoute     = "tgw_route"
	classSDGuard      = "source_dest_guard"
	classENIRoute     = "eni_route"
	classGWLBPort     = "gwlb_port"
)

// Reconcile diffs intent vs. actual OVN state and applies in topological order.
// Per-stage errors are logged and the pass continues; a scan failure is returned
// as-is and an unconverged resource surfaces as ErrPassIncomplete.
func (r *reconciler) Reconcile(ctx context.Context, intent IntentState) error {
	return r.reconcile(ctx, intent, true, nil)
}

// ReconcileApplyOnly is documented on the Reconciler interface.
func (r *reconciler) ReconcileApplyOnly(ctx context.Context, intent IntentState) error {
	return r.reconcile(ctx, intent, false, nil)
}

// ReconcileHostEIPs is documented on the Reconciler interface. Intent is
// re-read rather than passed in: a stale list would prune the routes of a
// guest launched since, and a failed read must abandon the pass, not shrink it.
func (r *reconciler) ReconcileHostEIPs(ctx context.Context) error {
	if r.reloadIntent == nil {
		return nil
	}
	intent, err := r.reloadIntent(ctx)
	if err != nil {
		return fmt.Errorf("re-read intent for host EIP pass: %w", err)
	}
	// A bind replaces an address's route and rules, and partial intent can hold
	// a stale address, so the pass binds and removes nothing until it heals.
	if partial := intent.TopologyIncomplete; partial != nil {
		return fmt.Errorf("host EIP pass left every binding as it is: %w: %w", ErrPassIncomplete, partial)
	}
	return r.nat.BindHostEIPs(ctx, r.hostBindSpecs(intent))
}

// reconcile applies intent. pruneTopology gates the port-group and ENI-port
// sweeps only; the EIP sweep runs on every pass, including startup. Startup is
// the pass that follows the window where a KV watch (UpdatesOnly) and a
// fire-and-forget vpc.delete-nat both miss a change, so it is exactly the pass
// that must repair one — and skipping it leaves a released public address still
// delivering to a guest until the resync.
func (r *reconciler) reconcile(ctx context.Context, intent IntentState, pruneTopology bool, auth *passAuthority) error {
	// Partial intent lacks resources that exist, and every stage can remove or
	// replace live state from what is missing, so no stage runs until it heals.
	if partial := intent.TopologyIncomplete; partial != nil {
		slog.Error("reconcile: intent is incomplete; changing nothing until the record is repaired",
			"unconverged", 1, "intent", 1, "err", partial)
		return fmt.Errorf("reconcile: nothing applied: %w: %w", ErrPassIncomplete, partial)
	}
	actual, err := scanActual(ctx, r.ovn)
	if err != nil {
		return fmt.Errorf("scan actual OVN state: %w", err)
	}

	slog.Info("reconcile: starting",
		"local_az", r.localAZ,
		"prune_topology", pruneTopology,
		"intent_vpcs", len(intent.VPCs),
		"intent_subnets", len(intent.Subnets),
		"intent_ports", len(intent.Ports),
		"intent_sgs", len(intent.SGs),
		"intent_igws", len(intent.IGWs),
		"intent_eips", len(intent.EIPs),
		"intent_natgws", len(intent.NATGWs),
		"intent_igw_routes", len(intent.IGWRoutes),
		"intent_natgw_routes", len(intent.NATGWRoutes),
		"intent_peering_links", len(intent.PeeringLinks),
		"intent_peering_routes", len(intent.PeeringRoutes),
		"intent_tgw_links", len(intent.TGWLinks),
		"intent_tgw_routes", len(intent.TGWRoutes),
		"intent_eni_routes", len(intent.ENIRoutes),
	)

	res := &passResult{}
	r.applyStages(ctx, intent, actual, pruneTopology, auth, res)
	if res.halted {
		slog.Error("reconcile: a re-read failed or found intent incomplete; the pass stopped", res.summaryKV()...)
		return fmt.Errorf("reconcile: stopped mid-pass: %w", ErrPassIncomplete)
	}

	if len(res.failures) == 0 {
		slog.Info("reconcile: complete", "converged", true)
		return nil
	}
	slog.Warn("reconcile: pass incomplete", res.summaryKV()...)
	return fmt.Errorf("reconcile: %d resource(s) unconverged: %w", len(res.failures), ErrPassIncomplete)
}

// applyStages runs the pass in order. Only the SG, port and EIP sweeps re-read
// intent, and a failed re-read halts the pass, so each of them is followed by a
// check that keeps every later stage from changing live state.
func (r *reconciler) applyStages(ctx context.Context, intent IntentState, actual ActualState, pruneTopology bool, auth *passAuthority, res *passResult) {
	r.applyVPCs(ctx, intent, actual, res)
	r.applySubnets(ctx, intent, actual, res)
	if r.applySGs(ctx, intent, actual, pruneTopology, res); res.halted {
		return
	}
	guarded := r.applySourceDestGuards(ctx, intent, actual, res)
	if r.applyPorts(ctx, intent, actual, guarded, pruneTopology, res); res.halted {
		return
	}
	r.applyGWLBPorts(ctx, intent, actual, res)
	r.applyIGWs(ctx, intent, actual, res)
	r.applyEIPs(ctx, intent, actual, res)
	if r.pruneOrphanEIPs(ctx, intent, res); res.halted {
		return
	}
	r.applyNATGWs(ctx, intent, actual, res)
	r.applyIGWRoutes(ctx, intent, actual, res)
	r.applyNATGWRoutes(ctx, intent, actual, res)
	deliver := r.applyPeeringLinks(ctx, intent, actual, res)
	r.applyPeeringRoutes(ctx, intent, actual, deliver, res)
	tgwDeliver, tgwPending := r.applyTransitGateways(ctx, intent, actual, res)
	unsynced := r.applyTGWRoutes(ctx, intent, actual, tgwDeliver, res)
	r.confirmTGWLinks(ctx, intent, tgwPending, unsynced, res)
	r.applyInterfaceRoutes(ctx, intent, actual, res)
	if pruneTopology {
		r.prunePeeringOrphans(ctx, intent, res)
		r.pruneTGWOrphans(ctx, intent, res)
	}
	r.applyDropGates(ctx, intent, actual, res)
	r.applyPublicInstanceEgress(ctx, intent, actual, res)
	r.applyNLB(ctx, auth, res)
}
