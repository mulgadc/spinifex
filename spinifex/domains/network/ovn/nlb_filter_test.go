package ovn_test

import (
	"testing"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
)

const (
	filterVIP = "10.0.1.10"
	filterSet = "pl-63a5400a"
	// unlistened80 is the drop of a VIP whose only listener is tcp 80.
	unlistened80 = "ip4.dst == 10.0.1.10 && !(tcp.dst == 80)"
)

func filterSetup(t *testing.T) *ovn.LiveClient {
	t.Helper()
	cli := nlbVPCSetup(t)
	cli.SetNLBSetNames(policy.NLBSetNames())
	return cli
}

func filteredIntent(id string, gen uint64, rules []networkv1.NLBRule, ls ...networkv1.NLBListener) networkv1.NLBIntent {
	in := nlbIntent(id, gen, nlbMapping(filterVIP, ls...))
	in.SecurityGroupIDs = []string{"sg-aaaa"}
	in.InboundRules = rules
	return in
}

func tcpRule(from, to int, cidr, sg, pl string) networkv1.NLBRule {
	return networkv1.NLBRule{Protocol: "tcp", FromPort: from, ToPort: to, CIDR: cidr, SourceSecurityGroupID: sg, PrefixListID: pl}
}

func filterMatches(acls []nbdb.ACL) []string {
	var out []string
	for _, a := range acls {
		out = append(out, a.Match)
	}
	return out
}

func applyFilter(t *testing.T, cli *ovn.LiveClient, in ...networkv1.NLBIntent) ovn.NLBApplyResult {
	t.Helper()
	res, err := cli.ApplyNLBIntents(t.Context(), nlbVPC, in)
	require.NoError(t, err)
	return res
}

// Verifies: ADR-0020:S7
// A VIP and port that a group rule serves gets one drop with its sources as the negated term.
func TestADR0020S7_VIPDropAdmitsOnlyGroupSources(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	require.NoError(t, cli.CreatePortGroup(ctx, "sg_bbbb", nil))
	rules := []networkv1.NLBRule{
		tcpRule(80, 80, "10.9.0.0/16", "", ""),
		tcpRule(80, 80, "", "sg-bbbb", ""),
		tcpRule(9999, 9999, "10.8.0.0/16", "", ""),
	}
	applyFilter(t, cli, filteredIntent("nlb-1", 1, rules, nlbListener("tcp", 80, false, "10.0.1.5")))

	want := "ip4.dst == 10.0.1.10 && tcp.dst == 80 && !(ip4.src == $sg_bbbb_ip4 || ip4.src == 10.9.0.0/16)"
	acls := ovn.SwitchACLs(ctx, t, cli)
	for _, sw := range []string{"subnet-1", "subnet-2"} {
		assert.Equal(t, []string{unlistened80, want}, filterMatches(acls[sw]), sw)
		for _, a := range acls[sw] {
			assert.Equal(t, ovn.NLBVIPFilterPriority, a.Priority)
			assert.Equal(t, nbdb.ACLDirectionFromLport, a.Direction)
			assert.Equal(t, nbdb.ACLActionDrop, a.Action)
			assert.Equal(t, map[string]string{
				ovn.ExternalIDNLBID: "nlb-1", ovn.ExternalIDVPCID: nlbVPC, ovn.ExternalIDRole: ovn.NLBVIPFilterRole,
			}, a.ExternalIDs)
		}
	}
	assert.Empty(t, acls["subnet-other"])
	assert.Empty(t, acls["ext-shared"])
}

// Verifies: ADR-0020:S7
// A rule that admits every address on the listener port needs no drop for that port.
func TestADR0020S7_OpenRuleOnPortWritesNoDrop(t *testing.T) {
	cases := map[string][]networkv1.NLBRule{
		"any address on the port": {tcpRule(80, 80, "0.0.0.0/0", "", ""), tcpRule(80, 80, "10.9.0.0/16", "", "")},
		"any address in a range":  {tcpRule(70, 90, "0.0.0.0/0", "", "")},
		"any protocol":            {{Protocol: "-1", CIDR: "0.0.0.0/0"}},
		"every port":              {tcpRule(0, 0, "0.0.0.0/0", "", "")},
	}
	for name, rules := range cases {
		t.Run(name, func(t *testing.T) {
			cli := filterSetup(t)
			applyFilter(t, cli, filteredIntent("nlb-1", 1, rules, nlbListener("tcp", 80, false, "10.0.1.5")))
			acls := ovn.SwitchACLs(t.Context(), t, cli)
			assert.Equal(t, []string{unlistened80}, filterMatches(acls["subnet-1"]))
			assert.Empty(t, acls["subnet-other"])
		})
	}
	t.Run("an open rule of another protocol does not count", func(t *testing.T) {
		cli := filterSetup(t)
		applyFilter(t, cli, filteredIntent("nlb-1", 1,
			[]networkv1.NLBRule{{Protocol: "udp", FromPort: 80, ToPort: 80, CIDR: "0.0.0.0/0"}}, nlbListener("tcp", 80, false, "10.0.1.5")))
		assert.Equal(t, []string{unlistened80, "ip4.dst == 10.0.1.10 && tcp.dst == 80"}, filterMatches(ovn.SwitchACLs(t.Context(), t, cli)["subnet-1"]))
	})
}

// Verifies: ADR-0020:S7
// A load balancer with no security group gets only the drop of its unlistened ports.
func TestADR0020S7_NLBWithoutGroupsHasOnlyTheUnlistenedDrop(t *testing.T) {
	cli := filterSetup(t)
	in := filteredIntent("nlb-1", 1, []networkv1.NLBRule{tcpRule(80, 80, "10.9.0.0/16", "", "")}, nlbListener("tcp", 80, false, "10.0.1.5"))
	in.SecurityGroupIDs = []string{}
	applyFilter(t, cli, in)
	acls := ovn.SwitchACLs(t.Context(), t, cli)
	for _, sw := range []string{"subnet-1", "subnet-2"} {
		assert.Equal(t, []string{unlistened80}, filterMatches(acls[sw]), sw)
	}
	assert.Empty(t, acls["subnet-other"])
}

// Verifies: ADR-0020:S7
// A source group or prefix list with no set in OVN is left out, so it admits nobody.
func TestADR0020S7_MissingSourceGroupSetIsLeftOutOfTheMatch(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	rules := []networkv1.NLBRule{
		tcpRule(80, 80, "10.9.0.0/16", "", ""),
		tcpRule(80, 80, "", "sg-bbbb", ""),
		tcpRule(80, 80, "", "", filterSet),
	}
	in := filteredIntent("nlb-1", 1, rules, nlbListener("tcp", 80, false, "10.0.1.5"))
	applyFilter(t, cli, in)
	assert.Equal(t, []string{unlistened80, "ip4.dst == 10.0.1.10 && tcp.dst == 80 && !(ip4.src == 10.9.0.0/16)"},
		filterMatches(ovn.SwitchACLs(ctx, t, cli)["subnet-1"]))

	only := filteredIntent("nlb-1", 2, rules[1:], nlbListener("tcp", 80, false, "10.0.1.5"))
	applyFilter(t, cli, only)
	got := filterMatches(ovn.SwitchACLs(ctx, t, cli)["subnet-1"])
	assert.Equal(t, []string{unlistened80, "ip4.dst == 10.0.1.10 && tcp.dst == 80"}, got, "no source is named, so everything is dropped")

	require.NoError(t, cli.CreatePortGroup(ctx, "sg_bbbb", nil))
	_, err := cli.EnsureAddressSet(ctx, "spx_pl_63a5400a", nil)
	require.NoError(t, err)
	applyFilter(t, cli, only)
	assert.Equal(t, []string{unlistened80, "ip4.dst == 10.0.1.10 && tcp.dst == 80 && !(ip4.src == $sg_bbbb_ip4 || ip4.src == $spx_pl_63a5400a)"},
		filterMatches(ovn.SwitchACLs(ctx, t, cli)["subnet-1"]), "the sets exist now, so the next apply names them")
}

// Verifies: ADR-0020:S7
// A source that has no set naming function admits nobody, and a bad CIDR never reaches a match.
func TestADR0020S7_UnnamedSourcesNeverReachAMatch(t *testing.T) {
	cli := nlbVPCSetup(t)
	rules := []networkv1.NLBRule{
		tcpRule(80, 80, "", "sg-bbbb", ""),
		tcpRule(80, 80, "not-a-cidr", "", ""),
		tcpRule(80, 80, "2001:db8::/32", "", ""),
		tcpRule(80, 80, "", "", "pl-zz"),
	}
	require.NoError(t, cli.CreatePortGroup(t.Context(), "sg_bbbb", nil))
	applyFilter(t, cli, filteredIntent("nlb-1", 1, rules, nlbListener("tcp", 80, false, "10.0.1.5")))
	assert.Equal(t, []string{unlistened80, "ip4.dst == 10.0.1.10 && tcp.dst == 80"}, filterMatches(ovn.SwitchACLs(t.Context(), t, cli)["subnet-1"]))
}

func opIndexes(ops []ovsdb.Operation, match func(ovsdb.Operation) bool) []int {
	var out []int
	for i, op := range ops {
		if match(op) {
			out = append(out, i)
		}
	}
	return out
}

func isInsert(table string) func(ovsdb.Operation) bool {
	return func(op ovsdb.Operation) bool { return op.Op == ovsdb.OperationInsert && op.Table == table }
}

func isDelete(table string) func(ovsdb.Operation) bool {
	return func(op ovsdb.Operation) bool { return op.Op == ovsdb.OperationDelete && op.Table == table }
}

func isACLMutation(mutator ovsdb.Mutator) func(ovsdb.Operation) bool {
	return func(op ovsdb.Operation) bool {
		return op.Op == ovsdb.OperationMutate && op.Table == "Logical_Switch" &&
			len(op.Mutations) == 1 && op.Mutations[0].Column == "acls" && op.Mutations[0].Mutator == mutator
	}
}

// Verifies: ADR-0020:S7
// The filter is in the transaction before the row that serves the VIP, and leaves after the row stops.
func TestADR0020S7_VIPFilterIsWrittenBeforeTheVIPRow(t *testing.T) {
	cli := filterSetup(t)
	var ops []ovsdb.Operation
	ovn.SetNLBOpsHook(t, func(o []ovsdb.Operation) { ops = o })
	rules := []networkv1.NLBRule{tcpRule(80, 80, "10.9.0.0/16", "", "")}

	applyFilter(t, cli, filteredIntent("nlb-1", 1, rules, nlbListener("tcp", 80, false, "10.0.1.5")))
	rowInsert := opIndexes(ops, isInsert("Load_Balancer"))
	aclInsert := opIndexes(ops, isInsert("ACL"))
	attach := opIndexes(ops, isACLMutation(ovsdb.MutateOperationInsert))
	require.Len(t, rowInsert, 1)
	require.Len(t, aclInsert, 4, "the port drop and the unlistened drop on two switches")
	require.Len(t, attach, 2, "one attach for each switch")
	assert.Less(t, aclInsert[1], attach[0], "the ACLs of a switch are created before they are attached")
	assert.Less(t, aclInsert[3], attach[1])
	assert.Less(t, attach[1], rowInsert[0], "every switch holds the filters before the VIP row exists")

	// The VIP stops being served: the row goes, then the filter.
	ops = nil
	applyFilter(t, cli, filteredIntent("nlb-1", 2, rules))
	rowDelete := opIndexes(ops, isDelete("Load_Balancer"))
	detach := opIndexes(ops, isACLMutation(ovsdb.MutateOperationDelete))
	require.Len(t, rowDelete, 1)
	require.NotEmpty(t, detach)
	assert.Less(t, rowDelete[0], detach[0], "the filter stays until the row that serves the VIP is gone")
	assert.Equal(t, []string{"ip4.dst == 10.0.1.10"}, filterMatches(ovn.SwitchACLs(t.Context(), t, cli)["subnet-1"]), "a VIP with no listener drops everything")
}

// Verifies: ADR-0020:S7
// Rule changes rewrite the ACL, removing the groups removes it, and a second apply writes nothing.
func TestADR0020S7_FilterFollowsRuleChangesAndGroupRemoval(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	l := nlbListener("tcp", 80, false, "10.0.1.5")
	both := []networkv1.NLBRule{tcpRule(80, 80, "10.9.0.0/16", "", ""), tcpRule(80, 80, "10.7.0.0/16", "", "")}

	res := applyFilter(t, cli, filteredIntent("nlb-1", 1, both, l))
	assert.Equal(t, 4, res.ACLs)
	assert.Equal(t, ovn.NLBApplyResult{}, applyFilter(t, cli, filteredIntent("nlb-1", 1, both, l)), "a second apply writes nothing")

	applyFilter(t, cli, filteredIntent("nlb-1", 2, both[:1], l))
	assert.Equal(t, []string{unlistened80, "ip4.dst == 10.0.1.10 && tcp.dst == 80 && !(ip4.src == 10.9.0.0/16)"}, filterMatches(ovn.SwitchACLs(ctx, t, cli)["subnet-2"]))

	applyFilter(t, cli, filteredIntent("nlb-1", 3, nil, l))
	assert.Equal(t, []string{unlistened80, "ip4.dst == 10.0.1.10 && tcp.dst == 80"}, filterMatches(ovn.SwitchACLs(ctx, t, cli)["subnet-2"]))

	open := filteredIntent("nlb-1", 4, []networkv1.NLBRule{tcpRule(80, 80, "0.0.0.0/0", "", "")}, l)
	applyFilter(t, cli, open)
	assert.Equal(t, []string{unlistened80}, filterMatches(ovn.SwitchACLs(ctx, t, cli)["subnet-2"]), "an open rule removes the port drop")

	applyFilter(t, cli, filteredIntent("nlb-1", 5, both, l))
	require.Len(t, ovn.SwitchACLs(ctx, t, cli)["subnet-2"], 2)
	noGroups := filteredIntent("nlb-1", 6, both, l)
	noGroups.SecurityGroupIDs = []string{}
	applyFilter(t, cli, noGroups)
	assert.Equal(t, []string{unlistened80}, filterMatches(ovn.SwitchACLs(ctx, t, cli)["subnet-1"]), "removing every group removes the port filter")
}

// Verifies: ADR-0020:S7
// The filters of a pruned load balancer go, and an ACL that is not ours stays.
func TestADR0020S7_PrunedLoadBalancerLosesItsFilterAndForeignACLsStay(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	foreign := nbdb.ACL{Direction: "to-lport", Priority: 1000, Match: "ip4.dst == 10.0.1.10 && tcp.dst == 80", Action: "allow", ExternalIDs: map[string]string{}}
	ovn.AddSwitchACL(ctx, t, cli, "subnet-1", foreign)
	rules := []networkv1.NLBRule{tcpRule(80, 80, "10.9.0.0/16", "", "")}
	applyFilter(t, cli, filteredIntent("nlb-1", 1, rules, nlbListener("tcp", 80, false, "10.0.1.5")))
	require.Len(t, ovn.SwitchACLs(ctx, t, cli)["subnet-1"], 3)

	applyFilter(t, cli)
	left := ovn.SwitchACLs(ctx, t, cli)["subnet-1"]
	require.Len(t, left, 1)
	assert.Equal(t, "allow", left[0].Action)
	assert.Empty(t, ovn.SwitchACLs(ctx, t, cli)["subnet-2"])
}

// Verifies: ADR-0020:S7
// A subnet added later gets the filters, and the filters survive a topology re-apply.
func TestADR0020S7_NewSubnetGetsTheFiltersAndReapplyKeepsThem(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	in := filteredIntent("nlb-1", 1, []networkv1.NLBRule{tcpRule(80, 80, "10.9.0.0/16", "", "")}, nlbListener("tcp", 80, false, "10.0.1.5"))
	applyFilter(t, cli, in)

	nlbSwitch(t, cli, "subnet-3", nlbVPC, "subnet-3")
	assert.Equal(t, 2, applyFilter(t, cli, in).ACLs)
	assert.Len(t, ovn.SwitchACLs(ctx, t, cli)["subnet-3"], 2)

	_, _, err := cli.EnsureLogicalSwitch(ctx, &nbdb.LogicalSwitch{Name: "subnet-1", ExternalIDs: map[string]string{ovn.ExternalIDVPCID: nlbVPC, ovn.ExternalIDSubnetID: "subnet-1"}})
	require.NoError(t, err)
	assert.Len(t, ovn.SwitchACLs(ctx, t, cli)["subnet-1"], 2)
	assert.Equal(t, ovn.NLBApplyResult{}, applyFilter(t, cli, in))
}

// Verifies: ADR-0020:S7
// An intent counts as applied only while every VPC switch holds exactly its filters.
func TestADR0020S7_ReadBackNeedsTheVIPFilters(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	in := filteredIntent("nlb-1", 4, []networkv1.NLBRule{tcpRule(80, 80, "10.9.0.0/16", "", "")}, nlbListener("tcp", 80, false, "10.0.1.5"))
	applyFilter(t, cli, in)

	got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"nlb-1": 4}, got)

	nlbSwitch(t, cli, "subnet-3", nlbVPC, "subnet-3")
	got, err = cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Empty(t, got, "a switch without the filter is not applied")

	applyFilter(t, cli, in)
	changed := in
	changed.InboundRules = nil
	got, err = cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{changed})
	require.NoError(t, err)
	assert.Empty(t, got, "filters that differ from the intent are not applied")
}

// Verifies: ADR-0020:S7
// A VIP and port with no backend gets a drop for every source, with or without a security group.
func TestADR0020S7_ListenerWithoutBackendsDropsEveryClient(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	in := nlbIntent("nlb-1", 1, nlbMapping(filterVIP, nlbListener("tcp", 80, false), nlbListener("udp", 53, false), nlbListener("tcp", 81, false, "10.0.1.5")))
	applyFilter(t, cli, in)
	want := []string{
		"ip4.dst == 10.0.1.10 && !(tcp.dst == 80 || tcp.dst == 81 || udp.dst == 53)",
		"ip4.dst == 10.0.1.10 && tcp.dst == 80", "ip4.dst == 10.0.1.10 && udp.dst == 53",
	}
	acls := ovn.SwitchACLs(ctx, t, cli)
	for _, sw := range []string{"subnet-1", "subnet-2"} {
		assert.ElementsMatch(t, want, filterMatches(acls[sw]), sw)
		for _, a := range acls[sw] {
			assert.Equal(t, ovn.NLBVIPFilterPriority, a.Priority)
			assert.Equal(t, nbdb.ACLDirectionFromLport, a.Direction)
			assert.Equal(t, nbdb.ACLActionDrop, a.Action)
		}
	}
	assert.Empty(t, acls["subnet-other"])

	got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"nlb-1": 1}, got)

	served := nlbIntent("nlb-1", 2, nlbMapping(filterVIP, nlbListener("tcp", 80, false, "10.0.1.5"), nlbListener("udp", 53, false), nlbListener("tcp", 81, false, "10.0.1.5")))
	got, err = cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{served})
	require.NoError(t, err)
	assert.Empty(t, got, "a drop left for a port that now has a backend is not applied")
	applyFilter(t, cli, served)
	assert.Equal(t, []string{"ip4.dst == 10.0.1.10 && !(tcp.dst == 80 || tcp.dst == 81 || udp.dst == 53)", "ip4.dst == 10.0.1.10 && udp.dst == 53"},
		filterMatches(ovn.SwitchACLs(ctx, t, cli)["subnet-1"]))

	open := filteredIntent("nlb-1", 3, []networkv1.NLBRule{tcpRule(80, 80, "0.0.0.0/0", "", "")}, nlbListener("tcp", 80, false))
	applyFilter(t, cli, open)
	assert.Equal(t, []string{unlistened80, "ip4.dst == 10.0.1.10 && tcp.dst == 80"}, filterMatches(ovn.SwitchACLs(ctx, t, cli)["subnet-1"]), "an open rule does not lift the drop")
}

// Verifies: ADR-0020:S7
// Each mapped VIP gets one drop for every port and protocol that no listener takes.
func TestADR0020S7_UnlistenedPortsOfAVIPAreDropped(t *testing.T) {
	cli := filterSetup(t)
	ctx := t.Context()
	in := nlbIntent("nlb-1", 1,
		nlbMappingIn("subnet-1", "10.0.1.10", nlbListener("udp", 53, false, "10.0.1.6"), nlbListener("tcp", 80, false, "10.0.1.5")),
		nlbMappingIn("subnet-2", "10.0.2.10"))
	applyFilter(t, cli, in)
	want := []string{"ip4.dst == 10.0.1.10 && !(tcp.dst == 80 || udp.dst == 53)", "ip4.dst == 10.0.2.10"}
	acls := ovn.SwitchACLs(ctx, t, cli)
	for _, sw := range []string{"subnet-1", "subnet-2"} {
		assert.Equal(t, want, filterMatches(acls[sw]), sw)
	}
	assert.Empty(t, acls["subnet-other"])

	got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"nlb-1": 1}, got)

	more := in
	more.Generation = 2
	more.Mappings = []networkv1.NLBMapping{in.Mappings[0], nlbMappingIn("subnet-2", "10.0.2.10", nlbListener("tcp", 443, false, "10.0.2.5"))}
	got, err = cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{more})
	require.NoError(t, err)
	assert.Empty(t, got, "a drop that still covers a new listener port is not applied")
	applyFilter(t, cli, more)
	assert.Equal(t, []string{"ip4.dst == 10.0.1.10 && !(tcp.dst == 80 || udp.dst == 53)", "ip4.dst == 10.0.2.10 && !(tcp.dst == 443)"},
		filterMatches(ovn.SwitchACLs(ctx, t, cli)["subnet-1"]))
}
