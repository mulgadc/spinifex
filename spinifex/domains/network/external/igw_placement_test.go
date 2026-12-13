package external

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/mock"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// activeChassis returns the chassis OVN makes active for the VPC's gateway
// port: the one with the highest Gateway_Chassis priority.
func activeChassis(t *testing.T, m *mock.Client, vpcID string) string {
	t.Helper()
	prefix := topology.GatewayRouterPort(vpcID) + "-"
	best, bestPrio := "", -1
	m.Mu.Lock()
	defer m.Mu.Unlock()
	for _, gc := range m.GatewayChassis {
		if strings.HasPrefix(gc.Name, prefix) && gc.Priority > bestPrio {
			best, bestPrio = gc.ChassisName, gc.Priority
		}
	}
	require.NotEmpty(t, best, "no gateway chassis bound for %s", vpcID)
	return best
}

func attachVPCs(t *testing.T, chassis []string, vpcs []string) *mock.Client {
	t.Helper()
	ctx := context.Background()
	m := mock.New()
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, err := NewIGWManager(IGWManagerConfig{
		OVN: m, Routes: policy.NewRouteManager(m), NAT: mustNAT(t, m), Pool: pool,
		Allocator: LinkLocalAllocator{}, Chassis: chassis, NATMode: policy.NATModeDistributed,
		FlowsBarrier: func() error { return nil }, GatewayFence: spreadOn,
	})
	require.NoError(t, err)
	for _, vpc := range vpcs {
		seedVPCRouter(t, m, vpc, "10.0.0.0/16")
		require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: vpc, InternetGatewayID: "igw-" + vpc}))
	}
	return m
}

// spreadOn is the fence of a cluster at level 4.
func spreadOn(write func(spread bool) error) error { return write(true) }

func mustNAT(t *testing.T, m *mock.Client) policy.NATManager {
	t.Helper()
	nm, err := policy.NewNATManager(m, policy.NATModeDistributed)
	require.NoError(t, err)
	return nm
}

func testVPCIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("vpc-%017x", 0x5eed0000+i*7919)
	}
	return ids
}

// One host must not be the active gateway for every VPC: prod had all 13
// active on one node, so all north-south traffic rode one 1 GbE uplink.
func TestAttachIGW_ActiveGatewaysSpreadAcrossChassis(t *testing.T) {
	chassis := []string{"node4", "node2", "node3", "node1"}
	vpcs := testVPCIDs(16)
	m := attachVPCs(t, chassis, vpcs)

	lead := map[string]int{}
	for _, vpc := range vpcs {
		lead[activeChassis(t, m, vpc)]++
	}
	for _, c := range chassis {
		assert.GreaterOrEqual(t, lead[c], 1, "chassis %s leads no gateway: %v", c, lead)
		assert.LessOrEqual(t, lead[c], 8, "chassis %s leads too many gateways: %v", c, lead)
	}
}

// The active chassis of a VPC must not depend on the order the Southbound
// database happens to list the chassis in.
func TestAttachIGW_ActiveGatewayIndependentOfDiscoveryOrder(t *testing.T) {
	vpcs := testVPCIDs(16)
	a := attachVPCs(t, []string{"node4", "node2", "node3", "node1"}, vpcs)
	b := attachVPCs(t, []string{"node1", "node2", "node3", "node4"}, vpcs)
	for _, vpc := range vpcs {
		assert.Equal(t, activeChassis(t, a, vpc), activeChassis(t, b, vpc), "vpc %s", vpc)
	}
}

// Below level 4 every gateway keeps the legacy order an older vpcd writes, so
// mixed versions never move a gateway.
func TestAttachIGW_LegacyOrderBelowSpreadLevel(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	mgr, err := NewIGWManager(IGWManagerConfig{
		OVN: m, Routes: policy.NewRouteManager(m), NAT: mustNAT(t, m), Pool: pool,
		Allocator: LinkLocalAllocator{}, Chassis: []string{"node4", "node2", "node3", "node1"},
		NATMode: policy.NATModeDistributed, FlowsBarrier: func() error { return nil },
		GatewayFence: func(write func(spread bool) error) error { return write(false) },
	})
	require.NoError(t, err)
	for _, vpc := range testVPCIDs(4) {
		seedVPCRouter(t, m, vpc, "10.0.0.0/16")
		require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: vpc, InternetGatewayID: "igw-" + vpc}))
		assert.Equal(t, "node4", activeChassis(t, m, vpc), "legacy order puts the first listed chassis first")
	}
}

// Once a port has chassis rows, attach leaves them to the reconcile pass, so an
// attach that read an older level cannot restore the order that pass wrote.
func TestAttachIGW_DoesNotOverwriteExistingChassisRows(t *testing.T) {
	ctx := context.Background()
	m := mock.New()
	pool := &ExternalPoolConfig{Name: "p", Gateway: "192.168.1.1", PrefixLen: 24}
	legacy := func(write func(spread bool) error) error { return write(false) }
	mgr, err := NewIGWManager(IGWManagerConfig{
		OVN: m, Routes: policy.NewRouteManager(m), NAT: mustNAT(t, m), Pool: pool,
		Allocator: LinkLocalAllocator{}, Chassis: []string{"node4", "node2", "node3", "node1"},
		NATMode: policy.NATModeDistributed, FlowsBarrier: func() error { return nil }, GatewayFence: legacy,
	})
	require.NoError(t, err)
	vpc := testVPCIDs(1)[0]
	seedVPCRouter(t, m, vpc, "10.0.0.0/16")
	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: vpc, InternetGatewayID: "igw-" + vpc}))
	require.Equal(t, 1, m.SetGatewayChassisPrioritiesCalls, "a new port gets its rows from attach")

	require.NoError(t, mgr.AttachIGW(ctx, IGWSpec{VPCID: vpc, InternetGatewayID: "igw-" + vpc}))
	assert.Equal(t, 1, m.SetGatewayChassisPrioritiesCalls, "a port with rows is left to the reconcile pass")
}
