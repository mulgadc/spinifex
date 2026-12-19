package ovn_test

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
)

const (
	probeIP    = "10.0.1.200"
	probeGroup = "sg_aaaa"
)

func probeSetup(t *testing.T, withGroup bool) *ovn.LiveClient {
	t.Helper()
	cli := filterSetup(t)
	cli.SetNLBProbeChassis("chassis-a")
	if withGroup {
		require.NoError(t, cli.CreatePortGroup(t.Context(), probeGroup, nil))
	}
	return cli
}

func probedIntent(id string, gen uint64) networkv1.NLBIntent {
	in := filteredIntent(id, gen, nil, nlbListener("tcp", 80, false, "10.0.1.5"))
	in.ProbeSources = []networkv1.NLBHealthSource{{SubnetID: "subnet-1", IP: probeIP}}
	return in
}

func switchHolds(t *testing.T, cli *ovn.LiveClient, name, portUUID string) bool {
	t.Helper()
	switches, err := cli.ListLogicalSwitches(t.Context())
	require.NoError(t, err)
	i := slices.IndexFunc(switches, func(ls nbdb.LogicalSwitch) bool { return ls.Name == name })
	require.GreaterOrEqual(t, i, 0)
	return slices.Contains(switches[i].Ports, portUUID)
}

func groupHolds(t *testing.T, cli *ovn.LiveClient, portUUID string) bool {
	t.Helper()
	pg, err := cli.GetPortGroup(t.Context(), probeGroup)
	require.NoError(t, err)
	return slices.Contains(pg.Ports, portUUID)
}

// Verifies: ADR-0020:S9
// The probe port is bound to the writer's chassis, locked to its address and in the NLB groups.
func TestADR0020S9_ProbePortIsBoundLockedAndInTheNLBGroups(t *testing.T) {
	cli := probeSetup(t, true)
	ctx := t.Context()
	in := probedIntent("nlb-1", 3)
	res := applyFilter(t, cli, in)
	assert.Equal(t, 1, res.ProbePorts)

	name := ovn.NLBProbePortName("nlb-1", "subnet-1")
	lsp, err := cli.GetLogicalSwitchPort(ctx, name)
	require.NoError(t, err)
	addr := ovn.NLBProbeMAC("nlb-1", "subnet-1") + " " + probeIP
	assert.Equal(t, []string{addr}, lsp.Addresses)
	assert.Equal(t, []string{addr}, lsp.PortSecurity)
	assert.Equal(t, map[string]string{"requested-chassis": "chassis-a"}, lsp.Options)
	assert.Equal(t, map[string]string{
		ovn.ExternalIDNLBID: "nlb-1", ovn.ExternalIDVPCID: nlbVPC,
		ovn.ExternalIDSubnetID: "subnet-1", ovn.ExternalIDRole: ovn.NLBProbeRole,
	}, lsp.ExternalIDs)
	assert.True(t, switchHolds(t, cli, "subnet-1", lsp.UUID))
	assert.False(t, switchHolds(t, cli, "subnet-2", lsp.UUID))
	assert.True(t, groupHolds(t, cli, lsp.UUID))

	got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"nlb-1": 3}, got)

	res = applyFilter(t, cli, in)
	assert.Equal(t, 0, res.ProbePorts, "a second apply changes nothing")
}

func TestNLBProbeMAC_IsLocallyAdministeredUnicastAndStable(t *testing.T) {
	mac := ovn.NLBProbeMAC("nlb-1", "subnet-1")
	assert.Equal(t, mac, ovn.NLBProbeMAC("nlb-1", "subnet-1"))
	assert.NotEqual(t, mac, ovn.NLBProbeMAC("nlb-1", "subnet-2"))
	assert.Equal(t, "0a:", mac[:3])
}

// Verifies: ADR-0020:S9
// A new holder rebinds the probe port to its own chassis on its next pass.
func TestADR0020S9_NewHolderRebindsTheProbePort(t *testing.T) {
	cli := probeSetup(t, true)
	in := probedIntent("nlb-1", 3)
	applyFilter(t, cli, in)

	cli.SetNLBProbeChassis("chassis-b")
	got, err := cli.ReadNLBApplied(t.Context(), nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Empty(t, got, "a port bound to another chassis is not applied")

	res := applyFilter(t, cli, in)
	assert.Equal(t, 1, res.ProbePorts)
	lsp, err := cli.GetLogicalSwitchPort(t.Context(), ovn.NLBProbePortName("nlb-1", "subnet-1"))
	require.NoError(t, err)
	assert.Equal(t, "chassis-b", lsp.Options["requested-chassis"])
	assert.True(t, groupHolds(t, cli, lsp.UUID))
}

// Verifies: ADR-0020:S9
// The probe port waits for every NLB group; it never runs outside them.
func TestADR0020S9_ProbePortWaitsForItsGroups(t *testing.T) {
	cli := probeSetup(t, false)
	ctx := t.Context()
	in := probedIntent("nlb-1", 3)
	res := applyFilter(t, cli, in)
	assert.Equal(t, 0, res.ProbePorts)
	_, err := cli.GetLogicalSwitchPort(ctx, ovn.NLBProbePortName("nlb-1", "subnet-1"))
	require.Error(t, err)
	got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Empty(t, got)

	require.NoError(t, cli.CreatePortGroup(ctx, probeGroup, nil))
	res = applyFilter(t, cli, in)
	assert.Equal(t, 1, res.ProbePorts)
	got, err = cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"nlb-1": 3}, got)
}

// Verifies: ADR-0020:S9
// A probe port leaves its switch and groups with its source, and a deleting NLB is
// absent only once its probe port is gone.
func TestADR0020S9_ProbePortIsRemovedWithItsSourceAndTheNLB(t *testing.T) {
	cli := probeSetup(t, true)
	ctx := t.Context()
	in := probedIntent("nlb-1", 3)
	applyFilter(t, cli, in)
	lsp, err := cli.GetLogicalSwitchPort(ctx, ovn.NLBProbePortName("nlb-1", "subnet-1"))
	require.NoError(t, err)

	noProbe := in
	noProbe.ProbeSources = nil
	res := applyFilter(t, cli, noProbe)
	assert.Equal(t, 1, res.ProbePorts)
	_, err = cli.GetLogicalSwitchPort(ctx, lsp.Name)
	require.Error(t, err)
	assert.False(t, switchHolds(t, cli, "subnet-1", lsp.UUID))
	assert.False(t, groupHolds(t, cli, lsp.UUID))

	applyFilter(t, cli, in)
	deleting := in
	deleting.Deleting = true
	absent, err := cli.ReadNLBAbsent(ctx, nlbVPC, []networkv1.NLBIntent{deleting})
	require.NoError(t, err)
	assert.False(t, absent["nlb-1"], "the probe port is still there")

	applyFilter(t, cli)
	absent, err = cli.ReadNLBAbsent(ctx, nlbVPC, []networkv1.NLBIntent{deleting})
	require.NoError(t, err)
	assert.True(t, absent["nlb-1"])
}

// Verifies: ADR-0020:S9
// A port with the probe name that the writer does not own stops the apply.
func TestADR0020S9_ForeignPortWithTheProbeNameIsAnError(t *testing.T) {
	cli := probeSetup(t, true)
	ctx := t.Context()
	name := ovn.NLBProbePortName("nlb-1", "subnet-1")
	require.NoError(t, cli.CreateLogicalSwitchPort(ctx, "subnet-1", &nbdb.LogicalSwitchPort{Name: name}))
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{probedIntent("nlb-1", 3)})
	require.ErrorContains(t, err, "not a probe port")
}

// Verifies: ADR-0020:S10
// The writer of one VPC never removes the probe port of another VPC.
func TestADR0020S10_ProbePortsOfAnotherVPCStay(t *testing.T) {
	cli := probeSetup(t, true)
	ctx := t.Context()
	other := probedIntent("nlb-2", 1)
	other.VpcID = "vpc-bbbb"
	other.Mappings = []networkv1.NLBMapping{nlbMappingIn("subnet-other", "10.1.1.10", nlbListener("tcp", 80, false, "10.1.1.5"))}
	other.ProbeSources = []networkv1.NLBHealthSource{{SubnetID: "subnet-other", IP: probeIP}}
	_, err := cli.ApplyNLBIntents(ctx, "vpc-bbbb", []networkv1.NLBIntent{other})
	require.NoError(t, err)
	theirs, err := cli.GetLogicalSwitchPort(ctx, ovn.NLBProbePortName("nlb-2", "subnet-other"))
	require.NoError(t, err)

	res := applyFilter(t, cli)
	assert.Equal(t, 0, res.ProbePorts)
	_, err = cli.GetLogicalSwitchPort(ctx, theirs.Name)
	require.NoError(t, err)
	assert.True(t, switchHolds(t, cli, "subnet-other", theirs.UUID))
}

// The node plugs in only the probe ports bound to its own chassis, with the
// gateway of their subnet.
func TestNLBProbePorts_ReturnsThePortsBoundToThisChassis(t *testing.T) {
	cli := probeSetup(t, true)
	ctx := t.Context()
	require.NoError(t, cli.CreateLogicalRouterPort(ctx, "vpc-"+nlbVPC, &nbdb.LogicalRouterPort{
		Name: "rtr-subnet-1", MAC: "02:00:00:00:01:01", Networks: []string{"10.0.1.1/24"},
	}))
	in := probedIntent("nlb-1", 3)
	applyFilter(t, cli, in)

	got, err := cli.NLBProbePorts(ctx, nlbVPC)
	require.NoError(t, err)
	assert.Equal(t, []ovn.NLBProbePort{{
		Name: ovn.NLBProbePortName("nlb-1", "subnet-1"), LoadBalancerID: "nlb-1", SubnetID: "subnet-1",
		MAC: ovn.NLBProbeMAC("nlb-1", "subnet-1"), Addr: netip.MustParsePrefix(probeIP + "/24"), Gateway: netip.MustParseAddr("10.0.1.1"),
	}}, got)

	cli.SetNLBProbeChassis("chassis-b")
	got, err = cli.NLBProbePorts(ctx, nlbVPC)
	require.NoError(t, err)
	assert.Empty(t, got, "a port bound to another chassis is not this node's")

	got, err = cli.NLBProbePorts(ctx, "vpc-bbbb")
	require.NoError(t, err)
	assert.Empty(t, got)
}
