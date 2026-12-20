package ovn_test

import (
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
)

const (
	healthVIP    = "10.0.1.10"
	healthSource = "10.0.1.11"
)

// nlbVIFPort adds a VM port that holds ip on a subnet switch.
func nlbVIFPort(t *testing.T, cli *ovn.LiveClient, switchName, name, mac, ip string) {
	t.Helper()
	lsp := &nbdb.LogicalSwitchPort{Name: name, Addresses: []string{mac + " " + ip}}
	require.NoError(t, cli.CreateLogicalSwitchPort(t.Context(), switchName, lsp))
}

func nlbHealthSetup(t *testing.T) *ovn.LiveClient {
	cli := nlbVPCSetup(t)
	nlbVIFPort(t, cli, "subnet-1", "port-5", "02:00:00:00:00:05", "10.0.1.5")
	nlbVIFPort(t, cli, "subnet-1", "port-6", "02:00:00:00:00:06", "10.0.1.6")
	return cli
}

func tcpCheck() networkv1.NLBHealthCheck {
	return networkv1.NLBHealthCheck{
		Enabled: true, Protocol: "TCP", Port: "traffic-port",
		IntervalSeconds: 30, TimeoutSeconds: 10, HealthyThreshold: 5, UnhealthyThreshold: 2,
	}
}

func healthListener(proto string, port int, tg string, backends ...string) networkv1.NLBListener {
	l := nlbListener(proto, port, false, backends...)
	l.TargetGroupID = tg
	l.HealthCheck = tcpCheck()
	return l
}

func healthIntent(gen uint64, targets []networkv1.NLBHealthTarget, ls ...networkv1.NLBListener) networkv1.NLBIntent {
	in := nlbIntent("nlb-1", gen, nlbMapping(healthVIP, ls...))
	in.HealthSources = []networkv1.NLBHealthSource{{SubnetID: "subnet-1", IP: healthSource}}
	in.HealthTargets = targets
	return in
}

func nativeTarget(tg, ip string, port int) networkv1.NLBHealthTarget {
	return networkv1.NLBHealthTarget{TargetGroupID: tg, IP: ip, Port: port, SubnetID: "subnet-1"}
}

// Verifies: ADR-0020:S9
// The monitor row holds the native checks of the listeners and joins no group.
func TestADR0020S9_MonitorRowsHoldNativeChecksAndJoinNoGroup(t *testing.T) {
	cli := nlbHealthSetup(t)
	ctx := t.Context()
	in := healthIntent(3, []networkv1.NLBHealthTarget{
		nativeTarget("tg-1", "10.0.1.5", 8080), nativeTarget("tg-1", "10.0.1.6", 8080),
		nativeTarget("tg-2", "10.0.1.5", 5353),
		{TargetGroupID: "tg-1", IP: "192.0.2.9", Port: 8080, Prober: true},
	},
		healthListener("tcp", 80, "tg-1", "10.0.1.5", "10.0.1.6", "192.0.2.9"),
		healthListener("udp", 53, "tg-2", "10.0.1.5"))

	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, 4, res.Created)

	st := ovn.ReadNLBState(ctx, t, cli)
	g := ovn.NLBGroupName(nlbVPC)
	assert.Equal(t, []string{"nlb-nlb-1-tcp", "nlb-nlb-1-udp"}, st.Groups[g].LoadBalancer, "monitor rows are no group members")

	wantIDs := map[string]string{
		ovn.ExternalIDNLBID: "nlb-1", ovn.ExternalIDNLBAccount: "111122223333",
		ovn.ExternalIDVPCID: nlbVPC, ovn.ExternalIDNLBGeneration: "3",
	}
	tcp := st.Rows[ovn.NLBMonitorRowName("nlb-1", "tcp")]
	require.NotNil(t, tcp.Protocol)
	assert.Equal(t, "tcp", *tcp.Protocol)
	assert.Equal(t, map[string]string{healthVIP + ":80": "10.0.1.5:8080,10.0.1.6:8080"}, tcp.Vips, "the prober target is not monitored")
	assert.Equal(t, map[string]string{"10.0.1.5": "port-5:" + healthSource, "10.0.1.6": "port-6:" + healthSource}, tcp.IPPortMappings)
	assert.Equal(t, wantIDs, tcp.ExternalIDs)
	require.Len(t, st.Checks["nlb-nlb-1-tcp-mon"], 1)
	check := st.Checks["nlb-nlb-1-tcp-mon"][0]
	assert.Equal(t, healthVIP+":80", check.Vip)
	assert.Equal(t, map[string]string{"interval": "30", "timeout": "10", "success_count": "5", "failure_count": "2"}, check.Options)

	udp := st.Rows[ovn.NLBMonitorRowName("nlb-1", "udp")]
	require.NotNil(t, udp.Protocol)
	assert.Equal(t, "tcp", *udp.Protocol, "a UDP listener uses its TCP check")
	assert.Equal(t, map[string]string{healthVIP + ":53": "10.0.1.5:5353"}, udp.Vips)
	assert.Equal(t, wantIDs, udp.ExternalIDs)

	serving := st.Rows["nlb-nlb-1-tcp"]
	assert.Equal(t, "10.0.1.5:80,10.0.1.6:80,192.0.2.9:80", serving.Vips[healthVIP+":80"], "serving rows keep every registered target")
	assert.Empty(t, serving.HealthCheck)
	assert.Empty(t, serving.IPPortMappings)
	assert.Equal(t, []string{g}, st.Switches["subnet-1"])
}

// Verifies: ADR-0020:S9
// The health check source is the owned address and never a VIP.
func TestADR0020S9_HealthCheckUsesTheOwnedSourceNotTheVIP(t *testing.T) {
	cli := nlbHealthSetup(t)
	ctx := t.Context()
	in := healthIntent(1, []networkv1.NLBHealthTarget{nativeTarget("tg-1", "10.0.1.5", 80)},
		healthListener("tcp", 80, "tg-1", "10.0.1.5"))
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)

	st := ovn.ReadNLBState(ctx, t, cli)
	mapped := st.Rows[ovn.NLBMonitorRowName("nlb-1", "tcp")].IPPortMappings["10.0.1.5"]
	assert.Equal(t, "port-5:"+in.HealthSources[0].IP, mapped)
	for _, m := range in.Mappings {
		assert.NotContains(t, mapped, ":"+m.PrivateVIP, "the source is not a VIP")
	}
	for name, row := range st.Rows {
		for _, v := range row.IPPortMappings {
			assert.NotContains(t, v, ":"+healthVIP, name)
		}
	}
}

func TestApplyNLBIntents_TCPUDPListenerWritesOneMonitorRow(t *testing.T) {
	cli := nlbHealthSetup(t)
	ctx := t.Context()
	in := healthIntent(1, []networkv1.NLBHealthTarget{nativeTarget("tg-1", "10.0.1.5", 80)},
		healthListener("tcp", 53, "tg-1", "10.0.1.5"), healthListener("udp", 53, "tg-1", "10.0.1.5"))
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)

	st := ovn.ReadNLBState(ctx, t, cli)
	assert.Contains(t, st.Rows, "nlb-nlb-1-tcp-mon")
	assert.NotContains(t, st.Rows, "nlb-nlb-1-udp-mon", "the UDP side shares the TCP check")
	assert.Equal(t, 1, st.AllChecks)
}

func TestApplyNLBIntents_NoMonitorRowWithoutANativeBackend(t *testing.T) {
	cli := nlbHealthSetup(t)
	ctx := t.Context()
	for name, mutate := range map[string]func(*networkv1.NLBIntent){
		"prober only":      func(in *networkv1.NLBIntent) { in.HealthTargets[0].Prober = true },
		"no health source": func(in *networkv1.NLBIntent) { in.HealthSources = nil },
		"no switch port":   func(in *networkv1.NLBIntent) { in.HealthTargets[0].IP = "10.0.1.99" },
		"check disabled":   func(in *networkv1.NLBIntent) { in.Mappings[0].Listeners[0].HealthCheck.Enabled = false },
		"http check":       func(in *networkv1.NLBIntent) { in.Mappings[0].Listeners[0].HealthCheck.Protocol = "HTTP" },
		"outside the VPC":  func(in *networkv1.NLBIntent) { in.HealthTargets[0].SubnetID = "" },
	} {
		in := healthIntent(1, []networkv1.NLBHealthTarget{nativeTarget("tg-1", "10.0.1.5", 80)},
			healthListener("tcp", 80, "tg-1", "10.0.1.5"))
		mutate(&in)
		_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
		require.NoError(t, err, name)
		st := ovn.ReadNLBState(ctx, t, cli)
		assert.NotContains(t, st.Rows, "nlb-nlb-1-tcp-mon", name)
		assert.Zero(t, st.AllChecks, name)
		assert.Contains(t, st.Rows, "nlb-nlb-1-tcp", name)
	}
}

func TestApplyNLBIntents_MonitorRowSecondApplyChangesNothingAndChangeReplacesChecks(t *testing.T) {
	cli := nlbHealthSetup(t)
	ctx := t.Context()
	in := healthIntent(1, []networkv1.NLBHealthTarget{nativeTarget("tg-1", "10.0.1.5", 80)},
		healthListener("tcp", 80, "tg-1", "10.0.1.5"))
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	before := ovn.ReadNLBState(ctx, t, cli)

	ovn.SetNLBOpsHook(t, func(ops []ovsdb.Operation) { t.Errorf("an unchanged intent wrote %d operations", len(ops)) })
	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, ovn.NLBApplyResult{}, res)
	assert.Equal(t, before, ovn.ReadNLBState(ctx, t, cli))

	ovn.SetNLBOpsHook(t, nil)
	in.Generation = 2
	in.Mappings[0].Listeners[0].HealthCheck.UnhealthyThreshold = 3
	res, err = cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, 2, res.Updated, "the serving row and the monitor row carry the new generation")
	st := ovn.ReadNLBState(ctx, t, cli)
	assert.Equal(t, 1, st.AllChecks, "the replaced check row is collected")
	assert.Equal(t, "3", st.Checks["nlb-nlb-1-tcp-mon"][0].Options["failure_count"])

	in.Generation = 3
	in.HealthSources[0].IP = "10.0.1.12"
	_, err = cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	st = ovn.ReadNLBState(ctx, t, cli)
	assert.Equal(t, "port-5:10.0.1.12", st.Rows["nlb-nlb-1-tcp-mon"].IPPortMappings["10.0.1.5"])
}

func TestApplyNLBIntents_PruneRemovesMonitorRowsAndTheirChecks(t *testing.T) {
	cli := nlbHealthSetup(t)
	ctx := t.Context()
	in := healthIntent(1, []networkv1.NLBHealthTarget{nativeTarget("tg-1", "10.0.1.5", 80)},
		healthListener("tcp", 80, "tg-1", "10.0.1.5"))
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)

	in.Generation = 2
	in.HealthTargets[0].Prober = true
	res, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Pruned, "a target that moves to the prober drops the monitor row")
	assert.Zero(t, ovn.ReadNLBState(ctx, t, cli).AllChecks)

	in.Generation = 3
	in.HealthTargets[0].Prober = false
	_, err = cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)
	require.Equal(t, 1, ovn.ReadNLBState(ctx, t, cli).AllChecks)

	_, err = cli.ApplyNLBIntents(ctx, nlbVPC, nil)
	require.NoError(t, err)
	st := ovn.ReadNLBState(ctx, t, cli)
	assert.Empty(t, st.Rows)
	assert.Zero(t, st.AllChecks)
}

func TestReadNLBApplied_NeedsTheMonitorRows(t *testing.T) {
	cli := nlbHealthSetup(t)
	ctx := t.Context()
	plain := healthIntent(1, nil, healthListener("tcp", 80, "tg-1", "10.0.1.5"))
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{plain})
	require.NoError(t, err)

	withHealth := healthIntent(1, []networkv1.NLBHealthTarget{nativeTarget("tg-1", "10.0.1.5", 80)},
		healthListener("tcp", 80, "tg-1", "10.0.1.5"))
	got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{withHealth})
	require.NoError(t, err)
	assert.Empty(t, got, "the monitor row is missing")

	_, err = cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{withHealth})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		got, err := cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{withHealth})
		return err == nil && got["nlb-1"] == 1
	}, 5*time.Second, 10*time.Millisecond)

	drifted := healthIntent(1, []networkv1.NLBHealthTarget{nativeTarget("tg-1", "10.0.1.5", 80)},
		healthListener("tcp", 80, "tg-1", "10.0.1.5"))
	drifted.Mappings[0].Listeners[0].HealthCheck.IntervalSeconds = 15
	got, err = cli.ReadNLBApplied(ctx, nlbVPC, []networkv1.NLBIntent{drifted})
	require.NoError(t, err)
	assert.Empty(t, got, "a changed check option is not applied")

	deleting := nlbIntent("nlb-1", 2)
	deleting.Deleting = true
	_, err = cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{deleting})
	require.NoError(t, err)
	absent, err := cli.ReadNLBAbsent(ctx, nlbVPC, []networkv1.NLBIntent{deleting})
	require.NoError(t, err)
	assert.True(t, absent["nlb-1"])
}

// The monitor ports are the logical ports of the native targets of one
// load balancer, and no other load balancer or VPC adds to them.
func TestNLBMonitorPortsReadsTheMonitorRowsOfOneLoadBalancer(t *testing.T) {
	cli := nlbHealthSetup(t)
	ctx := t.Context()
	in := healthIntent(3, []networkv1.NLBHealthTarget{
		nativeTarget("tg-1", "10.0.1.5", 8080), nativeTarget("tg-1", "10.0.1.6", 8080),
		{TargetGroupID: "tg-1", IP: "192.0.2.9", Port: 8080, Prober: true},
	}, healthListener("tcp", 80, "tg-1", "10.0.1.5", "10.0.1.6", "192.0.2.9"))
	_, err := cli.ApplyNLBIntents(ctx, nlbVPC, []networkv1.NLBIntent{in})
	require.NoError(t, err)

	got, err := cli.NLBMonitorPorts(ctx, nlbVPC, "nlb-1")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"10.0.1.5": "port-5", "10.0.1.6": "port-6"}, got)

	other, err := cli.NLBMonitorPorts(ctx, "vpc-other", "nlb-1")
	require.NoError(t, err)
	assert.Empty(t, other)
	none, err := cli.NLBMonitorPorts(ctx, nlbVPC, "nlb-2")
	require.NoError(t, err)
	assert.Empty(t, none)
}
