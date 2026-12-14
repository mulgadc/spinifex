package external

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/mock"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

func seedVPCRouter(t *testing.T, m *mock.Client, vpcID, cidr string) {
	t.Helper()
	extIDs := map[string]string{"spinifex:vpc_id": vpcID}
	if cidr != "" {
		extIDs["spinifex:cidr"] = cidr
	}
	require.NoError(t, m.CreateLogicalRouter(context.Background(), &nbdb.LogicalRouter{
		Name:        topology.VPCRouter(vpcID),
		ExternalIDs: extIDs,
	}))
}

func newTestIGWManager(t *testing.T, m *mock.Client, mode policy.NATMode, pool *ExternalPoolConfig, allocator GatewayIPAllocator, chassis []string) (IGWManager, *int) {
	t.Helper()
	mgr, calls, err := newTestIGWManagerWithSeed(t, m, mode, pool, allocator, chassis, nil)
	require.NoError(t, err)
	return mgr, calls
}

// nexthopSeedCall records a single NexthopSeed invocation's arguments.
type nexthopSeedCall struct {
	lrpName   string
	nexthopIP string
}

// newTestIGWManagerWithSeed is newTestIGWManager plus an optional capturing
// NexthopSeed hook; pass nil to leave it unset (mirrors newTestIGWManager).
func newTestIGWManagerWithSeed(t *testing.T, m *mock.Client, mode policy.NATMode, pool *ExternalPoolConfig, allocator GatewayIPAllocator, chassis []string, seedCalls *[]nexthopSeedCall) (IGWManager, *int, error) {
	t.Helper()
	nm, err := policy.NewNATManager(m, mode)
	require.NoError(t, err)
	barrierCalls := 0
	cfg := IGWManagerConfig{
		OVN:       m,
		Routes:    policy.NewRouteManager(m),
		NAT:       nm,
		Pool:      pool,
		Allocator: allocator,
		Chassis:   chassis,
		NATMode:   mode,
		FlowsBarrier: func() error {
			barrierCalls++
			return nil
		},
	}
	if seedCalls != nil {
		cfg.NexthopSeed = func(_ context.Context, lrpName, nexthopIP string) error {
			*seedCalls = append(*seedCalls, nexthopSeedCall{lrpName: lrpName, nexthopIP: nexthopIP})
			return nil
		}
	}
	mgr, err := NewIGWManager(cfg)
	return mgr, &barrierCalls, err
}

func TestNewIGWManager_RejectsMissingDeps(t *testing.T) {
	_, err := NewIGWManager(IGWManagerConfig{NATMode: policy.NATModeDistributed})
	require.Error(t, err)

	nm, _ := policy.NewNATManager(mock.New(), policy.NATModeDistributed)
	_, err = NewIGWManager(IGWManagerConfig{
		OVN: mock.New(), Routes: policy.NewRouteManager(mock.New()), NAT: nm,
		Allocator: LinkLocalAllocator{},
	})
	require.Error(t, err, "NATMode unknown must be rejected")
}

func TestAttachIGW_Distributed_LinkLocalLRP(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, calls := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, []string{"chassis-a", "chassis-b"})

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	// Shared external switch + localnet created.
	_, err := m.GetLogicalSwitch(ctx, topology.ExternalSwitchShared())
	require.NoError(t, err)
	localnet, err := m.GetLogicalSwitchPort(ctx, topology.ExternalLocalnetPortShared())
	require.NoError(t, err)
	assert.Equal(t, "external", localnet.Options["network_name"])
	_, hasNat := localnet.Options["nat-addresses"]
	assert.False(t, hasNat, "nat-addresses is never valid on a localnet port")

	// Distributed mode needs this too. northd scopes each NAT entry with
	// is_chassis_resident(<vif port>), so the GARP leaves the chassis running
	// the instance — and without it nothing announces an EIP when it moves.
	gwPort, err := m.GetLogicalSwitchPort(ctx, topology.GatewaySwitchPort("vpc-1"))
	require.NoError(t, err)
	assert.Equal(t, "router", gwPort.Options["nat-addresses"],
		"an unadvertised EIP keeps resolving to the previous holder's MAC until the ARP cache ages out")

	// Gateway LRP exists with link-local network.
	lrp, err := m.GetLogicalRouterPort(ctx, topology.GatewayRouterPort("vpc-1"))
	require.NoError(t, err)
	assert.Equal(t, []string{linkLocalGatewayNetwork}, lrp.Networks)
	_, hasGwIP := lrp.ExternalIDs[gatewayIPExtIDKey]
	assert.False(t, hasGwIP, "link-local LRP must not record a gateway IP")

	// lr_in_ip_routing runs before lr_in_policy: without a default static route
	// every external destination drops before the reroute policy fires.
	// AttachIGW must install 0.0.0.0/0 → pool.Gateway on the VPC router.
	route, err := m.FindStaticRoute(ctx, topology.VPCRouter("vpc-1"), "0.0.0.0/0")
	require.NoError(t, err)
	require.NotNil(t, route, "AttachIGW must install the default static route so routing forwards to gw-port")
	require.NotNil(t, route.OutputPort)
	assert.Equal(t, topology.GatewayRouterPort("vpc-1"), *route.OutputPort)
	assert.Equal(t, pool.Gateway, route.Nexthop)

	// EnsureSubnetEgress installs per-subnet policy with the expected nexthop.
	require.NoError(t, mgr.EnsureSubnetEgress(ctx, "vpc-1", "subnet-pub", netip.MustParsePrefix("0.0.0.0/0")))
	policies, err := m.ListLogicalRouterPolicies(ctx, topology.VPCRouter("vpc-1"))
	require.NoError(t, err)
	require.Len(t, policies, 1)
	assert.Nil(t, policies[0].Nexthop)
	assert.Equal(t, []string{pool.Gateway}, policies[0].Nexthops)
	assert.Equal(t, topology.GatewayRouterPort("vpc-1"), policies[0].ExternalIDs["spinifex:output_port"])
	assert.Contains(t, policies[0].Match, topology.SubnetRouterPort("subnet-pub"))

	// Attach writes no chassis rows: the reconcile pass is their only writer.
	assert.Equal(t, 0, m.SetGatewayChassisPrioritiesCalls)
	assert.Equal(t, 0, m.SetGatewayChassisCalls)

	// Flows barrier ran.
	assert.Equal(t, 1, *calls)
}

func TestAttachIGW_Centralized_AllocatesGwLrpIP(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{
		Name: "p", Gateway: "192.168.1.1", PrefixLen: 24,
		GwLrpRangeStart: "192.168.1.240", GwLrpRangeEnd: "192.168.1.243",
	}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeCentralized, pool, NewStaticRangeAllocator(m), []string{"chassis-a"})

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	localnet, err := m.GetLogicalSwitchPort(ctx, topology.ExternalLocalnetPortShared())
	require.NoError(t, err)
	_, hasNat := localnet.Options["nat-addresses"]
	assert.False(t, hasNat, "nat-addresses is never valid on a localnet port")

	gwPort, err := m.GetLogicalSwitchPort(ctx, topology.GatewaySwitchPort("vpc-1"))
	require.NoError(t, err)
	assert.Equal(t, "router", gwPort.Options["nat-addresses"], "centralized mode must set nat-addresses=router on the gateway port")

	lrp, err := m.GetLogicalRouterPort(ctx, topology.GatewayRouterPort("vpc-1"))
	require.NoError(t, err)
	assert.Equal(t, []string{"192.168.1.240/24"}, lrp.Networks)
	assert.Equal(t, "192.168.1.240", lrp.ExternalIDs[gatewayIPExtIDKey])
}

// A localnet port created before NAT advertisement moved to the gateway port
// carries a stale nat-addresses that must be cleared on the next attach.
func TestAttachIGW_ClearsStaleLocalnetNATAddresses(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")

	extSwitchName := topology.ExternalSwitchShared()
	portName := topology.ExternalLocalnetPortShared()
	_, _, err := m.EnsureLogicalSwitch(ctx, &nbdb.LogicalSwitch{Name: extSwitchName})
	require.NoError(t, err)
	require.NoError(t, m.CreateLogicalSwitchPort(ctx, extSwitchName, &nbdb.LogicalSwitchPort{
		Name:      portName,
		Type:      "localnet",
		Addresses: []string{"unknown"},
		Options:   map[string]string{"network_name": "external", "nat-addresses": "router"},
	}))

	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, []string{"chassis-a"})
	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	localnet, err := m.GetLogicalSwitchPort(ctx, portName)
	require.NoError(t, err)
	_, hasNat := localnet.Options["nat-addresses"]
	assert.False(t, hasNat, "stale nat-addresses must be cleared from the localnet port")
	assert.Equal(t, "external", localnet.Options["network_name"], "converge must not drop network_name")
}

// TestAttachIGW_ConvergesNATAdvertisementOnAnAttachedVPC covers the upgrade
// path, which is the only path that matters on a running cluster. A VPC
// attached before EIPs were advertised takes the already-attached early return,
// and nothing else ever rewrites this port — so without a converge its EIPs
// stay unannounced for the life of the VPC.
func TestAttachIGW_ConvergesNATAdvertisementOnAnAttachedVPC(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")

	extSwitchName := topology.ExternalSwitchShared()
	gwPortName := topology.GatewaySwitchPort("vpc-1")
	_, _, err := m.EnsureLogicalSwitch(ctx, &nbdb.LogicalSwitch{Name: extSwitchName})
	require.NoError(t, err)
	require.NoError(t, m.CreateLogicalSwitchPort(ctx, extSwitchName, &nbdb.LogicalSwitchPort{
		Name:      gwPortName,
		Type:      "router",
		Addresses: []string{"router"},
		Options:   map[string]string{"router-port": topology.GatewayRouterPort("vpc-1")},
	}))

	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, []string{"chassis-a"})
	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	gwPort, err := m.GetLogicalSwitchPort(ctx, gwPortName)
	require.NoError(t, err)
	assert.Equal(t, "router", gwPort.Options["nat-addresses"],
		"an already-attached VPC must gain EIP advertisement, not keep silence")
	assert.Equal(t, topology.GatewayRouterPort("vpc-1"), gwPort.Options["router-port"],
		"converge must not drop router-port")
}

// The LRP address is written once at attach, so a lease re-issued on a new IP
// leaves the port answering ARP for an address nothing renews.
func TestRebindGatewayIP_MovesLRPAndStamp(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", PrefixLen: 23}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeCentralized, pool,
		fixedNexthopAllocator{ip: "192.168.1.115", prefix: 23, nexthop: "192.168.1.1"}, []string{"chassis-a"})
	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	// The port is rebound before the barrier runs, so its failure is not a rebind failure.
	mgr.(*igwManager).barrier = func() error { return errors.New("ovn-nbctl: timeout expired") }

	require.NoError(t, mgr.RebindGatewayIP(ctx, "vpc-1", "192.168.1.146", 23))

	lrp, err := m.GetLogicalRouterPort(ctx, topology.GatewayRouterPort("vpc-1"))
	require.NoError(t, err)
	assert.Equal(t, []string{"192.168.1.146/23"}, lrp.Networks, "the old address must not linger on the port")
	assert.Equal(t, "192.168.1.146", lrp.ExternalIDs[gatewayIPExtIDKey])
}

func TestRebindGatewayIP_IsIdempotent(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", PrefixLen: 23}
	mgr, barrierCalls := newTestIGWManager(t, m, policy.NATModeCentralized, pool,
		fixedNexthopAllocator{ip: "192.168.1.115", prefix: 23, nexthop: "192.168.1.1"}, []string{"chassis-a"})
	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	before := *barrierCalls

	// Rebinding to the address already on the port must not touch OVN at all.
	require.NoError(t, mgr.RebindGatewayIP(ctx, "vpc-1", "192.168.1.115", 23))
	assert.Equal(t, before, *barrierCalls, "a no-op rebind must not wait on the flows barrier")
}

// Routed mode pins the VPC SNAT to the transit IP, so a rebind must move it or
// egress keeps leaving via the released address.
func TestRebindGatewayIP_RoutedMovesSNAT(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", PrefixLen: 23}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeRouted, pool,
		fixedNexthopAllocator{ip: "10.99.0.10", prefix: 24, nexthop: "10.99.0.1"}, []string{"chassis-a"})
	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	require.NoError(t, mgr.RebindGatewayIP(ctx, "vpc-1", "10.99.0.20", 24))

	snat, err := m.FindNATByLogicalIP(ctx, topology.VPCRouter("vpc-1"), "snat", "10.0.0.0/16")
	require.NoError(t, err)
	require.NotNil(t, snat)
	assert.Equal(t, "10.99.0.20", snat.ExternalIP)
}

// A gw-lrp lease only exists because a port was attached, so a missing port is
// an unreachable OVSDB or a detach that kept the lease. Both mean an address is
// held with no owner and must surface rather than read as "nothing to do".
func TestRebindGatewayIP_MissingLRPErrors(t *testing.T) {
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	mgr, _ := newTestIGWManager(t, m, policy.NATModeCentralized, nil, LinkLocalAllocator{}, nil)

	err := mgr.RebindGatewayIP(context.Background(), "vpc-1", "192.168.1.146", 23)
	require.Error(t, err)
	assert.Contains(t, err.Error(), topology.GatewayRouterPort("vpc-1"))
}

func TestRebindGatewayIP_RejectsBadArgs(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	mgr, _ := newTestIGWManager(t, m, policy.NATModeCentralized, nil, LinkLocalAllocator{}, nil)

	assert.Error(t, mgr.RebindGatewayIP(ctx, "", "192.168.1.146", 23))
	assert.Error(t, mgr.RebindGatewayIP(ctx, "vpc-1", "", 23))
	assert.Error(t, mgr.RebindGatewayIP(ctx, "vpc-1", "192.168.1.146", 0))
}

func TestAttachIGW_IsIdempotent(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, nil, LinkLocalAllocator{}, nil)

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	// Still only one LRP.
	lrps, err := m.ListLogicalRouterPorts(ctx)
	require.NoError(t, err)
	gwCount := 0
	for _, lrp := range lrps {
		if lrp.Name == topology.GatewayRouterPort("vpc-1") {
			gwCount++
		}
	}
	assert.Equal(t, 1, gwCount)
}

func TestAttachIGW_NoPoolNoChassis_UsesLinkLocalFallbacks(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, nil, LinkLocalAllocator{}, nil)

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	route, err := m.FindStaticRoute(ctx, topology.VPCRouter("vpc-1"), "0.0.0.0/0")
	require.NoError(t, err)
	require.NotNil(t, route, "AttachIGW must install the default static route so routing forwards to gw-port")
	require.NotNil(t, route.OutputPort)
	assert.Equal(t, topology.GatewayRouterPort("vpc-1"), *route.OutputPort)
	assert.Equal(t, linkLocalGatewayNexthop, route.Nexthop)

	require.NoError(t, mgr.EnsureSubnetEgress(ctx, "vpc-1", "subnet-pub", netip.MustParsePrefix("0.0.0.0/0")))
	policies, err := m.ListLogicalRouterPolicies(ctx, topology.VPCRouter("vpc-1"))
	require.NoError(t, err)
	require.Len(t, policies, 1)
	assert.Nil(t, policies[0].Nexthop)
	assert.Equal(t, []string{linkLocalGatewayNexthop}, policies[0].Nexthops)
	assert.Equal(t, 0, m.SetGatewayChassisPrioritiesCalls)
}

func TestDetachIGW_RemovesVPCAttachmentPreservesSharedSwitch(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, []string{"chassis-a"})

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	require.NoError(t, mgr.DetachIGW(ctx, "vpc-1"))

	// Per-VPC attachment (gateway switch port + LRP + default route) is gone.
	_, err := m.GetLogicalSwitchPort(ctx, topology.GatewaySwitchPort("vpc-1"))
	assert.Error(t, err)
	_, err = m.GetLogicalRouterPort(ctx, topology.GatewayRouterPort("vpc-1"))
	assert.Error(t, err)
	route, err := m.FindStaticRoute(ctx, topology.VPCRouter("vpc-1"), "0.0.0.0/0")
	require.NoError(t, err)
	assert.Nil(t, route)

	// The shared external switch + localnet survive for other VPCs.
	_, err = m.GetLogicalSwitch(ctx, topology.ExternalSwitchShared())
	assert.NoError(t, err, "shared external switch must persist after detach")
	_, err = m.GetLogicalSwitchPort(ctx, topology.ExternalLocalnetPortShared())
	assert.NoError(t, err, "shared localnet must persist after detach")
}

func TestDetachIGW_IdempotentOnAbsent(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, nil, LinkLocalAllocator{}, nil)

	// Detaching a VPC that was never attached is a no-op, not an error.
	require.NoError(t, mgr.DetachIGW(ctx, "vpc-1"))
}

type failingAllocator struct{}

var _ GatewayIPAllocator = failingAllocator{}

func (failingAllocator) Allocate(_ context.Context, _ string, _ *ExternalPoolConfig) (string, int, string, bool, error) {
	return "", 0, "", false, errors.New("boom")
}

func (failingAllocator) Release(_ context.Context, _ string) error { return nil }

// fixedNexthopAllocator returns a non-empty nexthop so the IGW manager's
// allocator-nexthop override is exercised.
type fixedNexthopAllocator struct {
	ip      string
	prefix  int
	nexthop string
}

var _ GatewayIPAllocator = fixedNexthopAllocator{}

func (a fixedNexthopAllocator) Allocate(_ context.Context, _ string, _ *ExternalPoolConfig) (string, int, string, bool, error) {
	return a.ip, a.prefix, a.nexthop, true, nil
}

func (fixedNexthopAllocator) Release(_ context.Context, _ string) error { return nil }

// TestAttachIGW_Centralized_AllocatorNexthopOverridesPool covers the bug
// where DHCP-source pools have empty pool.Gateway and fell back to
// 169.254.0.2. Allocator-returned nexthop must win.
func TestAttachIGW_Centralized_AllocatorNexthopOverridesPool(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	// pool.Gateway empty (mirrors DHCP-source config).
	pool := &ExternalPoolConfig{Name: "p", PrefixLen: 24}
	alloc := fixedNexthopAllocator{ip: "192.168.1.50", prefix: 24, nexthop: "192.168.1.254"}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeCentralized, pool, alloc, []string{"chassis-a"})

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	require.NoError(t, mgr.EnsureSubnetEgress(ctx, "vpc-1", "subnet-pub", netip.MustParsePrefix("0.0.0.0/0")))
	policies, err := m.ListLogicalRouterPolicies(ctx, topology.VPCRouter("vpc-1"))
	require.NoError(t, err)
	require.Len(t, policies, 1)
	assert.Equal(t, []string{"192.168.1.254"}, policies[0].Nexthops, "allocator-supplied nexthop must override pool/link-local fallback")
}

func TestAttachIGW_AllocatorFailureLeavesNoGatewayPort(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeCentralized, pool, failingAllocator{}, nil)

	require.Error(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	// Allocation fails before any per-VPC object is created: no gateway LRP and
	// no gateway switch port. The shared switch is not VPC-owned, so it may exist.
	_, err := m.GetLogicalRouterPort(ctx, topology.GatewayRouterPort("vpc-1"))
	assert.Error(t, err, "gateway LRP must not be created when allocation fails")
	_, err = m.GetLogicalSwitchPort(ctx, topology.GatewaySwitchPort("vpc-1"))
	assert.Error(t, err, "gateway switch port must not be created when allocation fails")
}

// TestEnsureNATGatewaySubnetEgress installs an LR policy at NATGW priority
// (lower than IGW) reusing the gateway port. Without it, SNAT rewrites the
// source but the packet has no route out of the LR.
func TestEnsureNATGatewaySubnetEgress(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, []string{"chassis-a"})

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	require.NoError(t, mgr.EnsureNATGatewaySubnetEgress(ctx, "vpc-1", "subnet-priv", netip.MustParsePrefix("0.0.0.0/0")))

	policies, err := m.ListLogicalRouterPolicies(ctx, topology.VPCRouter("vpc-1"))
	require.NoError(t, err)
	require.Len(t, policies, 1)
	assert.Equal(t, policy.SubnetEgressPriorityNATGW, policies[0].Priority)
	assert.Nil(t, policies[0].Nexthop)
	assert.Equal(t, []string{pool.Gateway}, policies[0].Nexthops)
	assert.Equal(t, topology.GatewayRouterPort("vpc-1"), policies[0].ExternalIDs["spinifex:output_port"])
	assert.Contains(t, policies[0].Match, topology.SubnetRouterPort("subnet-priv"))
}

// TestEnsureNATGatewaySubnetEgress_IsIdempotent re-runs the install and
// asserts the row count stays at 1 (no drift, no duplicate).
func TestEnsureNATGatewaySubnetEgress_IsIdempotent(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, nil)

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	require.NoError(t, mgr.EnsureNATGatewaySubnetEgress(ctx, "vpc-1", "subnet-priv", netip.MustParsePrefix("0.0.0.0/0")))
	require.NoError(t, mgr.EnsureNATGatewaySubnetEgress(ctx, "vpc-1", "subnet-priv", netip.MustParsePrefix("0.0.0.0/0")))

	policies, err := m.ListLogicalRouterPolicies(ctx, topology.VPCRouter("vpc-1"))
	require.NoError(t, err)
	assert.Len(t, policies, 1)
}

// TestRemoveNATGatewaySubnetEgress removes the policy installed by
// EnsureNATGatewaySubnetEgress and is idempotent when absent.
func TestRemoveNATGatewaySubnetEgress(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, nil)

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	require.NoError(t, mgr.EnsureNATGatewaySubnetEgress(ctx, "vpc-1", "subnet-priv", netip.MustParsePrefix("0.0.0.0/0")))
	require.NoError(t, mgr.RemoveNATGatewaySubnetEgress(ctx, "vpc-1", "subnet-priv", netip.MustParsePrefix("0.0.0.0/0")))

	policies, err := m.ListLogicalRouterPolicies(ctx, topology.VPCRouter("vpc-1"))
	require.NoError(t, err)
	assert.Empty(t, policies)

	// Idempotent: second remove is a no-op.
	require.NoError(t, mgr.RemoveNATGatewaySubnetEgress(ctx, "vpc-1", "subnet-priv", netip.MustParsePrefix("0.0.0.0/0")))
}

// TestNATGatewaySubnetEgress_RejectsEmptyArgs guards the helper validation
// for callers that hand in zero values from malformed events.
func TestNATGatewaySubnetEgress_RejectsEmptyArgs(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, nil, LinkLocalAllocator{}, nil)

	require.Error(t, mgr.EnsureNATGatewaySubnetEgress(ctx, "", "subnet-priv", netip.MustParsePrefix("0.0.0.0/0")))
	require.Error(t, mgr.EnsureNATGatewaySubnetEgress(ctx, "vpc-1", "", netip.MustParsePrefix("0.0.0.0/0")))
	require.Error(t, mgr.RemoveNATGatewaySubnetEgress(ctx, "", "subnet-priv", netip.MustParsePrefix("0.0.0.0/0")))
	require.Error(t, mgr.RemoveNATGatewaySubnetEgress(ctx, "vpc-1", "", netip.MustParsePrefix("0.0.0.0/0")))
}

// TestEnsureNATGatewaySubnetEgress_RequiresAttachedIGW asserts a clear error
// when AttachIGW hasn't run — the gateway nexthop must exist or we'd install
// an unreachable policy. NATGW depends on IGW per AWS.
func TestEnsureNATGatewaySubnetEgress_RequiresAttachedIGW(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", PrefixLen: 24} // no Gateway → distributed link-local
	mgr, _ := newTestIGWManager(t, m, policy.NATModeCentralized, pool, failingAllocator{}, nil)

	err := mgr.EnsureNATGatewaySubnetEgress(ctx, "vpc-1", "subnet-priv", netip.MustParsePrefix("0.0.0.0/0"))
	require.Error(t, err, "missing gateway nexthop must surface as an error")
}

// TestRemoveNATGatewaySubnetEgress_PropagatesDeleteError verifies that an OVN
// delete error (e.g. router missing) bubbles up; DeleteSubnetEgress targets the
// VPC router by name and the mock returns "router not found".
func TestRemoveNATGatewaySubnetEgress_PropagatesDeleteError(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, nil, LinkLocalAllocator{}, nil)

	err := mgr.RemoveNATGatewaySubnetEgress(ctx, "vpc-missing", "subnet-priv", netip.MustParsePrefix("0.0.0.0/0"))
	require.Error(t, err)
}

// TestEnsureSystemInstanceEgress installs the /32 reroute plus the snat-only
// NAT, and asserts no inbound dnat_and_snat row exists (egress-only).
func TestEnsureSystemInstanceEgress(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, []string{"chassis-a"})

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	require.NoError(t, mgr.EnsureSystemInstanceEgress(ctx, "vpc-1", "subnet-k3s", "10.0.4.10", "203.0.113.7"))

	policies, err := m.ListLogicalRouterPolicies(ctx, topology.VPCRouter("vpc-1"))
	require.NoError(t, err)
	require.Len(t, policies, 1)
	assert.Equal(t, policy.SystemInstanceEgressPriority, policies[0].Priority)
	assert.Contains(t, policies[0].Match, "ip4.src == 10.0.4.10/32")

	var snat, dnat *nbdb.NAT
	for _, n := range m.NATs {
		switch n.Type {
		case "snat":
			snat = n
		case "dnat_and_snat":
			dnat = n
		}
	}
	require.NotNil(t, snat, "egress snat must be installed")
	assert.Equal(t, "203.0.113.7", snat.ExternalIP)
	assert.Equal(t, "10.0.4.10/32", snat.LogicalIP)
	assert.Nil(t, dnat, "egress-only: no inbound dnat_and_snat may be installed")
}

// TestEnsureEIPInstanceEgress installs the /32 exemption above the drop gate WITHOUT
// any snat row: an EIP's dnat_and_snat already SNATs the instance, so a second plain
// snat would be redundant. The exemption alone lets the EIP's inbound-connection
// reply bypass the subnet drop gate.
func TestEnsureEIPInstanceEgress(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, []string{"chassis-a"})

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	// Drop gate first (1100), then the EIP reroute above it (1200).
	require.NoError(t, mgr.EnsureSubnetEgressDrop(ctx, "vpc-1", "subnet-pub", netip.MustParsePrefix("0.0.0.0/0")))
	require.NoError(t, mgr.EnsureEIPInstanceEgress(ctx, "vpc-1", "subnet-pub", "10.0.4.10"))

	policies, err := m.ListLogicalRouterPolicies(ctx, topology.VPCRouter("vpc-1"))
	require.NoError(t, err)
	var exempt, drop *nbdb.LogicalRouterPolicy
	for i := range policies {
		switch policies[i].Priority {
		case policy.SystemInstanceEgressPriority:
			exempt = &policies[i]
		case policy.SubnetEgressPriorityDrop:
			drop = &policies[i]
		}
	}
	require.NotNil(t, exempt, "EIP /32 exemption must be installed")
	require.NotNil(t, drop, "drop gate must remain — the exemption covers the EIP, not the subnet")
	// This manager is distributed-NAT with a link-local gateway LRP, so the pool
	// gateway is outside every LRP subnet. A reroute there is silently discarded
	// by northd and the drop gate below would swallow the EIP's replies.
	assert.Equal(t, "allow", exempt.Action)
	assert.Nil(t, exempt.Nexthop)
	assert.Contains(t, exempt.Match, "ip4.src == 10.0.4.10/32")
	assert.Greater(t, exempt.Priority, drop.Priority, "EIP exemption must sit above the drop gate")

	for _, n := range m.NATs {
		assert.NotEqual(t, "snat", n.Type, "EIP egress is policy-only: dnat_and_snat already SNATs, no plain snat")
	}
}

// TestEnsureSystemInstanceEgress_IsIdempotent re-runs install; row counts stay 1.
func TestEnsureSystemInstanceEgress_IsIdempotent(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, nil)

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	require.NoError(t, mgr.EnsureSystemInstanceEgress(ctx, "vpc-1", "subnet-k3s", "10.0.4.10", "203.0.113.7"))
	require.NoError(t, mgr.EnsureSystemInstanceEgress(ctx, "vpc-1", "subnet-k3s", "10.0.4.10", "203.0.113.7"))

	policies, err := m.ListLogicalRouterPolicies(ctx, topology.VPCRouter("vpc-1"))
	require.NoError(t, err)
	assert.Len(t, policies, 1)
	snatCount := 0
	for _, n := range m.NATs {
		if n.Type == "snat" {
			snatCount++
		}
	}
	assert.Equal(t, 1, snatCount)
}

// TestRemoveSystemInstanceEgress tears down both the reroute and the snat and
// is idempotent on a second call.
func TestRemoveSystemInstanceEgress(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, nil)

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	require.NoError(t, mgr.EnsureSystemInstanceEgress(ctx, "vpc-1", "subnet-k3s", "10.0.4.10", "203.0.113.7"))
	require.NoError(t, mgr.RemoveSystemInstanceEgress(ctx, "vpc-1", "subnet-k3s", "10.0.4.10", "203.0.113.7"))

	policies, err := m.ListLogicalRouterPolicies(ctx, topology.VPCRouter("vpc-1"))
	require.NoError(t, err)
	assert.Empty(t, policies)
	for _, n := range m.NATs {
		assert.NotEqual(t, "snat", n.Type, "snat must be removed")
	}

	require.NoError(t, mgr.RemoveSystemInstanceEgress(ctx, "vpc-1", "subnet-k3s", "10.0.4.10", "203.0.113.7"))
}

// TestSystemInstanceEgress_RejectsBadArgs guards validation for malformed events.
func TestSystemInstanceEgress_RejectsBadArgs(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, nil)
	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	require.Error(t, mgr.EnsureSystemInstanceEgress(ctx, "", "subnet-k3s", "10.0.4.10", "203.0.113.7"))
	require.Error(t, mgr.EnsureSystemInstanceEgress(ctx, "vpc-1", "", "10.0.4.10", "203.0.113.7"))
	require.Error(t, mgr.EnsureSystemInstanceEgress(ctx, "vpc-1", "subnet-k3s", "not-an-ip", "203.0.113.7"))
	require.Error(t, mgr.EnsureSystemInstanceEgress(ctx, "vpc-1", "subnet-k3s", "10.0.4.10", ""))
}

// TestEnsureSystemInstanceEgress_RequiresAttachedIGW asserts a clear error when
// no gateway nexthop exists — without it the reroute would be unreachable.
func TestEnsureSystemInstanceEgress_RequiresAttachedIGW(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", PrefixLen: 24} // no Gateway → no centralized nexthop
	mgr, _ := newTestIGWManager(t, m, policy.NATModeCentralized, pool, failingAllocator{}, nil)

	err := mgr.EnsureSystemInstanceEgress(ctx, "vpc-1", "subnet-k3s", "10.0.4.10", "203.0.113.7")
	require.Error(t, err)
}

// TestRemoveSubnetEgress_RejectsEmptyArgs covers the IGW-priority sibling of
// the NATGW empty-arg guard. Both vpcID and subnetID are mandatory.
func TestRemoveSubnetEgress_RejectsEmptyArgs(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, nil, LinkLocalAllocator{}, nil)

	require.Error(t, mgr.RemoveSubnetEgress(ctx, "", "subnet-priv", netip.MustParsePrefix("0.0.0.0/0")))
	require.Error(t, mgr.RemoveSubnetEgress(ctx, "vpc-1", "", netip.MustParsePrefix("0.0.0.0/0")))
}

// TestRemoveSubnetEgress_PropagatesDeleteError exercises the delegate path
// to policy.RouteManager.DeleteSubnetEgress when the router doesn't exist.
func TestRemoveSubnetEgress_PropagatesDeleteError(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	mgr, _ := newTestIGWManager(t, m, policy.NATModeDistributed, nil, LinkLocalAllocator{}, nil)

	err := mgr.RemoveSubnetEgress(ctx, "vpc-missing", "subnet-pub", netip.MustParsePrefix("0.0.0.0/0"))
	require.Error(t, err)
}

// TestAttachIGW_NexthopSeed_CalledWhenGatewayOwnsNAT covers centralized and
// routed modes, both of which give the gateway LRP a real pool IP and a
// non-empty wanNexthop — AttachIGW must invoke NexthopSeed with the gateway
// port name and the resolved nexthop right after AddDefaultRoute.
func TestAttachIGW_NexthopSeed_CalledWhenGatewayOwnsNAT(t *testing.T) {
	for _, mode := range []policy.NATMode{policy.NATModeCentralized, policy.NATModeRouted} {
		t.Run(mode.String(), func(t *testing.T) {
			ctx := context.Background()
			m := mock.New()
			seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
			pool := &ExternalPoolConfig{
				Name: "p", Gateway: "192.168.1.1", PrefixLen: 24,
				GwLrpRangeStart: "192.168.1.240", GwLrpRangeEnd: "192.168.1.243",
			}
			var seedCalls []nexthopSeedCall
			mgr, _, err := newTestIGWManagerWithSeed(t, m, mode, pool, NewStaticRangeAllocator(m), []string{"chassis-a"}, &seedCalls)
			require.NoError(t, err)

			require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

			require.Len(t, seedCalls, 1, "NexthopSeed must be invoked exactly once on attach")
			assert.Equal(t, topology.GatewayRouterPort("vpc-1"), seedCalls[0].lrpName)
			assert.Equal(t, "192.168.1.1", seedCalls[0].nexthopIP)
		})
	}
}

// The distributed gateway port is link-local, so an upstream router that ignores
// ARP from 169.254.0.1 never resolves; only the seeded binding gives the VPC egress.
// Verifies: Q-98.
func TestAttachIGW_NexthopSeed_CalledWhenModeIsDistributed(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	var seedCalls []nexthopSeedCall
	mgr, _, err := newTestIGWManagerWithSeed(t, m, policy.NATModeDistributed, pool, LinkLocalAllocator{}, []string{"chassis-a"}, &seedCalls)
	require.NoError(t, err)

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	require.Len(t, seedCalls, 1, "NexthopSeed must be invoked exactly once on attach")
	assert.Equal(t, topology.GatewayRouterPort("vpc-1"), seedCalls[0].lrpName)
	assert.Equal(t, "192.168.1.1", seedCalls[0].nexthopIP)
}

// A link-local nexthop is on the gateway port's own /30 and answers ARP, so
// there is nothing to seed.
func TestAttachIGW_NexthopSeed_NotCalledForLinkLocalNexthop(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	var seedCalls []nexthopSeedCall
	mgr, _, err := newTestIGWManagerWithSeed(t, m, policy.NATModeDistributed, nil, LinkLocalAllocator{}, []string{"chassis-a"}, &seedCalls)
	require.NoError(t, err)

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))

	assert.Empty(t, seedCalls)
}

// TestAttachIGW_NexthopSeed_NilHookSkipped asserts a nil NexthopSeed (the
// default in all existing tests/wiring paths) is simply never called, and
// AttachIGW proceeds normally.
func TestAttachIGW_NexthopSeed_NilHookSkipped(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	pool := &ExternalPoolConfig{
		Name: "p", Gateway: "192.168.1.1", PrefixLen: 24,
		GwLrpRangeStart: "192.168.1.240", GwLrpRangeEnd: "192.168.1.243",
	}
	mgr, _ := newTestIGWManager(t, m, policy.NATModeCentralized, pool, NewStaticRangeAllocator(m), []string{"chassis-a"})

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
}

// failingLRPUpdateClient fails UpdateLogicalRouterPort; the mock has no hook.
type failingLRPUpdateClient struct{ *mock.Client }

func (failingLRPUpdateClient) UpdateLogicalRouterPort(context.Context, *nbdb.LogicalRouterPort) error {
	return errors.New("nb unavailable")
}

func newGatewayMTUManager(t *testing.T, c ovn.Client, mtu int) IGWManager {
	t.Helper()
	nm, err := policy.NewNATManager(c, policy.NATModeDistributed)
	require.NoError(t, err)
	mgr, err := NewIGWManager(IGWManagerConfig{
		OVN:        c,
		Routes:     policy.NewRouteManager(c),
		NAT:        nm,
		Allocator:  LinkLocalAllocator{},
		Chassis:    []string{"chassis-a"},
		NATMode:    policy.NATModeDistributed,
		GatewayMTU: mtu,
	})
	require.NoError(t, err)
	return mgr
}

func seedGatewayLRP(t *testing.T, m *mock.Client, vpcID string, opts map[string]string) {
	t.Helper()
	require.NoError(t, m.CreateLogicalRouterPort(context.Background(), topology.VPCRouter(vpcID), &nbdb.LogicalRouterPort{
		Name:     topology.GatewayRouterPort(vpcID),
		MAC:      "02:00:00:00:00:01",
		Networks: []string{"169.254.0.1/30"},
		Options:  opts,
	}))
}

func seedGatewaySwitchPort(t *testing.T, m *mock.Client, vpcID string) {
	t.Helper()
	ctx := context.Background()
	_, _, err := m.EnsureLogicalSwitch(ctx, &nbdb.LogicalSwitch{Name: topology.ExternalSwitchShared()})
	require.NoError(t, err)
	require.NoError(t, m.CreateLogicalSwitchPort(ctx, topology.ExternalSwitchShared(), &nbdb.LogicalSwitchPort{
		Name:    topology.GatewaySwitchPort(vpcID),
		Type:    "router",
		Options: map[string]string{"router-port": topology.GatewayRouterPort(vpcID), natAdvertiseOption: "router"},
	}))
}

func gatewayLRPOptions(t *testing.T, m *mock.Client, vpcID string) map[string]string {
	t.Helper()
	lrp, err := m.GetLogicalRouterPort(context.Background(), topology.GatewayRouterPort(vpcID))
	require.NoError(t, err)
	return lrp.Options
}

func TestAttachIGW_SetsGatewayMTUOnNewAttach(t *testing.T) {
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	mgr := newGatewayMTUManager(t, m, 1442)
	require.NoError(t, mgr.AttachIGW(context.Background(), IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	assert.Equal(t, "1442", gatewayLRPOptions(t, m, "vpc-1")[gatewayMTUOption])
}

func TestAttachIGW_ConvergesGatewayMTUOnAnAttachedVPC(t *testing.T) {
	for name, opts := range map[string]map[string]string{
		"missing": nil,
		"stale":   {gatewayMTUOption: "1408"},
	} {
		t.Run(name, func(t *testing.T) {
			m := mock.New()
			seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
			seedGatewayLRP(t, m, "vpc-1", opts)
			seedGatewaySwitchPort(t, m, "vpc-1")
			mgr := newGatewayMTUManager(t, m, 1442)
			require.NoError(t, mgr.AttachIGW(context.Background(), IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
			assert.Equal(t, "1442", gatewayLRPOptions(t, m, "vpc-1")[gatewayMTUOption])
		})
	}
}

func TestAttachIGW_SetsGatewayMTUOnExistingLRPWithoutSwitchPort(t *testing.T) {
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	seedGatewayLRP(t, m, "vpc-1", nil)
	mgr := newGatewayMTUManager(t, m, 1442)
	require.NoError(t, mgr.AttachIGW(context.Background(), IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	assert.Equal(t, "1442", gatewayLRPOptions(t, m, "vpc-1")[gatewayMTUOption])
}

func TestAttachIGW_ZeroGatewayMTUManagesNothing(t *testing.T) {
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	mgr := newGatewayMTUManager(t, m, 0)
	require.NoError(t, mgr.AttachIGW(context.Background(), IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	assert.NotContains(t, gatewayLRPOptions(t, m, "vpc-1"), gatewayMTUOption)
}

func TestAttachIGW_GatewayMTUPreservesOtherLRPOptions(t *testing.T) {
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	seedGatewayLRP(t, m, "vpc-1", map[string]string{"reside-on-redirect-chassis": "true"})
	seedGatewaySwitchPort(t, m, "vpc-1")
	mgr := newGatewayMTUManager(t, m, 1442)
	require.NoError(t, mgr.AttachIGW(context.Background(), IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	opts := gatewayLRPOptions(t, m, "vpc-1")
	assert.Equal(t, "1442", opts[gatewayMTUOption])
	assert.Equal(t, "true", opts["reside-on-redirect-chassis"])
}

func TestAttachIGW_GatewayMTUUpdateErrorNamesThePort(t *testing.T) {
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	seedGatewayLRP(t, m, "vpc-1", nil)
	seedGatewaySwitchPort(t, m, "vpc-1")
	mgr := newGatewayMTUManager(t, failingLRPUpdateClient{m}, 1442)
	err := mgr.AttachIGW(context.Background(), IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), topology.GatewayRouterPort("vpc-1"))
}

// Static_MAC_Binding is a root table, so DetachIGW must remove the seeded rows
// itself, before the ports go, so a racing reattach keeps its new binding.
func TestDetachIGW_NexthopClear_Called(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	seedVPCRouter(t, m, "vpc-1", "10.0.0.0/16")
	nm, err := policy.NewNATManager(m, policy.NATModeDistributed)
	require.NoError(t, err)
	var cleared []string
	var portErr error
	mgr, err := NewIGWManager(IGWManagerConfig{
		OVN:          m,
		Routes:       policy.NewRouteManager(m),
		NAT:          nm,
		Pool:         &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24},
		Allocator:    LinkLocalAllocator{},
		Chassis:      []string{"chassis-a"},
		NATMode:      policy.NATModeDistributed,
		FlowsBarrier: func() error { return nil },
		NexthopClear: func(ctx context.Context, lrpName string) error {
			cleared = append(cleared, lrpName)
			if _, err := m.GetLogicalSwitchPort(ctx, topology.GatewaySwitchPort("vpc-1")); err != nil {
				portErr = fmt.Errorf("switch gateway port already deleted: %w", err)
			} else if _, err := m.GetLogicalRouterPort(ctx, lrpName); err != nil {
				portErr = fmt.Errorf("gateway router port already deleted: %w", err)
			}
			return nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: "vpc-1", InternetGatewayID: "igw-1"}))
	require.Empty(t, cleared)

	require.NoError(t, mgr.DetachIGW(ctx, "vpc-1"))

	assert.Equal(t, []string{topology.GatewayRouterPort("vpc-1")}, cleared)
	assert.NoError(t, portErr, "the bindings must be cleared before the gateway ports are deleted")
}
