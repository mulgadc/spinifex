package ovn_test

import (
	"slices"
	"testing"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

const publicVIP = "198.51.100.7"

func publicMapping(vip, pub string, ls ...networkv1.NLBListener) networkv1.NLBMapping {
	m := nlbMapping(vip, ls...)
	m.PublicVIP = pub
	return m
}

func publicIntent(gen uint64, ls ...networkv1.NLBListener) networkv1.NLBIntent {
	in := nlbIntent("nlb-1", gen, publicMapping("10.0.1.10", publicVIP, ls...))
	in.SecurityGroupIDs = []string{"sg-aaaa"}
	in.InboundRules = []networkv1.NLBRule{tcpRule(80, 80, "203.0.113.0/24", "", "")}
	return in
}

// The names kept in this package are the names topology gives the objects.
func TestNLBNames_MatchTopology(t *testing.T) {
	assert.Equal(t, ovn.ExternalSwitchShared, topology.ExternalSwitchShared())
	assert.Equal(t, topology.VPCRouter(nlbVPC), ovn.VPCRouterName(nlbVPC))
}

// Verifies: ADR-0020:S8
// The public rows are only in the gateway group, which only the VPC router
// holds. The switch rows also serve the public VIP.
func TestADR0020S8_PublicRowsJoinTheRouterGroupOnly(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	in := publicIntent(1, nlbListener("tcp", 80, false, "10.0.1.5"), nlbListener("tcp", 443, true, "10.0.1.5"))

	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)

	st := ovn.ReadNLBState(ctx, t, cli)
	g, gw := ovn.NLBGroupName(nlbVPC), ovn.NLBGatewayGroupName(nlbVPC)
	assert.Equal(t, []string{"nlb-nlb-1-tcp", "nlb-nlb-1-tcp-sticky"}, st.Groups[g].LoadBalancer)
	assert.Equal(t, []string{"nlb-nlb-1-tcp-pub", "nlb-nlb-1-tcp-sticky-pub"}, st.Groups[gw].LoadBalancer)
	assert.Equal(t, []string{gw}, st.Routers[topology.VPCRouter(nlbVPC)])
	for _, sw := range []string{"subnet-1", "subnet-2", "subnet-other", "ext-shared"} {
		assert.NotContains(t, st.Switches[sw], gw, "switch %s", sw)
	}

	pub := st.Rows["nlb-nlb-1-tcp-pub"]
	assert.Equal(t, map[string]string{publicVIP + ":80": "10.0.1.5:80"}, pub.Vips)
	assert.Equal(t, map[string]string{"neighbor_responder": "all"}, pub.Options)
	assert.Empty(t, pub.SelectionFields)
	sticky := st.Rows["nlb-nlb-1-tcp-sticky-pub"]
	assert.Equal(t, map[string]string{publicVIP + ":443": "10.0.1.5:443"}, sticky.Vips)
	assert.NotEmpty(t, sticky.SelectionFields)

	private := st.Rows["nlb-nlb-1-tcp"]
	assert.Equal(t, map[string]string{"10.0.1.10:80": "10.0.1.5:80", publicVIP + ":80": "10.0.1.5:80"}, private.Vips)
	assert.Empty(t, private.Options)
	for _, r := range st.Rows {
		assert.NotContains(t, r.Options, "lb_force_snat_ip", "row %s", r.Name)
	}
	for _, rt := range st.Routers {
		assert.NotContains(t, rt, g, "the private group is on no router")
	}

	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, ovn.NLBApplyResult{}, res, "a second apply changes nothing")
}

// Verifies: ADR-0020:S8
// The shared external switch holds the drops of the public VIP only, and gets
// them in the same transaction as the public row, before it.
func TestADR0020S8_PublicDropIsOnTheExternalSwitchWithTheRow(t *testing.T) {
	cli := filterSetup(t)
	var ops []ovsdb.Operation
	ovn.SetNLBOpsHook(t, func(o []ovsdb.Operation) { ops = o })

	applyFilter(t, cli, publicIntent(1, nlbListener("tcp", 80, false, "10.0.1.5")))
	acls := ovn.SwitchACLs(t.Context(), t, cli)
	pubDrops := []string{
		"ip4.dst == " + publicVIP + " && !(tcp.dst == 80)",
		"ip4.dst == " + publicVIP + " && tcp.dst == 80 && !(ip4.src == 203.0.113.0/24)",
	}
	assert.ElementsMatch(t, pubDrops, filterMatches(acls["ext-shared"]))
	assert.Subset(t, filterMatches(acls["subnet-1"]), pubDrops, "a VPC client to the public VIP is filtered too")
	assert.Len(t, acls["subnet-1"], 4)
	assert.Empty(t, acls["subnet-other"])

	rowInsert := opIndexes(ops, isInsert("Load_Balancer"))
	attach := opIndexes(ops, isACLMutation(ovsdb.MutateOperationInsert))
	require.Len(t, rowInsert, 2)
	require.Len(t, attach, 3, "two subnet switches and the external switch")
	assert.Less(t, slices.Max(attach), slices.Min(rowInsert), "every switch holds the filters before a row exists")

	// The public VIP goes: the rows go first, then the drops.
	ops = nil
	in := publicIntent(2, nlbListener("tcp", 80, false, "10.0.1.5"))
	in.Mappings[0].PublicVIP = ""
	applyFilter(t, cli, in)
	rowDelete := opIndexes(ops, isDelete("Load_Balancer"))
	detach := opIndexes(ops, isACLMutation(ovsdb.MutateOperationDelete))
	require.Len(t, rowDelete, 1)
	require.Len(t, detach, 3)
	assert.Less(t, rowDelete[0], slices.Min(detach))
	assert.Empty(t, ovn.SwitchACLs(t.Context(), t, cli)["ext-shared"])

	st := ovn.ReadNLBState(t.Context(), t, cli)
	assert.NotContains(t, st.Groups, ovn.NLBGatewayGroupName(nlbVPC), "the gateway group goes with its last row")
	assert.Empty(t, st.Routers[topology.VPCRouter(nlbVPC)])
}

// Verifies: ADR-0020:S8
// One VPC's apply leaves the public drops of another VPC on the shared switch.
func TestADR0020S8_OtherVPCApplyKeepsItsExternalDrops(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	const vpcB = "vpc-bbbb"
	_, _, err := cli.EnsureLogicalRouter(ctx, &nbdb.LogicalRouter{Name: topology.VPCRouter(vpcB)})
	require.NoError(t, err)

	applyFilter(t, cli, publicIntent(1, nlbListener("tcp", 80, false, "10.0.1.5")))
	before := filterMatches(ovn.SwitchACLs(ctx, t, cli)["ext-shared"])
	require.Len(t, before, 2)

	b := nlbIntent("nlb-b", 1, networkv1.NLBMapping{SubnetID: "subnet-other", PrivateVIP: "10.1.1.10", PublicVIP: "198.51.100.8",
		Listeners: []networkv1.NLBListener{nlbListener("tcp", 80, false, "10.1.1.5")}})
	b.VpcID = vpcB
	_, err = cli.ApplyNLBIntents(ctx, vpcB, []networkv1.NLBIntent{b})
	require.NoError(t, err)
	after := filterMatches(ovn.SwitchACLs(ctx, t, cli)["ext-shared"])
	assert.Subset(t, after, before)
	assert.Len(t, after, 3)

	_, err = cli.ApplyNLBIntents(ctx, vpcB, nil)
	require.NoError(t, err)
	assert.ElementsMatch(t, before, filterMatches(ovn.SwitchACLs(ctx, t, cli)["ext-shared"]))
	st := ovn.ReadNLBState(ctx, t, cli)
	assert.Equal(t, []string{ovn.NLBGatewayGroupName(nlbVPC)}, st.Routers[topology.VPCRouter(nlbVPC)])
	assert.Empty(t, st.Routers[topology.VPCRouter(vpcB)])
}

// Verifies: ADR-0020:S8
// A public VIP counts as applied only while the router holds its row and the
// external switch holds its drops, and as absent only when both are gone.
func TestADR0020S8_ReadBackNeedsTheRouterGroupAndTheExternalDrops(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	in := publicIntent(5, nlbListener("tcp", 80, false, "10.0.1.5"))
	applyFilter(t, cli, in)

	got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"nlb-1": 5}, got)

	ovn.DetachRouterGroups(ctx, t, cli, topology.VPCRouter(nlbVPC))
	got, err = cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Empty(t, got, "a router without the gateway group does not serve the public VIP")

	applyFilter(t, cli, in)
	ovn.DetachSwitchACLs(ctx, t, cli, "ext-shared")
	got, err = cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Empty(t, got, "an external switch without the drops is not applied")

	applyFilter(t, cli, in)
	deleting := in
	deleting.Deleting = true
	_, err = cli.ApplyNLBIntents(ctx, nlbVPC, nil)
	require.NoError(t, err)
	absent, err := cli.ReadNLBAbsent(ctx, nlbVPC, []networkv1.NLBIntent{deleting})
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"nlb-1": true}, absent)
}

// Verifies: ADR-0020:S8
// A public row with no VPC router fails the apply before it writes anything.
func TestADR0020S8_PublicRowsNeedTheVPCRouter(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	b := nlbIntent("nlb-b", 1, networkv1.NLBMapping{SubnetID: "subnet-other", PrivateVIP: "10.1.1.10", PublicVIP: "198.51.100.8",
		Listeners: []networkv1.NLBListener{nlbListener("tcp", 80, false, "10.1.1.5")}})
	b.VpcID = "vpc-bbbb"
	_, err := cli.ApplyNLBIntents(ctx, "vpc-bbbb", []networkv1.NLBIntent{b})
	require.ErrorContains(t, err, "router vpc-vpc-bbbb")
	assert.Empty(t, ovn.ReadNLBState(ctx, t, cli).Rows)
}

// Verifies: ADR-0020:S8
// Public rows go in only with the shared external switch that holds their
// drops, and their read-back fails while that switch is missing.
func TestADR0020S8_PublicRowsNeedTheExternalSwitch(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	in := publicIntent(1, nlbListener("tcp", 80, false, "10.0.1.5"))
	applied := func() map[string]uint64 {
		got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
		require.NoError(t, err)
		return got
	}

	require.NoError(t, cli.DeleteLogicalSwitch(ctx, "ext-shared"))
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.ErrorContains(t, err, "external switch ext-shared")
	assert.Empty(t, ovn.ReadNLBState(ctx, t, cli).Rows, "no row goes in before the switch exists")
	assert.Empty(t, applied())

	nlbSwitch(t, cli, "ext-shared", "", "")
	nlbExtPort(t, cli)
	applyFilter(t, cli, in)
	assert.Contains(t, ovn.ReadNLBState(ctx, t, cli).Rows, "nlb-nlb-1-tcp-pub")
	assert.Len(t, ovn.SwitchACLs(ctx, t, cli)["ext-shared"], 2, "the drops go in with the row")
	assert.Equal(t, map[string]uint64{"nlb-1": 1}, applied())

	require.NoError(t, cli.DeleteLogicalSwitch(ctx, "ext-shared"))
	assert.Empty(t, applied(), "the read-back fails while the switch is missing")
}
