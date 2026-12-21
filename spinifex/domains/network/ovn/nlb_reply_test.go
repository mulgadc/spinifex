package ovn_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

const (
	replyMatch1 = "ct.est && ct.rpl && !ct.inv && ip4.src == 10.0.1.5 && tcp.src == 80"
	replyAllow1 = `inport == "rtr-subnet-1" && ip4.src == 10.0.1.0/24 && pkt.mark == 0x4e4c0000`
)

// replySetup adds the subnet router ports and an egress drop on subnet-1 only,
// so subnet-2 keeps its default route.
func replySetup(t *testing.T) *ovn.LiveClient {
	t.Helper()
	cli := filterSetup(t)
	ctx := t.Context()
	router := topology.VPCRouter(nlbVPC)
	for sn, network := range map[string]string{"subnet-1": "10.0.1.1/24", "subnet-2": "10.0.2.1/24"} {
		lrp := &nbdb.LogicalRouterPort{Name: topology.SubnetRouterPort(sn), MAC: "0a:00:00:00:00:01", Networks: []string{network}}
		require.NoError(t, cli.CreateLogicalRouterPort(ctx, router, lrp))
	}
	err := policy.NewRouteManager(cli).AddSubnetEgressDrop(ctx, nlbVPC, policy.SubnetEgressDropSpec{
		SubnetID:     "subnet-1",
		Prefix:       netip.MustParsePrefix("0.0.0.0/0"),
		ExcludeCIDRs: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/16")},
	})
	require.NoError(t, err)
	return cli
}

// registered returns a listener whose registered targets are the backends and
// the extra addresses, as the owner writes a draining or unhealthy target.
func registered(l networkv1.NLBListener, extra ...string) networkv1.NLBListener {
	l.Registered = append(l.Registered, l.Backends...)
	for _, ip := range extra {
		l.Registered = append(l.Registered, networkv1.NLBBackend{IP: ip, Port: l.Port})
	}
	return l
}

func replyAllows(t *testing.T, cli *ovn.LiveClient) []nbdb.LogicalRouterPolicy {
	t.Helper()
	all, err := cli.ListLogicalRouterPolicies(t.Context(), topology.VPCRouter(nlbVPC))
	require.NoError(t, err)
	var out []nbdb.LogicalRouterPolicy
	for _, p := range all {
		if p.ExternalIDs[ovn.ExternalIDRole] == ovn.NLBReplyAllowRole {
			out = append(out, p)
		}
	}
	return out
}

// Verifies: ADR-0020:S8
// A target of a public listener in a subnet with no default route gets a reply
// mark on its switch and one allow above the egress drop. A target in a subnet
// with a default route gets neither.
func TestADR0020S8_PrivateSubnetTargetReplyIsMarkedAndAllowedPastTheDrop(t *testing.T) {
	cli := replySetup(t)
	ctx := t.Context()
	in := publicIntent(1, registered(nlbListener("tcp", 80, false, "10.0.1.5", "10.0.2.5")))

	res := applyFilter(t, cli, in)
	assert.Equal(t, 2, res.ReplyRows)

	qos := ovn.SwitchQoS(ctx, t, cli)
	assert.Equal(t, []nbdb.QoS{{
		Direction:   nbdb.QoSDirectionFromLport,
		Priority:    ovn.NLBReplyMarkPriority,
		Match:       replyMatch1,
		Action:      map[string]int{"mark": ovn.NLBReplyMark},
		ExternalIDs: map[string]string{ovn.ExternalIDNLBID: "nlb-1", ovn.ExternalIDVPCID: nlbVPC, ovn.ExternalIDRole: ovn.NLBReplyMarkRole},
	}}, qos["subnet-1"])
	for _, sw := range []string{"subnet-2", "subnet-other", "ext-shared"} {
		assert.Empty(t, qos[sw], sw)
	}

	allows := replyAllows(t, cli)
	require.Len(t, allows, 1)
	assert.Equal(t, replyAllow1, allows[0].Match)
	assert.Equal(t, "allow", allows[0].Action)
	assert.Equal(t, ovn.NLBReplyAllowPriority, allows[0].Priority)
	assert.Equal(t, "subnet-1", allows[0].ExternalIDs[ovn.ExternalIDSubnetID])
	assert.Greater(t, ovn.NLBReplyAllowPriority, policy.SubnetEgressPriorityDrop)
	assert.Less(t, ovn.NLBReplyAllowPriority, policy.SystemInstanceEgressPriority)
	assert.NotEqual(t, 0x8473, ovn.NLBReplyMark)

	applied, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"nlb-1": 1}, applied)

	assert.Equal(t, ovn.NLBApplyResult{}, applyFilter(t, cli, in))
}

// Verifies: ADR-0020:S8
// A draining target keeps its reply mark until the drain ends and the owner
// drops it from the registered targets.
func TestADR0020S8_DrainingTargetKeepsItsReplyMarkUntilTheDrainEnds(t *testing.T) {
	cli := replySetup(t)
	ctx := t.Context()
	draining := publicIntent(1, registered(nlbListener("tcp", 80, false, "10.0.1.5"), "10.0.1.6"))
	applyFilter(t, cli, draining)

	qos := ovn.SwitchQoS(ctx, t, cli)["subnet-1"]
	require.Len(t, qos, 2)
	assert.Equal(t, replyMatch1, qos[0].Match)
	assert.Equal(t, "ct.est && ct.rpl && !ct.inv && ip4.src == 10.0.1.6 && tcp.src == 80", qos[1].Match)

	ended := publicIntent(2, registered(nlbListener("tcp", 80, false, "10.0.1.5")))
	res := applyFilter(t, cli, ended)
	assert.Equal(t, 1, res.ReplyRows)
	qos = ovn.SwitchQoS(ctx, t, cli)["subnet-1"]
	require.Len(t, qos, 1)
	assert.Equal(t, replyMatch1, qos[0].Match)
	assert.Len(t, replyAllows(t, cli), 1)
}

// Verifies: ADR-0020:S8
// An internal NLB gets no reply rows, and the rows of a deleted NLB go with
// its other state.
func TestADR0020S8_ReplyRowsOnlyForPublicListenersAndPrunedOnDelete(t *testing.T) {
	cli := replySetup(t)
	ctx := t.Context()
	internal := nlbIntent("nlb-2", 1, nlbMapping("10.0.1.11", registered(nlbListener("tcp", 80, false, "10.0.1.5"))))
	applyFilter(t, cli, internal)
	assert.Empty(t, ovn.SwitchQoS(ctx, t, cli)["subnet-1"])
	assert.Empty(t, replyAllows(t, cli))

	in := publicIntent(1, registered(nlbListener("tcp", 80, false, "10.0.1.5")))
	applyFilter(t, cli, in, internal)
	assert.Len(t, ovn.SwitchQoS(ctx, t, cli)["subnet-1"], 1)
	require.NoError(t, cli.DeleteLogicalRouterPolicy(ctx, topology.VPCRouter(nlbVPC), ovn.NLBReplyAllowPriority, replyAllow1))
	applied, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Empty(t, applied, "the read-back needs the reply allow")

	applyFilter(t, cli, internal)
	assert.Empty(t, ovn.SwitchQoS(ctx, t, cli)["subnet-1"])
	assert.Empty(t, replyAllows(t, cli))
	in.Deleting = true
	absent, err := cli.ReadNLBAbsent(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.True(t, absent["nlb-1"])
}

// The router port name kept in this package is the name topology gives it.
func TestNLBReplyNames_MatchTopology(t *testing.T) {
	assert.Equal(t, topology.SubnetRouterPort("subnet-1"), ovn.SubnetRouterPortName("subnet-1"))
}
