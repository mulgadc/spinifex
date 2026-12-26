// Package vpcd runs the VPC daemon, which translates VPC events from NATS into
// OVN topology, security groups, NAT, EIPs and DHCP on this node.
package vpcd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/foundation/netaddr"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/guestmetadata"
	ec2igw "github.com/mulgadc/spinifex/spinifex/domains/ec2/igw"
	ec2tgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/tgw"
	ec2vpcendpoint "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	ec2vpcpeering "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcpeering"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external/dhcp"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external/floating"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external/ocinet"
	"github.com/mulgadc/spinifex/spinifex/domains/network/host"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/mulgadc/spinifex/spinifex/domains/network/subscribers"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	hostcommand "github.com/mulgadc/spinifex/spinifex/runtime/host/command"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Bridge mode selects how the WAN NIC reaches the OVS bridge.
// Direct: WAN NIC added to OVS (distributed NAT, not safe on mgmt NIC).
// Veth: veth pair links a Linux bridge to OVS (requires centralized NAT).
// NAT: no WAN NIC bridged; transit veth + host masquerade (routed NAT).
const (
	BridgeModeDirect = "direct"
	BridgeModeVeth   = "veth"
	BridgeModeNAT    = "nat"
	// OvnExternalBridge is the OVS bridge targeted by ovn-bridge-mappings for the "external" localnet.
	OvnExternalBridge = "br-ext"
)

// newFlowsBarrier binds the barrier to the same NB cluster the rest of vpcd
// writes through. Without the address `ovn-nbctl` uses the local unix socket,
// so a node that is not a member of the configured cluster confirms against a
// database that never saw the write — slowly, then not at all.
func newFlowsBarrier(nbAddr string) func() error {
	return func() error { return waitForFlowsHV(nbAddr) }
}

// waitForFlowsHV runs `ovn-nbctl --wait=hv sync`, blocking until all chassis acknowledge the new NB sequence.
// Bounded at 30 s; an overrun or failure is returned so callers that need
// confirmation can retry. Declared as a var so tests can stub it.
var waitForFlowsHV = func(nbAddr string) error {
	start := time.Now()
	cmd := sudoCommand("ovn-nbctl",
		"--db="+nbAddr,
		"--no-leader-only",
		"--timeout=30",
		"--wait=hv",
		"sync",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		output := strings.TrimSpace(string(out))
		slog.Warn("vpcd: OVN flows-ready barrier failed; chassis have not confirmed",
			"elapsed_ms", otelsetup.Millis(time.Since(start)),
			"err", err,
			"output", output,
		)
		return fmt.Errorf("ovn-nbctl --wait=hv sync: %w: %s", err, output)
	}
	slog.Debug("vpcd: OVN flows-ready barrier complete", "elapsed_ms", otelsetup.Millis(time.Since(start)))
	return nil
}

// sudoCommand is hostcommand.SudoCommand, which escalates only what genuinely needs
// it. Every caller here is an OVS/OVN socket client, so none of them escalate;
// a local copy that always sudoed silently bypassed that policy and broke the
// flows-ready barrier once the grants were removed.
var sudoCommand = hostcommand.SudoCommand

var serviceName = "vpcd"

// Compile-time check: the Predastore object store takes the DNS query log.
var _ guestmetadata.QueryLogStore = (*objectstore.S3ObjectStore)(nil)

// Compile-time check: host.GatewayClaimProber implements reconcile.GatewayClaimVerifier.
var _ reconcile.GatewayClaimVerifier = (*host.GatewayClaimProber)(nil)

// Compile-time check: host.GatewayClaimProber implements subscribers.MACBindingFlusher.
var _ subscribers.MACBindingFlusher = (*host.GatewayClaimProber)(nil)

// BootstrapVPC holds the default VPC IDs from spinifex.toml used to seed OVN topology on first boot.
type BootstrapVPC struct {
	AccountID  string
	VpcId      string
	SubnetId   string
	IgwId      string
	Cidr       string
	SubnetCidr string
}

// Config holds the vpcd service configuration.
type Config struct {
	// NatsHost is the NATS server address (host:port).
	NatsHost string
	// NatsToken is the NATS authentication token.
	NatsToken string
	// NatsCACert is the path to the CA certificate for NATS TLS.
	NatsCACert string
	// Build is this binary's release version, checked against the formation's.
	Build string
	// CACert is the path to the deployment CA. IMDS serves it at
	// /spinifex/ca.pem so a guest can install it into its own trust store.
	CACert string
	// OVNNBAddr is the OVN Northbound DB address (e.g., "tcp:127.0.0.1:6641").
	OVNNBAddr string
	// OVNSBAddr is the OVN Southbound DB address (e.g., "tcp:127.0.0.1:6642"), used for monitoring.
	OVNSBAddr string
	// BaseDir is the base directory for PID files and state.
	BaseDir string
	// DataDir is this node's data directory, holding its on-disk VM state.
	// IMDS reads it directly for a local-first instance metadata lookup.
	DataDir string
	// Debug enables debug logging.
	Debug bool
	// ExternalMode is "pool", "nat" (routed, outbound-only), or "" (disabled).
	ExternalMode string
	// ExternalPools holds the cluster-wide external IP pool configs.
	ExternalPools []external.ExternalPoolConfig
	// Bootstrap holds the default VPC config from spinifex.toml for first-boot reconciliation.
	Bootstrap *BootstrapVPC
	// ExternalInterface is the WAN NIC name (e.g., "enp0s3"). Used by
	// detectBridgeMode for veth/direct auto-detection.
	ExternalInterface string
	// BridgeMode is "direct" or "veth". Direct bridge adds the WAN NIC
	// directly to the OVS bridge; veth uses a veth pair to link a Linux bridge
	// to OVS. When empty, auto-detected at startup.
	BridgeMode string
	// AZ is the local availability zone identifier. The reconciler uses it
	// to scope its IntentState scan to local-AZ KV records; new VPC records
	// are stamped with this value at create time.
	AZ string
	// Region is this node's configured region. IMDS serves it as
	// placement/region and in the identity document and hostnames.
	Region string
	// NorthstarBaseDomain is the cluster's authoritative base domain (northstar
	// default_domain, e.g. "spx3.net"). IMDS uses it to serve public-hostname.
	// Empty disables the public-hostname metadata key.
	NorthstarBaseDomain string
	// NorthstarInternalDomain is the cluster's private AWS-parity domain (northstar
	// internal_domain, default "compute.internal"). IMDS serves it as local-hostname
	// so the guest's own name matches the record the DNS writer publishes.
	NorthstarInternalDomain string
	// ServicesDomain is the cluster's configured AWS.ServicesDomain (default
	// "services.internal"). IMDS serves it at services/domain, the slot an AWS
	// SDK substitutes into {service}.{region}.{domain} for default endpoint
	// resolution — never the literal amazonaws.com.
	ServicesDomain string
	// ResolverNameservers are the WAN IPs of cluster nodes running northstar,
	// used as the per-tap DNS shim's forward targets. When set, DHCP advertises
	// the link-local VPC DNS address (169.254.169.253) instead of the upstream
	// pool DNS.
	ResolverNameservers []string
	// NATExemptCIDRs are extra destinations that skip routed-mode SNAT,
	// appended to the transit /24 in the spinifex_nat_exempt set. nat mode only.
	NATExemptCIDRs []string
	// IPSecEnabled mirrors network.ipsec_enabled, so the DHCP MTU can drop the
	// 34-byte ESP allowance on a cluster running the overlay in plaintext.
	IPSecEnabled bool
	// UnderlayMTU is the fabric MTU between nodes; the advertised guest MTU is
	// derived from it.
	UnderlayMTU int
	// IMDSHostMetaIP and IMDSHostDNSIP move the per-tap responder's binds off
	// 169.254.169.254 / .253 on a host that needs those addresses for itself.
	// Empty means bind the guest-facing pair, which is every bare-metal node.
	// The daemon reads the same keys to configure the endpoint and its DNAT.
	IMDSHostMetaIP string
	IMDSHostDNSIP  string
	// BlockedWANPorts are TCP destination ports dropped for guest egress to
	// public destinations (AWS-parity outbound-SMTP block). Empty disables it.
	BlockedWANPorts []int
	// EgressBlockExemptVPCs are VPC IDs the WAN egress block skips — the
	// operator workaround for a tenant with a legitimate need.
	EgressBlockExemptVPCs []string
	// LocalVMs reads this node's on-disk VM state for IMDS's local-first
	// lookup. The composition root wires domains/ec2/instance/state's reader.
	LocalVMs guestmetadata.LocalStateReader
	// OpenInstanceRecords opens the shared instance record space over vpcd's
	// NATS connection. Required: vpcd fails to start without it.
	OpenInstanceRecords func(ctx context.Context, nc *nats.Conn) (guestmetadata.RecordLoader, error)
	// Cluster is the node set loaded at start, from which the gateway endpoint
	// prefix list derives as the daemon's does. Nil serves no endpoint proxy.
	Cluster *config.ClusterConfig
	// MgmtBridge is the management bridge whose address joins this node's
	// prefix-list entry; empty is br-mgmt.
	MgmtBridge string
	// NodeTLSCert and NodeTLSKey are this node's certificate, which the
	// endpoint proxy presents to a gate's endpoint listener.
	NodeTLSCert string
	NodeTLSKey  string
	// DNSQueryLog turns on the operator log of guest DNS queries, written to
	// the system bucket with the Predastore settings below.
	DNSQueryLog bool
	Predastore  config.PredastoreConfig
}

// Service implements the Spinifex service interface for vpcd.
type Service struct {
	Config *Config
}

// New creates a new vpcd Service.
func New(config any) (*Service, error) {
	cfg, ok := config.(*Config)
	if !ok {
		return nil, fmt.Errorf("invalid config type for vpcd service")
	}
	return &Service{
		Config: cfg,
	}, nil
}

// Start starts the vpcd service.
func (svc *Service) Start() (int, error) {
	if err := hostprocess.WritePidFileTo(svc.Config.BaseDir, serviceName, os.Getpid()); err != nil {
		return 0, fmt.Errorf("write pid file: %w", err)
	}

	err := launchService(svc.Config)
	if err != nil {
		slog.Error("Failed to launch vpcd service", "err", err)
		return 0, err
	}

	return os.Getpid(), nil
}

// checkBrInt verifies the OVS integration bridge (br-int) exists.
// This is the bridge that all VM TAP devices connect to.
var checkBrInt = func() error {
	cmd := sudoCommand("ovs-vsctl", "br-exists", "br-int")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("br-int does not exist (%w): run ./scripts/setup-ovn.sh --management", err)
	}
	return nil
}

// checkOVNController verifies ovn-controller is running. ovn-appctl resolves a
// bare target against /var/run/ovn where the socket and pidfile live; ovs-appctl
// looks in /var/run/openvswitch and only ever logged a missing pidfile.
var checkOVNController = func() error {
	if sudoCommand("ovn-appctl", "-t", "ovn-controller", "version").Run() == nil {
		return nil
	}
	if matches, _ := filepath.Glob("/var/run/ovn/ovn-controller.*.ctl"); len(matches) > 0 {
		if sudoCommand("ovs-appctl", "-t", matches[0], "version").Run() == nil {
			return nil
		}
	}
	if sudoCommand("systemctl", "is-active", "--quiet", "ovn-controller").Run() == nil {
		return nil
	}

	return fmt.Errorf("ovn-controller is not running: run ./scripts/setup-ovn.sh --management")
}

// startNLBProbes binds probe ports to this chassis, installs the probe guard
// and removes the probe ports that an earlier run of this node left. It
// returns nil when the chassis is unknown; then this node plugs no probe port.
func startNLBProbes(ctx context.Context, nb *ovn.LiveClient) *nlbProbes {
	chassis, err := localSystemID()
	if err != nil || chassis == "" {
		slog.WarnContext(ctx, "vpcd NLB: local chassis unknown, no probe ports on this node", "err", err)
		return nil
	}
	nb.SetNLBProbeChassis(chassis)
	run := host.NewExecRunner()
	if err := host.EnsureNLBProbeGuard(ctx, run); err != nil {
		slog.WarnContext(ctx, "vpcd NLB: probe guard not installed, no probe ports on this node", "err", err)
		return nil
	}
	probes := newNLBProbes(execProbeHost{run: run})
	if err := probes.clear(ctx); err != nil {
		slog.WarnContext(ctx, "vpcd NLB: remove probe ports left by an earlier run failed", "err", err)
	}
	return probes
}

// localSystemID returns the OVS external-ids:system-id (the chassis name in the Southbound DB).
// Uses Output() not CombinedOutput(): AmbientCapabilities causes sudo's PAM to emit stderr noise
// that would corrupt the system-id and cause discoverChassis to misidentify the local chassis.
var localSystemID = func() (string, error) {
	out, err := sudoCommand("ovs-vsctl", "get", "open_vswitch", ".", "external-ids:system-id").Output()
	if err != nil {
		var stderr string
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			stderr = strings.TrimSpace(string(exitErr.Stderr))
		}
		return "", fmt.Errorf("ovs-vsctl get system-id: %s: %w", stderr, err)
	}
	return strings.Trim(strings.TrimSpace(string(out)), "\""), nil
}

// discoverChassis queries the OVN Southbound DB for chassis names, filtering out stale local entries.
// Stale rows (from a system-id change) must be excluded to prevent gateway ports binding to phantom chassis.
var discoverChassis = func(sbAddr string) ([]string, error) {
	localID, err := localSystemID()
	if err != nil {
		return nil, fmt.Errorf("discover chassis: %w", err)
	}
	localHostname, _ := os.Hostname()

	args := []string{"--no-leader-only"}
	if sbAddr != "" {
		args = append(args, "--db="+sbAddr)
	}
	// OVN 25.03+ removed "list-chassis"; use "--columns=name,hostname list Chassis" instead.
	// Output() not CombinedOutput(): sudo PAM stderr would corrupt name/hostname parsing.
	args = append(args, "--bare", "--columns=name,hostname", "list", "Chassis")
	out, err := sudoCommand("ovn-sbctl", args...).Output()
	if err != nil {
		var stderr string
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			stderr = strings.TrimSpace(string(exitErr.Stderr))
		}
		return nil, fmt.Errorf("ovn-sbctl list Chassis: %s: %w", stderr, err)
	}

	return parseChassisList(string(out), localID, localHostname), nil
}

// parseChassisList parses ovn-sbctl --bare --columns=name,hostname output (name/hostname pairs separated by blank lines)
// and filters out stale chassis on the local host.
func parseChassisList(raw, localID, localHostname string) []string {
	var names []string
	var pair []string
	for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			if len(pair) == 2 {
				names = appendIfActive(names, pair[0], pair[1], localID, localHostname)
			}
			pair = pair[:0]
			continue
		}
		pair = append(pair, line)
	}
	if len(pair) == 2 { // last row may have no trailing blank line
		names = appendIfActive(names, pair[0], pair[1], localID, localHostname)
	}
	return names
}

func appendIfActive(names []string, name, hostname, localID, localHostname string) []string {
	if hostname == localHostname && name != localID {
		slog.Info("discoverChassis: skipping stale local chassis", "name", name, "hostname", hostname, "localID", localID)
		return names
	}
	return append(names, name)
}

// preflightOVN runs all OVN preflight checks and returns the first failure.
func preflightOVN() error {
	if err := checkBrInt(); err != nil {
		return fmt.Errorf("OVN preflight failed: %w", err)
	}
	if err := checkOVNController(); err != nil {
		return fmt.Errorf("OVN preflight failed: %w", err)
	}
	return nil
}

// externalCIDRFromBridge returns the first IPv4 CIDR on the named bridge.
// Injected as a var so tests can stub it without a real interface.
var externalCIDRFromBridge = func(bridge string) (netip.Prefix, error) {
	iface, err := net.InterfaceByName(bridge)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("interface %q: %w", bridge, err)
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("addrs %q: %w", bridge, err)
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		v4 := ipnet.IP.To4()
		if v4 == nil {
			continue
		}
		ones, _ := ipnet.Mask.Size()
		addr, _ := netip.AddrFromSlice(v4)
		return netip.PrefixFrom(addr, ones), nil
	}
	return netip.Prefix{}, fmt.Errorf("no IPv4 address on %q", bridge)
}

// externalCIDRRetryDelay is the poll interval between resolve attempts; tests shorten it.
var externalCIDRRetryDelay = 500 * time.Millisecond

// externalCIDRResolveTimeout bounds startup resolution of the WAN bridge CIDR; tests shorten it.
var externalCIDRResolveTimeout = 30 * time.Second

// resolveExternalCIDR blocks until the WAN bridge has an IPv4 address or timeout elapses.
// Guards the boot race where vpcd starts before systemd-networkd or netplan assigns the uplink address.
func resolveExternalCIDR(ctx context.Context, bridge string, timeout time.Duration) (netip.Prefix, error) {
	retryDelay := externalCIDRRetryDelay
	deadline := time.Now().Add(timeout)
	attempt := 0
	for {
		attempt++
		cidr, err := externalCIDRFromBridge(bridge)
		if err == nil {
			if attempt > 1 {
				slog.Info("vpcd: external CIDR resolved", "bridge", bridge, "cidr", cidr.String(), "attempts", attempt)
			}
			return cidr, nil
		}
		if time.Now().After(deadline) {
			return netip.Prefix{}, fmt.Errorf("external CIDR not resolved on %q after %s (%d attempts): %w",
				bridge, timeout, attempt, err)
		}
		slog.Warn("vpcd: external CIDR not yet assigned, retrying",
			"bridge", bridge, "err", err, "attempt", attempt, "retry_in_ms", otelsetup.Millis(retryDelay))
		select {
		case <-ctx.Done():
			return netip.Prefix{}, fmt.Errorf("external CIDR resolution cancelled: %w", ctx.Err())
		case <-time.After(retryDelay):
		}
	}
}

// ensureExternalCIDRReady blocks until the WAN bridge has an IPv4 address within the timeout.
// No-op when externalMode is empty (overlay-only). Missing address indicates boot race or misconfiguration.
func ensureExternalCIDRReady(ctx context.Context, externalMode, bridge string) error {
	if externalMode == "" {
		return nil
	}
	cidr, err := resolveExternalCIDR(ctx, bridge, externalCIDRResolveTimeout)
	if err != nil {
		slog.Error("vpcd: external CIDR resolution failed", "bridge", bridge, "err", err)
		return err
	}
	slog.Info("vpcd: external CIDR resolved at startup", "bridge", bridge, "cidr", cidr.String())
	return nil
}

func launchService(cfg *Config) error {
	slog.Info("Starting vpcd service",
		"ovn_nb_addr", cfg.OVNNBAddr,
		"nats_host", cfg.NatsHost,
	)

	if err := preflightOVN(); err != nil {
		slog.Error("OVN preflight check failed — vpcd cannot start without OVN", "err", err)
		return err
	}
	slog.Info("OVN preflight passed (br-int exists, ovn-controller running)")

	nc, err := natsmsg.ConnectNATSWithRetry(netaddr.DialTarget(cfg.NatsHost), cfg.NatsToken, cfg.NatsCACert)
	if err != nil {
		slog.Error("Failed to connect to NATS", "err", err)
		return err
	}
	defer nc.Close()

	if cfg.OVNNBAddr == "" {
		return fmt.Errorf("OVN NB DB address not configured (ovn_nb_addr is empty)")
	}

	liveClient := ovn.NewLiveClient(cfg.OVNNBAddr)
	liveClient.SetNLBSetNames(policy.NLBSetNames())
	ctx := context.Background()
	if err := liveClient.Connect(ctx); err != nil {
		slog.Error("Failed to connect to OVN NB DB", "endpoint", cfg.OVNNBAddr, "err", err)
		return fmt.Errorf("connect OVN NB DB: %w", err)
	}
	defer liveClient.Close()
	slog.Info("Connected to OVN NB DB", "endpoint", cfg.OVNNBAddr)

	flowsBarrier := newFlowsBarrier(cfg.OVNNBAddr)

	bridgeMode, wanBridge := resolveBridgeConfig(cfg.BridgeMode, cfg.ExternalInterface, cfg.ExternalMode)
	slog.Info("External bridge mode", "mode", bridgeMode, "wan_bridge", wanBridge)
	if err := verifyBridgeMode(bridgeMode, cfg.ExternalInterface, wanBridge); err != nil {
		slog.Error("vpcd: bridge mode sanity check failed", "err", err)
		return err
	}

	// The IMDS firewall rules are wildcarded over every ime- endpoint and so
	// belong here, once per start, rather than per launch in the daemon — which
	// holds neither CAP_NET_ADMIN nor an iptables sudo grant, by design.
	// Re-ensured every start so they survive a reboot or a firewall flush.
	host.SetIMDSHostAddrs(cfg.IMDSHostMetaIP, cfg.IMDSHostDNSIP)
	if err := host.EnsureIMDSInputRule(ctx, host.NewExecRunner()); err != nil {
		slog.Error("vpcd: IMDS input rule install failed", "err", err)
		return err
	}
	if err := host.EnsureIMDSRemapRules(ctx, host.NewExecRunner()); err != nil {
		slog.Error("vpcd: IMDS remap rule install failed", "err", err)
		return err
	}

	if bridgeMode == BridgeModeNAT {
		// OVN carries one MAC binding for the transit nexthop cluster-wide, so a
		// node whose veth kept a random address receives none of the egress that
		// binding points at. Re-asserted here because the veth outlives a deploy.
		if err := host.EnsureTransitHostMAC(ctx, host.NewExecRunner()); err != nil {
			slog.Error("vpcd: transit host MAC could not be set", "err", err)
			return err
		}
		// Re-ensure kernel egress rules on every start so they survive reboots
		// and firewall flushes without iptables-persistent.
		if err := host.EnsureNATEgressRules(ctx, host.NewExecRunner()); err != nil {
			slog.Error("vpcd: NAT egress rule install failed", "err", err)
			return err
		}
		if cfg.ExternalMode == "nat" && len(cfg.ExternalPools) == 0 {
			slog.Warn("vpcd: nat mode with no external pool; synthesizing default transit pool",
				"name", host.NATTransitPoolName, "gateway", host.NATTransitGatewayIP)
			cfg.ExternalPools = append(cfg.ExternalPools, external.ExternalPoolConfig{
				Name: host.NATTransitPoolName, Gateway: host.NATTransitGatewayIP, PrefixLen: 24,
			})
		}
	}

	if err := ensureExternalCIDRReady(ctx, cfg.ExternalMode, wanBridge); err != nil {
		return err
	}

	if cfg.ExternalMode != "" {
		slog.Info("External network enabled", "mode", cfg.ExternalMode, "pools", len(cfg.ExternalPools))
	}
	// Fail-start if no chassis found — missing chassis means ovn-controller hasn't registered yet (boot race).
	chassisNames, err := discoverChassis(cfg.OVNSBAddr)
	if err != nil {
		return fmt.Errorf("vpcd: discover OVN chassis: %w", err)
	}
	if len(chassisNames) == 0 {
		return fmt.Errorf("vpcd: no OVN chassis registered in SBDB — is ovn-controller running and connected?")
	}
	slog.Info("vpcd: gateway chassis discovered", "chassis", chassisNames)

	uplinkMode := host.UplinkModePhysical
	switch bridgeMode {
	case BridgeModeVeth:
		uplinkMode = host.UplinkModeVeth
	case BridgeModeNAT:
		uplinkMode = host.UplinkModeRouted
	}
	natMode := policy.NATModeFromUplinkMode(uplinkMode)

	var topoOpts []topology.Option
	if dns := resolverDNSServer(cfg); dns != "" {
		topoOpts = append(topoOpts, topology.WithDNSServer(func() string { return dns }))
	}
	topoOpts = append(topoOpts, topology.WithIPSec(cfg.IPSecEnabled), topology.WithUnderlayMTU(cfg.UnderlayMTU))
	topoMgr := topology.NewLiveManager(liveClient, topoOpts...)

	igwPool, publicPool := selectExternalPools(cfg.ExternalMode, cfg.ExternalPools)

	egressPolicy := policy.EgressPolicy{BlockedWANPorts: cfg.BlockedWANPorts}
	if len(cfg.EgressBlockExemptVPCs) > 0 {
		egressPolicy.ExemptVPCs = make(map[string]bool, len(cfg.EgressBlockExemptVPCs))
		for _, id := range cfg.EgressBlockExemptVPCs {
			egressPolicy.ExemptVPCs[id] = true
		}
	}
	js, err := jetstream.New(nc)
	if err != nil {
		return fmt.Errorf("get JetStream context: %w", err)
	}

	// Read before anything applies a security group: a build below the
	// formation's recorded release refuses to start.
	if err := checkReleaseBuild(ctx, recordedBuild(js), releaseRetrySleep, cfg.Build); err != nil {
		slog.Error("vpcd: refusing to start", "err", err)
		return err
	}
	s3Lists, s3ListID := s3PrefixLists(cfg.Region, cfg.Cluster)
	sgMgr := policy.NewSecurityGroupManager(liveClient, egressPolicy, policy.WithPrefixLists(s3Lists, s3ListID))
	lists := &prefixListSet{set: nbPrefixListSet(liveClient), id: s3ListID}

	natOpts := []policy.Option{
		policy.WithFlowsBarrier(flowsBarrier),
		policy.WithNeighFlusher(neighFlusher(wanBridge)),
		policy.WithNeighPrimer(neighPrimer(wanBridge)),
	}
	if natMode == policy.NATModeRouted {
		natOpts = append(natOpts, policy.WithSNATExemptSet(policy.NATExemptSetName,
			append([]string{host.NATTransitCIDR}, cfg.NATExemptCIDRs...)))
	}
	if natMode == policy.NATModeRouted && publicPool != nil {
		natOpts = append(natOpts, policy.WithHostEIPBinder(hostEIPBinder(publicPool, cfg.OVNSBAddr)))
	}
	// Also handed to the reconciler, whose EIP datapath probe has to ARP the same
	// on-wire address the NAT rule is built from.
	var datapathIP policy.DatapathResolver
	var bindGatewayVPC func(ctx context.Context, externalIP, vpcID string) error
	if ociPools := ociPoolNames(cfg.ExternalPools); len(ociPools) > 0 {
		lookup := ocinet.NewLookup(ocinet.NewKVStore(js), ociPools)
		datapathIP = lookup.DatapathIP
		bindGatewayVPC = lookup.BindGateway
		natOpts = append(natOpts, policy.WithDatapathResolver(datapathIP))
		slog.Info("vpcd: OCI address pairs in use; NAT rules and host routes follow the private half",
			"pools", ociPools)
	}
	if fPools := floatingPoolNames(cfg.ExternalPools); len(fPools) > 0 {
		binder := floating.NewGatewayBinder(floating.NewKVStore(js), fPools)
		bindGatewayVPC = chainGatewayBinders(bindGatewayVPC, binder.BindGateway)
	}
	natMgr, err := policy.NewNATManager(liveClient, natMode, natOpts...)
	if err != nil {
		return fmt.Errorf("construct NAT manager: %w", err)
	}
	routeMgr := policy.NewRouteManager(liveClient)

	// vpcd holds the network capabilities needed for IMDS; STS/IAM stay in awsgw over NATS.
	imdsCtx, cancelIMDS := context.WithCancel(ctx)
	defer cancelIMDS()
	// listTaps drives the per-tap responder reconcile from the live OVS tap set on
	// this chassis (the IMDS patch ports on br-int carry the full ENI).
	listTaps := func(ctx context.Context) (map[string]string, error) {
		taps, err := host.ListIMDSTaps(ctx, host.NewExecRunner())
		if err != nil {
			return nil, err
		}
		live := make(map[string]string, len(taps))
		for _, t := range taps {
			live[t.ENIID] = t.Endpoint
		}
		return live, nil
	}
	// vpcd is the composition root for both planes IMDS straddles:
	// domains/ec2/instance/state supplies the on-disk VM state reader and the
	// record-space opener, so guestmetadata never imports the compute plane.
	if cfg.OpenInstanceRecords == nil {
		return fmt.Errorf("open instance record space: no instance record opener configured")
	}
	records, err := cfg.OpenInstanceRecords(ctx, nc)
	if err != nil {
		return fmt.Errorf("open instance record space: %w", err)
	}
	imdsSvc, err := guestmetadata.NewIMDSServiceImpl(
		ctx,
		nc,
		guestmetadata.NewNATSSTSAssumer(nc),
		guestmetadata.NewNATSProfileLookup(nc),
		guestmetadata.NewNATSPublicKeyLookup(nc),
		cfg.LocalVMs,
		records,
		listTaps,
		cfg.Region,
		cfg.NorthstarBaseDomain,
		cfg.NorthstarInternalDomain,
		cfg.ServicesDomain,
		cfg.CACert,
		cfg.ResolverNameservers,
		guestmetadata.NewHostBindAddrs(cfg.IMDSHostMetaIP, cfg.IMDSHostDNSIP),
	)
	if err != nil {
		return fmt.Errorf("construct IMDS service: %w", err)
	}
	if cfg.Cluster != nil {
		imdsSvc.ServeBindRequests(cfg.Cluster.Node, host.IMDSEndpointName)
	}
	if qlog := newQueryLogger(cfg); qlog != nil {
		imdsSvc.EnableQueryLog(qlog)
		qlogDone := make(chan struct{})
		go func() {
			defer close(qlogDone)
			qlog.Run(imdsCtx)
		}()
		defer func() {
			cancelIMDS()
			<-qlogDone
		}()
	}
	endpoints, err := setupEndpointProxy(cfg, js, imdsSvc, lists)
	if err != nil {
		return err
	}
	go func() {
		if err := imdsSvc.Run(imdsCtx); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("vpcd: IMDS service exited", "err", err)
		}
	}()

	dhcpMgr, dhcpSubs, err := startDHCPManagerIfNeeded(ctx, nc, js, cfg)
	if err != nil {
		return fmt.Errorf("start dhcp manager: %w", err)
	}
	defer func() {
		for _, s := range dhcpSubs {
			_ = s.Unsubscribe()
		}
		if dhcpMgr != nil {
			dhcpMgr.Stop()
		}
	}()

	// Host ingress plumbing only exists in routed-NAT mode; other modes keep
	// nil hooks so the IGW manager never touches host routes. The hooks only
	// nudge this node's host ingress loop, which owns the routes on every node.
	var routedIngress *external.RoutedIngressHooks
	var ingressNudge chan struct{}
	if bridgeMode == BridgeModeNAT {
		ingressNudge = make(chan struct{}, 1)
		nudge := func(context.Context, string, string, string) error {
			select {
			case ingressNudge <- struct{}{}:
			default:
			}
			return nil
		}
		routedIngress = &external.RoutedIngressHooks{Ensure: nudge, Remove: nudge}
	}

	gwAllocator := pickGatewayAllocator(igwPool, liveClient, dhcpMgr)
	igwMgr, err := external.NewIGWManager(external.IGWManagerConfig{
		OVN:           liveClient,
		Routes:        routeMgr,
		NAT:           natMgr,
		Pool:          igwPool,
		Allocator:     gwAllocator,
		Chassis:       chassisNames,
		NATMode:       natMode,
		FlowsBarrier:  flowsBarrier,
		RoutedIngress: routedIngress,
		GatewayMTU:    topology.GatewayMTU(cfg.UnderlayMTU, cfg.IPSecEnabled),
		NexthopSeed: func(ctx context.Context, lrpName, nexthopIP string) error {
			return host.SeedNexthopMAC(ctx, host.NewExecRunner(), cfg.OVNNBAddr, lrpName, nexthopIP)
		},
		NexthopClear: func(ctx context.Context, lrpName string) error {
			return host.ClearNexthopMAC(ctx, host.NewExecRunner(), cfg.OVNNBAddr, lrpName)
		},
	})
	if err != nil {
		return fmt.Errorf("construct IGW manager: %w", err)
	}
	// The lease loop can land on a different address after a NAK or an expiry.
	// Registered here rather than at manager construction because the IGW
	// manager that owns the gateway datapath does not exist until now.
	if dhcpMgr != nil {
		dhcpMgr.SetIPChangeHook(leaseIPChangeHook(igwMgr, nc))
		// Nothing else returns an address whose resource was deleted out from
		// under its lease, so the sweep runs for the life of the daemon.
		dhcpMgr.SetLeaseOwner(&leaseOwnerResolver{nc: nc, igwMgr: igwMgr})
		go runLeaseReaper(ctx, dhcpMgr, leaseReapInterval, leaseReapStartDelay)
		// Leases and gateway ports can already disagree by the time this vpcd
		// starts, and no lease event will ever fire to correct them.
		reconcileGatewayLeases(ctx, dhcpMgr, igwMgr)
	}
	eipMgr, err := external.NewEIPManager(natMgr, flowsBarrier)
	if err != nil {
		return fmt.Errorf("construct EIP manager: %w", err)
	}
	natgwMgr, err := external.NewNATGWManager(natMgr)
	if err != nil {
		return fmt.Errorf("construct NATGW manager: %w", err)
	}

	// Elect one vpcd for startup reconcile; without this, concurrent Get-then-Create on Logical_Router
	// produces duplicate rows that ovn-nbctl rejects. The drift loop shares the lease, so the two
	// passes exclude each other on this node too. Runtime events still fan out via queue groups.
	holder, _ := os.Hostname()
	leader := reconcile.NewLeaderLease(kvstore.OpenSyncBucket(js), reconcile.KeyVPCDReconcile, holder)
	releaseLeader, isLeader := reconcile.AcquireLeaderAtStart(ctx, leader)

	subscriber, err := subscribers.New(subscribers.Config{
		Topology: topoMgr,
		SG:       sgMgr,
		EIP:      eipMgr,
		NATGW:    natgwMgr,
		IGW:      igwMgr,
		MAC:      host.NewGatewayClaimProber(cfg.OVNSBAddr),
	})
	if err != nil {
		return fmt.Errorf("construct subscriber: %w", err)
	}
	subs, err := subscriber.Subscribe(nc)
	if err != nil {
		slog.Error("Failed to subscribe to VPC topics", "err", err)
		return err
	}
	defer func() {
		for _, s := range subs {
			_ = s.Unsubscribe()
		}
	}()

	peeringStore, err := ec2vpcpeering.OpenStore(ctx, js)
	if err != nil {
		return fmt.Errorf("open VPC peering store: %w", err)
	}

	tgwStore, err := ec2tgw.OpenStore(ctx, js)
	if err != nil {
		return fmt.Errorf("open Transit Gateway store: %w", err)
	}

	rec, err := reconcile.New(reconcile.Config{
		OVN:            liveClient,
		SG:             sgMgr,
		NAT:            natMgr,
		Routes:         routeMgr,
		IGW:            igwMgr,
		Topology:       topoMgr,
		LocalAZ:        cfg.AZ,
		NodeHostname:   holder,
		Chassis:        chassisNames,
		GatewayClaim:   host.NewGatewayClaimProber(cfg.OVNSBAddr),
		DNSServer:      resolverDNSServer(cfg),
		IPSecDisabled:  !cfg.IPSecEnabled,
		UnderlayMTU:    cfg.UnderlayMTU,
		DatapathIP:     datapathIP,
		BindGatewayVPC: bindGatewayVPC,
		// Re-read intent at prune time so a guest launched during a long apply
		// phase is not mistaken for an orphan and its dnat_and_snat swept.
		FreshIntent: func(ctx context.Context) (reconcile.IntentState, error) {
			return reconcile.LoadIntentFromKV(ctx, js, cfg.AZ)
		},
		// Local OVS is the only liveness signal the orphan sweep has that does not
		// come through KV, so it is what stops an unreadable ENI bucket reading as
		// an empty one and taking every running guest's port with it.
		LocalPorts: func(ctx context.Context) (map[string]struct{}, error) {
			return host.ListLocalPorts(ctx, host.NewExecRunner())
		},
		MarkIGWAttached: func(ctx context.Context, recordKey, vpcID string) error {
			kv, err := js.KeyValue(ctx, ec2igw.KVBucketIGW)
			if err != nil {
				return fmt.Errorf("open %s: %w", ec2igw.KVBucketIGW, err)
			}
			return ec2igw.MarkAttached(ctx, kv, recordKey, vpcID)
		},
		FlowsBarrier:       flowsBarrier,
		MarkPeeringActive:  peeringStore.MarkActive,
		MarkPeeringCleaned: peeringStore.MarkCleaned,
		MarkGWLBPortReleased: func(ctx context.Context, accountID, endpointID string) error {
			kv, err := js.KeyValue(ctx, ec2vpcendpoint.KVBucketVpcEndpoints)
			if err != nil {
				return fmt.Errorf("open %s: %w", ec2vpcendpoint.KVBucketVpcEndpoints, err)
			}
			return ec2vpcendpoint.MarkPortReleased(ctx, kv, accountID, endpointID)
		},
		TransitGateways: reconcile.TransitGatewayHooks{
			PrepareAttachment: func(ctx context.Context, accountID, id string) error {
				_, err := tgwStore.PrepareAttachment(ctx, accountID, id)
				return err
			},
			MarkTransitGatewayAvailable: tgwStore.MarkTransitGatewayAvailable,
			MarkTransitGatewayCleaned:   tgwStore.MarkTransitGatewayCleaned,
			MarkAttachmentAvailable:     tgwStore.MarkAttachmentAvailable,
			MarkAttachmentCleaned:       tgwStore.MarkAttachmentCleaned,
		},
	})
	if err != nil {
		return fmt.Errorf("construct reconciler: %w", err)
	}

	// Startup reconcile (leader-gated, apply-only). Topology pruning is skipped because intent may be
	// stale: a peer's vpc.create-sg could be mid-flight and a prune would sweep those port groups as
	// orphans. The EIP sweep still runs — see ReconcileApplyOnly. Drift loop uses full Reconcile.
	// startupErr seeds the drift loop's backoff so a resource the bootstrap pass
	// could not converge is retried on the short requeue, not a full interval.
	var startupErr error
	if isLeader {
		intent, intentErr := reconcile.LoadIntentFromKV(ctx, js, cfg.AZ)
		if intentErr != nil {
			slog.Warn("vpcd: startup intent load failed", "err", intentErr)
		} else if startupErr = rec.ReconcileApplyOnly(ctx, intent); startupErr != nil {
			slog.Warn("vpcd: startup reconcile failed", "err", startupErr)
		}
		releaseLeader()
	}

	// Periodic drift detection, leader-gated so only one vpcd scans at a time.
	loopCtx, loopCancel := context.WithCancel(ctx)
	defer loopCancel()
	loopDone := make(chan struct{})
	go func() {
		reconcile.DriftLoop(loopCtx, rec, nc, leader, cfg.AZ, startupErr, nil)
		close(loopDone)
	}()

	// One vpcd, under its own lease, keeps the NLB rows equal to the intents in KV.
	// The Southbound client feeds target health only; it never gates the realizer.
	var nlbSBClient *ovn.SBClient
	if cfg.OVNSBAddr != "" {
		nlbSBClient = ovn.NewSBClient(cfg.OVNSBAddr)
		defer nlbSBClient.Close()
		go connectSBWithRetry(loopCtx, nlbSBClient, sbRetryInterval)
	}
	go runNLBRealizer(loopCtx, liveClient, js, reconcile.NewLeaderLease(kvstore.OpenSyncBucket(js), keyVPCDNLB, holder), nlbSBClient, startNLBProbes(ctx, liveClient))

	// Every node flushes its own conntrack entries of NLB targets no longer served.
	flushSub, err := newNLBFlusher(host.NewExecRunner(), liveClient).subscribe(loopCtx, nc)
	if err != nil {
		return fmt.Errorf("subscribe %s: %w", networkv1.NLBFlushSubject, err)
	}
	defer func() { _ = flushSub.Unsubscribe() }()

	// Per-host ovn-controller wedge watchdog. Not leader-gated: a stale-SB wedge is
	// local to this chassis and usually strikes a non-leader placement host, so the
	// recovery must run on every node. Backstops the bring-up settle pass for runtime
	// SB re-bootstraps (snapshot install / compaction) with no deploy in flight.
	go runOVNControllerWatchdog(loopCtx, newOVNWatchdog(host.NewGatewayClaimProber(cfg.OVNSBAddr)))

	// Per host: releases an ovs-vswitchd that came up held in flow-restore-wait.
	go runVswitchdWatchdog(loopCtx, newVswitchdWatchdog(hostFlowRestore{r: host.NewExecRunner()}))

	// Host-side EIP plumbing, on every node. The drift loop above is leader-gated
	// because it writes the shared NB DB; routes and proxy-ARP are this host's
	// own, and a node that never wins the lease would otherwise have no path to
	// the guests it is running.
	go runHostEIPLoop(loopCtx, rec)

	// Host VPC ingress routes, on every node and outside the drift lease for the
	// same reason. Duplicate VPC CIDRs (every account's default VPC is
	// 172.31.0.0/16) share one host route: the bootstrap VPC holds it.
	if ingressNudge != nil {
		preferredVPC := ""
		if cfg.Bootstrap != nil {
			preferredVPC = cfg.Bootstrap.VpcId
		}
		go reconcile.RunHostIngress(loopCtx, js, &reconcile.HostIngress{
			OVN:    liveClient,
			Routes: host.VPCIngressRoutes{Runner: host.NewExecRunner()},
			LoadIntent: func(ctx context.Context) (reconcile.IntentState, error) {
				return reconcile.LoadIntentFromKV(ctx, js, cfg.AZ)
			},
			PreferredVPC: preferredVPC,
		}, ingressNudge)
	}

	// Host MSS clamp for peers behind NAT that never receive gateway_mtu's ICMP;
	// physical uplinks have no host hop, so the loop only clears a stale table.
	go runMSSClampLoop(loopCtx, host.NewExecRunner(), uplinkMode, topology.GatewayMTU(cfg.UnderlayMTU, cfg.IPSecEnabled))

	// Gateway endpoint capture, proxy view and status, on every node: the
	// capture rules and the proxy serve this host's own guests.
	if endpoints != nil {
		statusSub, err := endpoints.run(loopCtx, nc, js)
		if err != nil {
			return err
		}
		if statusSub != nil {
			defer func() { _ = statusSub.Unsubscribe() }()
		}
	}

	slog.Info("vpcd service started, waiting for VPC lifecycle events",
		"subscriptions", len(subs))

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan
	slog.Info("vpcd service shutting down")
	loopCancel()
	<-loopDone
	return nil
}

// newQueryLogger returns the DNS query logger, or nil when it is off or the
// node has no DNS shim to log.
func newQueryLogger(cfg *Config) *guestmetadata.QueryLogger {
	if !cfg.DNSQueryLog {
		return nil
	}
	if len(cfg.ResolverNameservers) == 0 {
		slog.Warn("vpcd: DNS query log is enabled but the VPC DNS shim is off; nothing is logged")
		return nil
	}
	node := ""
	if cfg.Cluster != nil {
		node = cfg.Cluster.Node
	}
	if node == "" {
		node, _ = os.Hostname()
	}
	p := cfg.Predastore
	store := objectstore.NewS3ObjectStoreFromConfig(p.Host, p.Region, p.AccessKey, p.SecretKey)
	slog.Info("vpcd: DNS query log enabled", "node", node)
	return guestmetadata.NewQueryLogger(store, node, cfg.Region)
}

// resolverDNSServer returns the OVN dhcp_options dns_server advertised to
// instances. With northstar configured, guests get the link-local VPC DNS
// address served by the per-tap shim (which forwards to ResolverNameservers);
// absent northstar it falls back to the upstream pool DNS.
func resolverDNSServer(cfg *Config) string {
	if len(cfg.ResolverNameservers) > 0 {
		return guestmetadata.VPCDNSServerIP
	}
	return pickDNSServer(cfg.ExternalPools)
}

// pickDNSServer returns the OVN dhcp_options dns_server from the first unscoped pool with DNS servers.
// Empty falls back to topology.NewLiveManager's default.
func pickDNSServer(pools []external.ExternalPoolConfig) string {
	for _, p := range pools {
		if p.Region == "" && p.AZ == "" && len(p.DNSServers) > 0 {
			return "{" + strings.Join(p.DNSServers, ", ") + "}"
		}
	}
	return ""
}

// startDHCPManagerIfNeeded starts the per-AZ DHCP Manager when any pool has Source="dhcp".
// Returns (nil, nil, nil) when not needed.
func startDHCPManagerIfNeeded(ctx context.Context, nc *nats.Conn, js jetstream.JetStream, cfg *Config) (*dhcp.Manager, []*nats.Subscription, error) {
	if cfg == nil || cfg.ExternalMode == "" {
		return nil, nil, nil
	}
	if !slices.ContainsFunc(cfg.ExternalPools, func(p external.ExternalPoolConfig) bool {
		return p.Source == external.SourceDHCP
	}) {
		return nil, nil, nil
	}

	store, err := dhcp.NewStore(ctx, js, cfg.AZ)
	if err != nil {
		return nil, nil, fmt.Errorf("create dhcp lease store: %w", err)
	}
	// Labels option 12 with this host so the upstream lease table groups by the
	// node that took each lease.
	nodeName, _ := os.Hostname()
	mgr, err := dhcp.NewManager(dhcp.ManagerConfig{
		Client:   dhcp.NewNClient4(0),
		Store:    store,
		NodeName: nodeName,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create dhcp manager: %w", err)
	}
	if err := mgr.Start(ctx); err != nil {
		return nil, nil, fmt.Errorf("start dhcp manager: %w", err)
	}
	subs, err := mgr.Subscribe(nc)
	if err != nil {
		mgr.Stop()
		return nil, nil, fmt.Errorf("subscribe dhcp manager: %w", err)
	}
	slog.Info("vpcd: dhcp manager started", "az", cfg.AZ, "subscriptions", len(subs))
	return mgr, subs, nil
}

// leaseRecordRebindTimeout bounds the daemon-side record reconcile. Larger than
// the daemon's own budget so its error text wins over a deadline from here.
const leaseRecordRebindTimeout = 75 * time.Second

// leaseIPChangeHook rebinds whatever was bound to a lease's old address after it
// moved. Gateway-LRP leases are internal transit plumbing vpcd owns outright, so
// they are rebound in-process. EIP and ENI-public addresses are API-visible and
// their records live daemon-side, so those go over TopicLeaseChanged.
func leaseIPChangeHook(igwMgr external.IGWManager, nc *nats.Conn) dhcp.IPChangeHook {
	return func(ctx context.Context, e dhcp.Entry, oldIP net.IP) error {
		if e.Lease == nil {
			return errors.New("lease ip change: nil lease")
		}
		if e.Purpose == dhcp.PurposeGatewayLRP {
			if e.VPCID == "" {
				return fmt.Errorf("gw-lrp lease %s carries no vpc_id; cannot rebind", e.Lease.ClientID)
			}
			prefixLen, _ := e.Lease.SubnetMask.Size()
			return igwMgr.RebindGatewayIP(ctx, e.VPCID, e.Lease.IP.String(), prefixLen)
		}
		return requestLeaseRecordRebind(ctx, nc, e, oldIP)
	}
}

// requestLeaseRecordRebind asks the daemon to move the resource record naming
// the old address. The old address is already released, so a failed or
// unanswered request means an API-visible record advertises an address nothing
// holds — it is returned so the manager logs it against the lease.
func requestLeaseRecordRebind(ctx context.Context, nc *nats.Conn, e dhcp.Entry, oldIP net.IP) error {
	if nc == nil {
		return fmt.Errorf("no NATS connection to rebind %q lease %s (%s -> %s)",
			e.Purpose, e.Lease.ClientID, oldIP, e.Lease.IP)
	}
	payload, err := json.Marshal(dhcp.LeaseChangedRequest{
		ClientID: e.Lease.ClientID,
		Purpose:  e.Purpose,
		PoolName: e.PoolName,
		VPCID:    e.VPCID,
		OldIP:    ipString(oldIP),
		NewIP:    ipString(e.Lease.IP),
	})
	if err != nil {
		return fmt.Errorf("marshal lease-changed request for %s: %w", e.Lease.ClientID, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, leaseRecordRebindTimeout)
	defer cancel()
	msg, err := nc.RequestWithContext(reqCtx, dhcp.TopicLeaseChanged, payload)
	if err != nil {
		return fmt.Errorf("request rebind of %q lease %s (%s -> %s): %w",
			e.Purpose, e.Lease.ClientID, oldIP, e.Lease.IP, err)
	}
	var reply dhcp.LeaseChangedReply
	if err := json.Unmarshal(msg.Data, &reply); err != nil {
		return fmt.Errorf("decode rebind reply for %s: %w", e.Lease.ClientID, err)
	}
	if reply.Error != "" {
		return fmt.Errorf("rebind of %q lease %s rejected: %s", e.Purpose, e.Lease.ClientID, reply.Error)
	}
	return nil
}

// ipString renders an IP for the wire, tolerating nil.
func ipString(ip net.IP) string {
	if ip == nil {
		return ""
	}
	return ip.String()
}

// pickGatewayAllocator returns a DHCPGatewayLRPAllocator for DHCP-sourced pools; otherwise StaticRangeAllocator.
func pickGatewayAllocator(pool *external.ExternalPoolConfig, ovnClient ovn.Client, mgr *dhcp.Manager) external.GatewayIPAllocator {
	if pool.IsDHCP() && mgr != nil {
		return dhcp.NewDHCPGatewayLRPAllocator(mgr)
	}
	return external.NewStaticRangeAllocator(ovnClient)
}

// resolveBridgeConfig picks bridge mode (auto-detecting when unset) and the WAN
// bridge: "br-wan" for bridged modes, the transit veth host end for nat mode.
func resolveBridgeConfig(cfgBridgeMode, externalIface, externalMode string) (string, string) {
	bridgeMode := cfgBridgeMode
	if bridgeMode == "" && externalIface != "" {
		bridgeMode = detectBridgeMode(externalIface, externalMode)
	} else if bridgeMode != "" {
		// An explicit value is obeyed, but it is as capable of being wrong as a
		// guess and nothing else ever checks it against the wiring.
		if ev := readBridgeEvidence(); mustBeNAT(bridgeMode) != ev.natTransit {
			slog.Error("vpcd: configured bridge_mode does not match the uplink wiring",
				append(ev.attrs(), "bridge_mode", bridgeMode, "external_iface", externalIface)...)
		}
	}
	if bridgeMode == BridgeModeNAT {
		return bridgeMode, host.NATTransitHostEnd
	}
	return bridgeMode, "br-wan"
}

// selectExternalPools splits configured pools by role. In nat mode the IGW
// gateway-LRP allocator draws from the transit pool (matched by name, never
// by index); any other pool carries public EIPs delivered via host plumbing.
// Other modes keep the first pool for the IGW and have no public split.
func selectExternalPools(externalMode string, pools []external.ExternalPoolConfig) (igwPool, publicPool *external.ExternalPoolConfig) {
	for i := range pools {
		p := pools[i]
		if externalMode == "nat" && p.Name != host.NATTransitPoolName {
			if publicPool == nil {
				publicPool = &p
			}
			continue
		}
		if igwPool == nil {
			igwPool = &p
		}
	}
	return igwPool, publicPool
}

// floatingPoolNames lists the pools whose addresses are floating objects moved
// between hosts, whose NAT gateway addresses must learn their VPC.
func floatingPoolNames(pools []external.ExternalPoolConfig) []string {
	var names []string
	for _, p := range pools {
		if p.IsFloating() {
			names = append(names, p.Name)
		}
	}
	return names
}

// chainGatewayBinders calls each non-nil binder, so OCI and floating pools in
// one cluster both learn a NAT gateway's VPC.
func chainGatewayBinders(binders ...func(ctx context.Context, externalIP, vpcID string) error) func(ctx context.Context, externalIP, vpcID string) error {
	var live []func(ctx context.Context, externalIP, vpcID string) error
	for _, b := range binders {
		if b != nil {
			live = append(live, b)
		}
	}
	if len(live) == 0 {
		return nil
	}
	return func(ctx context.Context, externalIP, vpcID string) error {
		var errs []error
		for _, b := range live {
			if err := b(ctx, externalIP, vpcID); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
}

// ociPoolNames lists the pools whose addresses are OCI pairs, and so need the
// public half mapped to a private one before it reaches OVN or a host route.
func ociPoolNames(pools []external.ExternalPoolConfig) []string {
	var names []string
	for _, p := range pools {
		if p.IsOCI() {
			names = append(names, p.Name)
		}
	}
	return names
}

// eipUplinkLocator returns what EnsureEIPIngress resolves the proxy-ARP uplink
// from. Vultr bare metal ARPs for a reserved IP on the public segment, so a
// floating pool uses the interface the node routes the internet through.
func eipUplinkLocator(pool *external.ExternalPoolConfig) (gateway, uplinkHint string) {
	if pool.IsFloating() {
		return host.InternetRouteProbe, ""
	}
	return pool.Gateway, pool.BindBridge
}

// hostEIPBinder builds the routed-mode host plumbing hooks for EIPs on the
// public pool: /32 route into OVN plus proxy-ARP on the uplink, which
// eipUplinkLocator says how to find.
func hostEIPBinder(pool *external.ExternalPoolConfig, sbAddr string) policy.HostEIPBinder {
	runner := host.NewExecRunner()
	prober := host.NewGatewayClaimProber(sbAddr)
	gateway, uplinkHint := eipUplinkLocator(pool)
	return policy.HostEIPBinder{
		Bind: func(eip policy.EIPSpec, gwLrpIP string) error {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if skip, err := skipForeignEIP(ctx, runner, eip); err != nil || skip {
				return err
			}
			return host.EnsureEIPIngress(ctx, runner, host.EIPIngress{
				EIP:         eip.ExternalIP,
				GwLrpIP:     gwLrpIP,
				PoolGateway: gateway,
				UplinkHint:  uplinkHint,
			})
		},
		Unbind: func(externalIP string) error {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return host.RemoveEIPIngress(ctx, runner, externalIP, gateway, uplinkHint)
		},
		List: func() ([]string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return host.ListEIPIngress(ctx, runner)
		},
		// The same authority skipForeignEIP uses, asked again at prune time: a
		// guest can move after the bind, and nothing else would take the route
		// and proxy-ARP off the node it left.
		Owns: func(portName string) (bool, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return host.HasLocalPort(ctx, runner, portName)
		},
		// A NAT gateway has no port, so locality is the VPC's gateway chassis:
		// its SNAT runs there and its egress leaves that node's uplink.
		GatewayElsewhere: func(vpcID string) (bool, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return prober.GatewayPortElsewhere(ctx, topology.GatewayChassisRedirectPort(vpcID))
		},
	}
}

// skipForeignEIP reports whether this EIP belongs to an instance on another
// chassis, and so is not this node's to plumb.
//
// Only a distributed EIP is skippable: it is reachable solely through the
// chassis its ENI is bound to, so a route installed anywhere else points at a
// MAC that will never answer. A centralised EIP hairpins through the gateway
// chassis and every node plumbs it, which is the behaviour before this gate.
// Local OVS is asked rather than the Southbound DB — the question is about
// this host, and nothing else can answer it wrongly.
func skipForeignEIP(ctx context.Context, runner host.Runner, eip policy.EIPSpec) (bool, error) {
	if eip.PortName == "" || eip.MAC == "" {
		return false, nil
	}
	local, err := host.HasLocalPort(ctx, runner, eip.PortName)
	if err != nil {
		return false, fmt.Errorf("check local binding for %s: %w", eip.PortName, err)
	}
	if local {
		return false, nil
	}
	slog.Debug("vpcd: EIP belongs to an instance on another chassis, leaving it alone",
		"eip", eip.ExternalIP, "port", eip.PortName)
	return true, nil
}

// neighFlusher builds the ARP-flush hook for AddEIP/DeleteEIP so recycled IPs re-resolve L2 immediately.
// No-op when wanBridge is unset.
func neighFlusher(wanBridge string) policy.NeighFlusher {
	return func(externalIP string) error {
		if wanBridge == "" {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return host.FlushNeigh(ctx, nil, wanBridge, externalIP)
	}
}

// neighPrimer builds the ARP-prime hook for distributed EIPs so recycled IPs are reachable immediately
// without waiting for an ARP reply. No-op when wanBridge or MAC is unset.
func neighPrimer(wanBridge string) policy.NeighPrimer {
	return func(eip policy.EIPSpec) error {
		if wanBridge == "" || eip.MAC == "" {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return host.ReplaceNeigh(ctx, nil, wanBridge, eip.ExternalIP, eip.MAC)
	}
}

// ifaceExists returns true when the kernel reports the named link.
var ifaceExists = func(name string) bool {
	return exec.Command("ip", "link", "show", name).Run() == nil
}

// mustBeNAT reports whether a bridge mode requires the routed-NAT transit veth.
func mustBeNAT(bridgeMode string) bool { return bridgeMode == BridgeModeNAT }

// wanVethOVSEnd is the OVS end of the pair that links a Linux WAN bridge to
// br-ext. Its presence is what distinguishes veth mode from direct.
const wanVethOVSEnd = "veth-wan-ovs"

// bridgeEvidence is what the kernel says about the two veths bridge mode is
// inferred from. Kept as a value so the detection can report what it saw
// alongside what it concluded.
type bridgeEvidence struct {
	natTransit bool
	wanVeth    bool
}

func (e bridgeEvidence) attrs() []any {
	return []any{host.NATTransitOVSEnd, e.natTransit, wanVethOVSEnd, e.wanVeth}
}

// mode is the bridge mode the evidence alone implies, and whether the two
// signals contradict each other. Both veths present is a node that has been set
// up twice in different modes, which is the state --teardown exists for.
func (e bridgeEvidence) mode() (string, bool) {
	switch {
	case e.natTransit && e.wanVeth:
		return BridgeModeNAT, true
	case e.natTransit:
		return BridgeModeNAT, false
	case e.wanVeth:
		return BridgeModeVeth, false
	default:
		return BridgeModeDirect, false
	}
}

// readBridgeEvidence asks the kernel which uplink veths exist.
func readBridgeEvidence() bridgeEvidence {
	return bridgeEvidence{
		natTransit: ifaceExists(host.NATTransitOVSEnd),
		wanVeth:    ifaceExists(wanVethOVSEnd),
	}
}

// detectBridgeMode infers bridge mode from the uplink veths, and reports the
// evidence rather than only the verdict — a wrong answer here misroutes every
// external packet, and the old log line named only the branch it took.
//
// externalMode is what the operator asked for, and is checked against the
// evidence rather than overriding it: the veths are what the datapath actually
// uses, so a disagreement is a broken node and saying so beats silently
// picking one. Passing "" skips that check.
func detectBridgeMode(externalIface, externalMode string) string {
	ev := readBridgeEvidence()
	mode, conflict := ev.mode()

	if conflict {
		slog.Error("vpcd: both uplink veths exist — this node has been set up in two modes; run setup-ovn.sh --teardown and set it up once",
			append(ev.attrs(), "external_iface", externalIface, "using_mode", mode)...)
	}
	if mismatch := externalMode != "" && (externalMode == "nat") != (mode == BridgeModeNAT); mismatch {
		slog.Error("vpcd: external_mode and the uplink wiring disagree — the datapath follows the wiring, so external traffic will not behave as configured",
			append(ev.attrs(), "external_mode", externalMode, "detected_mode", mode,
				"fix", "re-run setup-ovn.sh for external_mode, or correct external_mode")...)
	}
	if mode == BridgeModeDirect {
		slog.Warn("vpcd: no uplink veth found, assuming the WAN NIC is an OVS port",
			append(ev.attrs(), "external_iface", externalIface, "mode", mode)...)
		return mode
	}
	slog.Info("vpcd: bridge mode detected", append(ev.attrs(), "external_iface", externalIface, "mode", mode)...)
	return mode
}

// portToBr returns the OVS bridge owning port, or "" if not in OVSDB.
// Uses Output() not CombinedOutput(): AmbientCapabilities causes sudo PAM stderr that would corrupt the bridge name.
var portToBr = func(port string) (string, error) {
	out, err := sudoCommand("ovs-vsctl", "port-to-br", port).Output()
	if err != nil {
		var stderr string
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			stderr = strings.TrimSpace(string(exitErr.Stderr))
		}
		return "", fmt.Errorf("ovs-vsctl port-to-br %s: %s: %w", port, stderr, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// readLinkMaster returns the master of a kernel link via /sys/class/net/<iface>/master, or "" if none.
var readLinkMaster = func(iface string) (string, error) {
	target, err := os.Readlink(filepath.Join("/sys/class/net", iface, "master"))
	if err != nil {
		return "", err
	}
	return filepath.Base(target), nil
}

// verifyBridgeMode validates that the chosen mode matches host plumbing. Fail-start on mismatch:
// direct requires ExternalInterface on the WAN OVS bridge; veth requires veth-wan-ovs on OvnExternalBridge
// and veth-wan-br enslaved to the WAN Linux bridge.
func verifyBridgeMode(mode, externalIface, wanBridge string) error {
	switch mode {
	case BridgeModeDirect:
		if externalIface == "" {
			return fmt.Errorf("vpcd: direct bridge mode requires external_interface (the WAN NIC name)")
		}
		if wanBridge == "" {
			return fmt.Errorf("vpcd: direct bridge mode requires the WAN bridge (the OVS bridge holding the WAN NIC)")
		}
		br, err := portToBr(externalIface)
		if err != nil {
			return fmt.Errorf("vpcd: direct bridge mode: %w", err)
		}
		if br != wanBridge {
			return fmt.Errorf("vpcd: direct bridge mode: %q is on OVS bridge %q, expected %q",
				externalIface, br, wanBridge)
		}
		return nil
	case BridgeModeVeth:
		if wanBridge == "" {
			return fmt.Errorf("vpcd: veth bridge mode requires wan_bridge (the Linux bridge holding the WAN NIC)")
		}
		br, err := portToBr("veth-wan-ovs")
		if err != nil {
			return fmt.Errorf("vpcd: veth bridge mode: veth-wan-ovs not on OVS — is spinifex-veth-wan.service running? %w", err)
		}
		if br != OvnExternalBridge {
			return fmt.Errorf("vpcd: veth bridge mode: veth-wan-ovs is on OVS bridge %q, expected %q",
				br, OvnExternalBridge)
		}
		master, err := readLinkMaster("veth-wan-br")
		if err != nil {
			return fmt.Errorf("vpcd: veth bridge mode: veth-wan-br missing or has no master — is spinifex-veth-wan.service running? %w", err)
		}
		if master != wanBridge {
			return fmt.Errorf("vpcd: veth bridge mode: veth-wan-br master is %q, expected %q (wan_bridge)",
				master, wanBridge)
		}
		return nil
	case BridgeModeNAT:
		br, err := portToBr(host.NATTransitOVSEnd)
		if err != nil {
			return fmt.Errorf("vpcd: nat bridge mode: %s not on OVS — run setup-ovn.sh --nat-uplink: %w",
				host.NATTransitOVSEnd, err)
		}
		if br != OvnExternalBridge {
			return fmt.Errorf("vpcd: nat bridge mode: %s is on OVS bridge %q, expected %q",
				host.NATTransitOVSEnd, br, OvnExternalBridge)
		}
		if !ifaceExists(host.NATTransitHostEnd) {
			return fmt.Errorf("vpcd: nat bridge mode: %s link missing — run setup-ovn.sh --nat-uplink",
				host.NATTransitHostEnd)
		}
		return nil
	default:
		return fmt.Errorf("vpcd: unknown bridge_mode %q — supported values: %q, %q, %q",
			mode, BridgeModeDirect, BridgeModeVeth, BridgeModeNAT)
	}
}
