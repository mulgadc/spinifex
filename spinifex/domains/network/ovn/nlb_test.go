package ovn_test

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

const nlbVPC = "vpc-aaaa"

func nlbSwitch(t *testing.T, cli *ovn.LiveClient, name, vpc, subnet string) {
	t.Helper()
	ids := map[string]string{}
	if vpc != "" {
		ids[ovn.ExternalIDVPCID] = vpc
	}
	if subnet != "" {
		ids["spinifex:subnet_id"] = subnet
	}
	_, _, err := cli.EnsureLogicalSwitch(t.Context(), &nbdb.LogicalSwitch{Name: name, ExternalIDs: ids})
	require.NoError(t, err)
}

func nlbListener(proto string, port int, sticky bool, backends ...string) networkv1.NLBListener {
	l := networkv1.NLBListener{Protocol: proto, Port: port, TargetGroupID: "tg-1"}
	l.Stickiness = networkv1.NLBStickiness{Enabled: sticky, Type: "source_ip"}
	for _, b := range backends {
		l.Backends = append(l.Backends, networkv1.NLBBackend{IP: b, Port: port})
	}
	return l
}

func nlbIntent(id string, gen uint64, mappings ...networkv1.NLBMapping) networkv1.NLBIntent {
	return networkv1.NLBIntent{
		FormatVersion: networkv1.NLBIntentFormatVersion, AccountID: "111122223333", VpcID: nlbVPC,
		LoadBalancerID: id, Generation: gen, Mappings: mappings,
	}
}

func nlbMapping(vip string, ls ...networkv1.NLBListener) networkv1.NLBMapping {
	return networkv1.NLBMapping{SubnetID: "subnet-1", PrivateVIP: vip, Listeners: ls}
}

// nlbRouterPort adds the router-type port that topology gives a subnet switch.
func nlbRouterPort(t *testing.T, cli *ovn.LiveClient, switchName, subnetID string) {
	t.Helper()
	lsp := &nbdb.LogicalSwitchPort{
		Name: topology.SubnetSwitchRouterPort(subnetID), Type: "router", Addresses: []string{"router"},
		Options:     map[string]string{"router-port": "rtr-" + subnetID},
		ExternalIDs: map[string]string{ovn.ExternalIDSubnetID: subnetID},
	}
	require.NoError(t, cli.CreateLogicalSwitchPort(t.Context(), switchName, lsp))
}

// nlbExtPort adds a router-type port on the shared external switch.
func nlbExtPort(t *testing.T, cli *ovn.LiveClient) {
	t.Helper()
	lsp := &nbdb.LogicalSwitchPort{Name: "ext-rtr-port", Type: "router", Addresses: []string{"router"}, Options: map[string]string{"router-port": "ext-rtr"}}
	require.NoError(t, cli.CreateLogicalSwitchPort(t.Context(), "ext-shared", lsp))
}

func nlbMappingIn(subnet, vip string, ls ...networkv1.NLBListener) networkv1.NLBMapping {
	return networkv1.NLBMapping{SubnetID: subnet, PrivateVIP: vip, Listeners: ls}
}

// nlbVPCSetup makes two subnet switches of the VPC, a switch of another VPC,
// the shared external switch and a router.
func nlbVPCSetup(t *testing.T) *ovn.LiveClient {
	cli, ctx := liveClient(t)
	nlbSwitch(t, cli, "subnet-1", nlbVPC, "subnet-1")
	nlbSwitch(t, cli, "subnet-2", nlbVPC, "subnet-2")
	nlbSwitch(t, cli, "subnet-other", "vpc-bbbb", "subnet-other")
	nlbSwitch(t, cli, "ext-shared", "", "")
	for _, sn := range []string{"subnet-1", "subnet-2", "subnet-other"} {
		nlbRouterPort(t, cli, sn, sn)
	}
	nlbExtPort(t, cli)
	_, _, err := cli.EnsureLogicalRouter(ctx, &nbdb.LogicalRouter{Name: "vpc-" + nlbVPC})
	require.NoError(t, err)
	return cli
}

// Verifies: ADR-0020:S7
// The rows join one group on every subnet switch, never on the router.
func TestADR0020S7_InternalRowsJoinTheVPCGroupOnEverySwitchAndNotTheRouter(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	in := nlbIntent("nlb-1", 3, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5", "10.0.2.5")))

	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, ovn.NLBApplyResult{Created: 1, Switches: 2, ARPPorts: 1, ACLs: 2}, res)

	st := ovn.ReadNLBState(ctx, t, cli)
	g := ovn.NLBGroupName(nlbVPC)
	assert.Equal(t, []string{"nlb-nlb-1-tcp"}, st.Groups[g].LoadBalancer)
	assert.Equal(t, []string{g}, st.Switches["subnet-1"])
	assert.Equal(t, []string{g}, st.Switches["subnet-2"])
	assert.Empty(t, st.Switches["subnet-other"])
	assert.Empty(t, st.Switches["ext-shared"])
	assert.Empty(t, st.Routers["vpc-"+nlbVPC])

	row := st.Rows["nlb-nlb-1-tcp"]
	assert.Equal(t, map[string]string{"10.0.1.10:80": "10.0.1.5:80,10.0.2.5:80"}, row.Vips)
	assert.Equal(t, map[string]string{
		ovn.ExternalIDNLBID: "nlb-1", ovn.ExternalIDNLBAccount: "111122223333",
		ovn.ExternalIDVPCID: nlbVPC, ovn.ExternalIDNLBGeneration: "3",
	}, row.ExternalIDs)
	assert.Empty(t, row.SelectionFields)
	assert.Empty(t, row.Options)
	assert.Empty(t, row.HealthCheck)
	assert.Empty(t, row.IPPortMappings)
}

// Verifies: ADR-0020:S7
// A TCP_UDP listener gives a TCP row and a UDP row.
func TestADR0020S7_TCPUDPListenerWritesBothRows(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	in := nlbIntent("nlb-1", 1, nlbMapping("10.0.1.10",
		nlbListener("tcp", 53, false, "10.0.1.5"), nlbListener("udp", 53, false, "10.0.1.5")))

	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)

	st := ovn.ReadNLBState(ctx, t, cli)
	tcp, udp := st.Rows["nlb-nlb-1-tcp"], st.Rows["nlb-nlb-1-udp"]
	require.NotNil(t, tcp.Protocol)
	require.NotNil(t, udp.Protocol)
	assert.Equal(t, "tcp", *tcp.Protocol)
	assert.Equal(t, "udp", *udp.Protocol)
	assert.Equal(t, tcp.Vips, udp.Vips)
	assert.Equal(t, []string{"nlb-nlb-1-tcp", "nlb-nlb-1-udp"}, st.Groups[ovn.NLBGroupName(nlbVPC)].LoadBalancer)
}

// Verifies: ADR-0020:S7
// A switch added later joins the group at the next apply.
func TestADR0020S7_NewSubnetJoinsTheVPCGroup(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	intents := []networkv1.NLBIntent{nlbIntent("nlb-1", 1, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")))}
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)

	nlbSwitch(t, cli, "subnet-3", nlbVPC, "subnet-3")
	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)
	assert.Equal(t, ovn.NLBApplyResult{Switches: 1, ACLs: 1}, res)
	assert.Equal(t, []string{ovn.NLBGroupName(nlbVPC)}, ovn.ReadNLBState(ctx, t, cli).Switches["subnet-3"])
}

// Verifies: ADR-0020:S7
// Only an enabled source IP stickiness selects the sticky row.
func TestADR0020S7_SourceIPStickinessSetsSelectionFields(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	plain := nlbListener("tcp", 80, false, "10.0.1.5")
	sticky := nlbListener("tcp", 81, true, "10.0.1.6")
	udpSticky := nlbListener("udp", 82, true, "10.0.1.7")

	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{nlbIntent("nlb-1", 1, nlbMapping("10.0.1.10", plain, sticky, udpSticky))})
	require.NoError(t, err)

	st := ovn.ReadNLBState(ctx, t, cli)
	assert.Equal(t, map[string]string{"10.0.1.10:80": "10.0.1.5:80"}, st.Rows["nlb-nlb-1-tcp"].Vips)
	assert.Empty(t, st.Rows["nlb-nlb-1-tcp"].SelectionFields, "a default group with stickiness off stays in the plain row")
	assert.Equal(t, map[string]string{"10.0.1.10:81": "10.0.1.6:81"}, st.Rows["nlb-nlb-1-tcp-sticky"].Vips)
	assert.Equal(t, []string{"ip_src"}, st.Rows["nlb-nlb-1-tcp-sticky"].SelectionFields)
	assert.Equal(t, []string{"ip_src"}, st.Rows["nlb-nlb-1-udp-sticky"].SelectionFields)
	assert.NotContains(t, st.Rows, "nlb-nlb-1-udp", "a row without any VIP is not written")
}

// Verifies: ADR-0020:S10
// A foreign row of an NLB row name stops the whole apply.
func TestADR0020S10_WriterChangesOnlyOwnedRows(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	ovn.InsertLoadBalancer(ctx, t, cli, nbdb.LoadBalancer{Name: "nlb-nlb-1-tcp", Vips: map[string]string{"1.1.1.1:1": "2.2.2.2:2"}})
	ovn.InsertLoadBalancer(ctx, t, cli, nbdb.LoadBalancer{Name: "unrelated", Vips: map[string]string{"3.3.3.3:3": "4.4.4.4:4"}})
	before := ovn.ReadNLBState(ctx, t, cli)

	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{
		nlbIntent("nlb-1", 1, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5"))),
		nlbIntent("nlb-2", 1, nlbMapping("10.0.1.11", nlbListener("tcp", 80, false, "10.0.1.6"))),
	})
	require.Error(t, err)
	assert.Equal(t, before, ovn.ReadNLBState(ctx, t, cli), "nothing is written for the VPC")

	// A row of the same name owned by another NLB is also refused.
	cli2 := nlbVPCSetup(t)
	_, err = cli2.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{nlbIntent("nlb-1", 1, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")))})
	require.NoError(t, err)
	st := ovn.ReadNLBState(ctx, t, cli2)
	row := st.Rows["nlb-nlb-1-tcp"]
	row.ExternalIDs[ovn.ExternalIDNLBID] = "nlb-other"
	ovn.ReplaceLoadBalancer(ctx, t, cli2, row)
	_, err = cli2.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{nlbIntent("nlb-1", 2, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")))})
	require.Error(t, err)
}

// Verifies: ADR-0020:S10
// Rows with no intent are deleted and leave the group.
func TestADR0020S10_PruneRemovesRowsWithNoLiveOwner(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	other := nlbIntent("nlb-9", 1, nlbMapping("10.0.9.10", nlbListener("tcp", 80, false, "10.0.9.5")))
	other.VpcID = "vpc-bbbb"
	_, err := cli.ApplyNLBIntents(ctx, "vpc-bbbb", []networkv1.NLBIntent{other})
	require.NoError(t, err)

	one := nlbIntent("nlb-1", 1, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")))
	two := nlbIntent("nlb-2", 1, nlbMapping("10.0.1.11", nlbListener("tcp", 80, false, "10.0.1.6"), nlbListener("udp", 80, false, "10.0.1.6")))
	_, err = cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{one, two})
	require.NoError(t, err)

	// A UDP listener removed and a whole NLB removed.
	two.Mappings[0].Listeners = two.Mappings[0].Listeners[:1]
	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{two})
	require.NoError(t, err)
	assert.Equal(t, 2, res.Pruned)
	st := ovn.ReadNLBState(ctx, t, cli)
	assert.Equal(t, []string{"nlb-nlb-2-tcp"}, st.Groups[ovn.NLBGroupName(nlbVPC)].LoadBalancer)
	assert.NotContains(t, st.Rows, "nlb-nlb-1-tcp")
	assert.NotContains(t, st.Rows, "nlb-nlb-2-udp")
	assert.Contains(t, st.Rows, "nlb-nlb-9-tcp", "another VPC is not touched")
	assert.Equal(t, []string{"nlb-nlb-9-tcp"}, st.Groups[ovn.NLBGroupName("vpc-bbbb")].LoadBalancer)

	// The last NLB goes: the group is detached and deleted.
	_, err = cli.ApplyNLBIntents(ctx, nlbVPC, nil)
	require.NoError(t, err)
	st = ovn.ReadNLBState(ctx, t, cli)
	assert.NotContains(t, st.Groups, ovn.NLBGroupName(nlbVPC))
	assert.NotContains(t, st.Rows, "nlb-nlb-2-tcp")
	assert.Empty(t, st.Switches["subnet-1"])
	assert.Empty(t, st.Switches["subnet-2"])
	assert.Contains(t, st.Groups, ovn.NLBGroupName("vpc-bbbb"))
}

func TestApplyNLBIntents_SecondApplyChangesNothing(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	intents := []networkv1.NLBIntent{nlbIntent("nlb-1", 1, nlbMapping("10.0.1.10",
		nlbListener("tcp", 80, false, "10.0.1.5"), nlbListener("tcp", 81, true, "10.0.1.6"), nlbListener("udp", 53, false, "10.0.1.7")))}
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)
	before := ovn.ReadNLBState(ctx, t, cli)

	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)
	assert.Equal(t, ovn.NLBApplyResult{}, res)
	assert.Equal(t, before, ovn.ReadNLBState(ctx, t, cli))

	intents[0].Generation = 2
	intents[0].Mappings[0].Listeners[0].Backends = append(intents[0].Mappings[0].Listeners[0].Backends, networkv1.NLBBackend{IP: "10.0.1.4", Port: 80})
	res, err = cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)
	assert.Equal(t, ovn.NLBApplyResult{Updated: 3}, res)
	st := ovn.ReadNLBState(ctx, t, cli)
	assert.Equal(t, "10.0.1.4:80,10.0.1.5:80", st.Rows["nlb-nlb-1-tcp"].Vips["10.0.1.10:80"])
	assert.Equal(t, "2", st.Rows["nlb-nlb-1-udp"].ExternalIDs[ovn.ExternalIDNLBGeneration])
}

func TestApplyNLBIntents_CrossZoneMappingsShareOneRow(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	in := nlbIntent("nlb-1", 1,
		nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")),
		nlbMapping("10.0.2.10", nlbListener("tcp", 80, false, "10.0.2.6", "10.0.2.5")))
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"10.0.1.10:80": "10.0.1.5:80",
		"10.0.2.10:80": "10.0.2.5:80,10.0.2.6:80",
	}, ovn.ReadNLBState(ctx, t, cli).Rows["nlb-nlb-1-tcp"].Vips)
}

func TestApplyNLBIntents_OmitsListenersWithoutBackendsAndMappingsWithoutVIP(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	in := nlbIntent("nlb-1", 1,
		nlbMapping("10.0.1.10", nlbListener("tcp", 80, false), nlbListener("tcp", 81, false, "10.0.1.5")),
		nlbMapping("", nlbListener("tcp", 82, false, "10.0.1.6")))
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"10.0.1.10:81": "10.0.1.5:81"}, ovn.ReadNLBState(ctx, t, cli).Rows["nlb-nlb-1-tcp"].Vips)

	// An NLB with nothing to serve writes no row and no group.
	empty := nlbIntent("nlb-2", 1, nlbMapping("", nlbListener("tcp", 80, false, "10.0.1.5")))
	cli2 := nlbVPCSetup(t)
	res, err := cli2.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{empty})
	require.NoError(t, err)
	assert.Equal(t, ovn.NLBApplyResult{}, res)
}

func TestApplyNLBIntents_RejectsAnIntentOfAnotherVPC(t *testing.T) {
	cli := nlbVPCSetup(t)
	in := nlbIntent("nlb-1", 1)
	in.VpcID = "vpc-bbbb"
	_, err := cli.ApplyNLBIntents(t.Context(), nlbVPC, []networkv1.NLBIntent{in})
	require.Error(t, err)
}

// The topology manager runs again at each reconcile. The group on a subnet
// switch must survive it.
func TestApplyNLBIntents_GroupSurvivesTopologyReapply(t *testing.T) {
	cli, ctx := liveClient(t)
	mgr := topology.NewLiveManager(cli)
	spec := topology.SubnetSpec{SubnetID: "subnet-1", VPCID: nlbVPC, CIDR: netipPrefix("10.0.1.0/24")}
	require.NoError(t, mgr.EnsureVPC(ctx, topology.VPCSpec{VPCID: nlbVPC, CIDR: netipPrefix("10.0.0.0/16")}))
	require.NoError(t, mgr.EnsureSubnet(ctx, spec))

	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{nlbIntent("nlb-1", 1, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")))})
	require.NoError(t, err)
	want := []string{ovn.NLBGroupName(nlbVPC)}
	require.Equal(t, want, ovn.ReadNLBState(ctx, t, cli).Switches[topology.SubnetSwitch("subnet-1")])
	require.Empty(t, ovn.ReadNLBState(ctx, t, cli).Routers[topology.VPCRouter(nlbVPC)])

	require.NoError(t, mgr.EnsureVPC(ctx, topology.VPCSpec{VPCID: nlbVPC, CIDR: netipPrefix("10.0.0.0/16")}))
	require.NoError(t, mgr.EnsureSubnet(ctx, spec))
	_, _, err = cli.EnsureLogicalSwitch(ctx, &nbdb.LogicalSwitch{Name: topology.SubnetSwitch("subnet-1")})
	require.NoError(t, err)
	assert.Equal(t, want, ovn.ReadNLBState(ctx, t, cli).Switches[topology.SubnetSwitch("subnet-1")])
}

func netipPrefix(s string) netip.Prefix { return netip.MustParsePrefix(s) }

func TestReadNLBApplied_ReportsOnlyIntentsWhoseRowsMatch(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	in := nlbIntent("nlb-1", 3, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")))

	got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Empty(t, got, "no rows yet")

	_, err = cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
		return err == nil && got["nlb-1"] == 3
	}, 5*time.Second, 10*time.Millisecond)

	next := nlbIntent("nlb-1", 4, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")))
	got, err = cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{next})
	require.NoError(t, err)
	assert.Empty(t, got, "rows still carry the older generation")

	owners, err := cli.NLBOwnersByVPC(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{nlbVPC: {"nlb-1"}}, owners)
}

func arpOf(t *testing.T, cli *ovn.LiveClient, subnet string) (string, bool) {
	t.Helper()
	v, ok := ovn.PortOptions(t.Context(), t, cli, topology.SubnetSwitchRouterPort(subnet))["arp_proxy"]
	return v, ok
}

// Verifies: ADR-0020:S7
// OVN answers ARP for the sorted VIPs of each subnet, on that subnet's router port only.
func TestADR0020S7_VIPsAreARPAnsweredOnTheirSubnetRouterPort(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	intents := []networkv1.NLBIntent{
		nlbIntent("nlb-1", 1,
			nlbMappingIn("subnet-1", "10.0.1.20", nlbListener("tcp", 80, false, "10.0.1.5")),
			nlbMappingIn("subnet-2", "10.0.2.9", nlbListener("tcp", 80, false, "10.0.2.5"))),
		nlbIntent("nlb-2", 1, nlbMappingIn("subnet-1", "10.0.1.10", nlbListener("udp", 53, false, "10.0.1.6"))),
	}
	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)
	assert.Equal(t, 2, res.ARPPorts)

	v, ok := arpOf(t, cli, "subnet-1")
	assert.True(t, ok)
	assert.Equal(t, "10.0.1.10 10.0.1.20", v)
	v, _ = arpOf(t, cli, "subnet-2")
	assert.Equal(t, "10.0.2.9", v)
	_, ok = arpOf(t, cli, "subnet-other")
	assert.False(t, ok, "another VPC is untouched")
	assert.Equal(t, map[string]string{"router-port": "ext-rtr"}, ovn.PortOptions(ctx, t, cli, "ext-rtr-port"))
	assert.Equal(t, "rtr-subnet-1", ovn.PortOptions(ctx, t, cli, topology.SubnetSwitchRouterPort("subnet-1"))["router-port"], "the router-port option survives")

	again, err := cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)
	assert.Equal(t, ovn.NLBApplyResult{}, again, "a second apply changes nothing")
}

// Verifies: ADR-0020:S7
// The answer key goes when the last VIP of a subnet goes, and other options stay.
func TestADR0020S7_ARPAnswerIsRemovedWithTheLastVIP(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	in := nlbIntent("nlb-1", 1,
		nlbMappingIn("subnet-1", "10.0.1.20", nlbListener("tcp", 80, false, "10.0.1.5")),
		nlbMappingIn("subnet-2", "10.0.2.9", nlbListener("tcp", 80, false, "10.0.2.5")))
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)

	in.Generation = 2
	in.Mappings = in.Mappings[:1]
	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, 1, res.ARPPorts)
	_, ok := arpOf(t, cli, "subnet-2")
	assert.False(t, ok)
	assert.Equal(t, map[string]string{"router-port": "rtr-subnet-2"}, ovn.PortOptions(ctx, t, cli, topology.SubnetSwitchRouterPort("subnet-2")))

	_, err = cli.ApplyNLBIntents(ctx, nlbVPC, nil)
	require.NoError(t, err)
	_, ok = arpOf(t, cli, "subnet-1")
	assert.False(t, ok, "no NLB left in the VPC")
	assert.Equal(t, map[string]string{"router-port": "rtr-subnet-1"}, ovn.PortOptions(ctx, t, cli, topology.SubnetSwitchRouterPort("subnet-1")))
}

// Verifies: ADR-0020:S7
// A topology re-apply keeps the VIP ARP answer.
func TestADR0020S7_TopologyReapplyKeepsTheVIPARPAnswer(t *testing.T) {
	cli, ctx := liveClient(t)
	mgr := topology.NewLiveManager(cli)
	spec := topology.SubnetSpec{SubnetID: "subnet-1", VPCID: nlbVPC, CIDR: netipPrefix("10.0.1.0/24")}
	vpc := topology.VPCSpec{VPCID: nlbVPC, CIDR: netipPrefix("10.0.0.0/16")}
	require.NoError(t, mgr.EnsureVPC(ctx, vpc))
	require.NoError(t, mgr.EnsureSubnet(ctx, spec))
	intents := []networkv1.NLBIntent{nlbIntent("nlb-1", 1, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")))}
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)
	v, _ := arpOf(t, cli, "subnet-1")
	require.Equal(t, "10.0.1.10", v)

	require.NoError(t, mgr.EnsureVPC(ctx, vpc))
	require.NoError(t, mgr.EnsureSubnet(ctx, spec))
	v, ok := arpOf(t, cli, "subnet-1")
	assert.True(t, ok)
	assert.Equal(t, "10.0.1.10", v)
	assert.Equal(t, "rtr-subnet-1", ovn.PortOptions(ctx, t, cli, topology.SubnetSwitchRouterPort("subnet-1"))["router-port"])
}

// Verifies: ADR-0020:S7
// A subnet that is deleted and made again gets its ARP answer back at the next apply.
func TestADR0020S7_RecreatedSubnetRouterPortGetsTheARPAnswerBack(t *testing.T) {
	cli, ctx := liveClient(t)
	mgr := topology.NewLiveManager(cli)
	spec := topology.SubnetSpec{SubnetID: "subnet-1", VPCID: nlbVPC, CIDR: netipPrefix("10.0.1.0/24")}
	require.NoError(t, mgr.EnsureVPC(ctx, topology.VPCSpec{VPCID: nlbVPC, CIDR: netipPrefix("10.0.0.0/16")}))
	require.NoError(t, mgr.EnsureSubnet(ctx, spec))
	intents := []networkv1.NLBIntent{nlbIntent("nlb-1", 1, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")))}
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)

	require.NoError(t, mgr.DeleteSubnet(ctx, spec))
	require.NoError(t, mgr.EnsureSubnet(ctx, spec))
	_, ok := arpOf(t, cli, "subnet-1")
	require.False(t, ok, "a new port starts without the key")
	applied, err := cli.ReadNLBApplied(ctx, nlbVPC, intents)
	require.NoError(t, err)
	assert.Empty(t, applied, "not applied until the answer is back")

	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)
	assert.Equal(t, 1, res.ARPPorts)
	v, _ := arpOf(t, cli, "subnet-1")
	assert.Equal(t, "10.0.1.10", v)
}

// Verifies: ADR-0020:S7
// An NLB counts as applied only while its VIP is in the ARP answer.
func TestADR0020S7_ReadBackNeedsTheVIPInTheARPAnswer(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	in := nlbIntent("nlb-1", 3, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")))
	intents := []networkv1.NLBIntent{in}
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)
	port := topology.SubnetSwitchRouterPort("subnet-1")

	read := func() map[string]uint64 {
		got, err := cli.ReadNLBApplied(ctx, nlbVPC, intents)
		require.NoError(t, err)
		return got
	}
	require.Eventually(t, func() bool { return read()["nlb-1"] == 3 }, 5*time.Second, 10*time.Millisecond)

	ovn.SetPortOptions(ctx, t, cli, port, map[string]string{"router-port": "rtr-subnet-1", "arp_proxy": "10.0.1.99"})
	require.Eventually(t, func() bool { return len(read()) == 0 }, 5*time.Second, 10*time.Millisecond)

	ovn.SetPortOptions(ctx, t, cli, port, map[string]string{"router-port": "rtr-subnet-1"})
	require.Eventually(t, func() bool { return len(read()) == 0 }, 5*time.Second, 10*time.Millisecond)
	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, intents)
	require.NoError(t, err)
	assert.Equal(t, 1, res.ARPPorts)
	require.Eventually(t, func() bool { return read()["nlb-1"] == 3 }, 5*time.Second, 10*time.Millisecond)
}

func TestApplyNLBIntents_ARPAnswerLeavesForeignOptionsAndDriftedKeyIsFixed(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	port := topology.SubnetSwitchRouterPort("subnet-1")
	ovn.SetPortOptions(ctx, t, cli, port, map[string]string{"router-port": "rtr-subnet-1", "arp_proxy": "10.0.1.99", "nat-addresses": "router"})
	intents := []networkv1.NLBIntent{nlbIntent("nlb-1", 1, nlbMapping("10.0.1.10", nlbListener("tcp", 80, false, "10.0.1.5")))}
	_, err := cli.ApplyNLBIntents(t.Context(), nlbVPC, intents)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"router-port": "rtr-subnet-1", "arp_proxy": "10.0.1.10", "nat-addresses": "router"}, ovn.PortOptions(ctx, t, cli, port))
}

// Verifies: ADR-0020:S7
// A mapped VIP with no backend is still ARP answered and read back, with no row.
func TestADR0020S7_VIPWithoutBackendsIsStillARPAnswered(t *testing.T) {
	cli := nlbVPCSetup(t)
	ctx := t.Context()
	in := nlbIntent("nlb-1", 3, nlbMappingIn("subnet-1", "10.0.1.20", nlbListener("tcp", 80, false)))
	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, 1, res.ARPPorts)
	v, _ := arpOf(t, cli, "subnet-1")
	assert.Equal(t, "10.0.1.20", v)
	assert.Empty(t, ovn.ReadNLBState(ctx, t, cli).Rows, "no backend gives no VIP entry")

	got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"nlb-1": 3}, got)

	ovn.SetPortOptions(ctx, t, cli, topology.SubnetSwitchRouterPort("subnet-1"), map[string]string{"router-port": "rtr-subnet-1"})
	got, err = cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Empty(t, got, "a VIP missing from the ARP answer is not applied")
}
