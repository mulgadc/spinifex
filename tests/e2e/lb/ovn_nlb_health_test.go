//go:build e2e

package lb

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/spinifex/domains/network/host"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// The health checks of these cases: two results at a 10 s interval.
	ovnHealthInterval  = 10
	ovnHealthTimeout   = 5
	ovnHealthThreshold = 2
	// flushWait bounds the time from the deadline or the unhealthy state to
	// the end of the flow.
	flushWait = 3 * time.Minute
	// drainDelay is the deregistration delay of the drain case.
	drainDelay = 20
)

// httpCheckedGroup creates a TCP group on the line port with an HTTP check of
// path on port 80 of each target. It registers no target.
func (v *ovnVPC) httpCheckedGroup(t *testing.T, c *harness.AWSClient, name, path string) string {
	t.Helper()
	out, err := c.ELBv2.CreateTargetGroup(&elbv2.CreateTargetGroupInput{
		Name:                       aws.String(name),
		Protocol:                   aws.String("TCP"),
		Port:                       aws.Int64(linePort),
		VpcId:                      aws.String(v.f.VPCID),
		HealthCheckProtocol:        aws.String("HTTP"),
		HealthCheckPort:            aws.String(fmt.Sprint(httpPort)),
		HealthCheckPath:            aws.String(path),
		HealthCheckIntervalSeconds: aws.Int64(ovnHealthInterval),
		HealthCheckTimeoutSeconds:  aws.Int64(ovnHealthTimeout),
		HealthyThresholdCount:      aws.Int64(ovnHealthThreshold),
		UnhealthyThresholdCount:    aws.Int64(ovnHealthThreshold),
	})
	require.NoErrorf(t, err, "create-target-group %s", name)
	arn := aws.StringValue(out.TargetGroups[0].TargetGroupArn)
	t.Cleanup(func() { deleteTargetGroup(t, c, arn) })
	return arn
}

// register adds the targets to the group and registers their removal.
func register(t *testing.T, c *harness.AWSClient, tgArn string, ids ...string) {
	t.Helper()
	registerTargets(t, c, tgArn, ids)
	t.Cleanup(func() { deregisterTargets(t, c, tgArn, ids) })
}

func setTargetGroupAttrs(t *testing.T, c *harness.AWSClient, tgArn string, attrs map[string]string) {
	t.Helper()
	in := &elbv2.ModifyTargetGroupAttributesInput{TargetGroupArn: aws.String(tgArn)}
	for k, v := range attrs {
		in.Attributes = append(in.Attributes, &elbv2.TargetGroupAttribute{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err := c.ELBv2.ModifyTargetGroupAttributes(in)
	require.NoError(t, err, "modify-target-group-attributes %v", attrs)
}

func targetGroupAttrValue(t *testing.T, c *harness.AWSClient, tgArn, key string) string {
	t.Helper()
	out, err := c.ELBv2.DescribeTargetGroupAttributes(&elbv2.DescribeTargetGroupAttributesInput{TargetGroupArn: aws.String(tgArn)})
	require.NoError(t, err, "describe-target-group-attributes")
	for _, a := range out.Attributes {
		if aws.StringValue(a.Key) == key {
			return aws.StringValue(a.Value)
		}
	}
	return ""
}

// targetStates returns the state of each target of the group by target ID.
func targetStates(c *harness.AWSClient, tgArn string) (map[string]string, error) {
	out, err := c.ELBv2.DescribeTargetHealth(&elbv2.DescribeTargetHealthInput{TargetGroupArn: aws.String(tgArn)})
	if err != nil {
		return nil, err
	}
	states := make(map[string]string, len(out.TargetHealthDescriptions))
	for _, th := range out.TargetHealthDescriptions {
		states[aws.StringValue(th.Target.Id)] = aws.StringValue(th.TargetHealth.State)
	}
	return states, nil
}

func allEgress() []*ec2.IpPermission {
	return []*ec2.IpPermission{{IpProtocol: aws.String("-1"), IpRanges: []*ec2.IpRange{{CidrIp: aws.String("0.0.0.0/0")}}}}
}

// clusterPlacementGroup makes a cluster placement group, which keeps the
// instances launched in it on one node.
func clusterPlacementGroup(t *testing.T, c *harness.AWSClient, prefix string) string {
	t.Helper()
	pg := fmt.Sprintf("%s-%d", prefix, time.Now().Unix())
	_, err := c.EC2.CreatePlacementGroup(&ec2.CreatePlacementGroupInput{GroupName: aws.String(pg), Strategy: aws.String("cluster")})
	require.NoError(t, err, "create placement group %s", pg)
	t.Cleanup(func() {
		if _, err := c.EC2.DeletePlacementGroup(&ec2.DeletePlacementGroupInput{GroupName: aws.String(pg)}); err != nil {
			t.Logf("delete placement group %s: %v", pg, err)
		}
	})
	return pg
}

// --- Twin VPCs -----------------------------------------------------------------

// twinAddrs are the addresses that both twin VPCs use.
type twinAddrs struct {
	cidr, subnet, client, vip string
	targets                   []string
}

// nlbTwin is one of two VPCs with identical addresses. Its client runs on the
// same node as the client of the other twin.
type nlbTwin struct {
	v       *ovnVPC
	client  *ovnInstance
	targets []*ovnInstance
	tg      string
	vip     string
}

// newNLBTwins makes two VPCs with the same addresses, each with its targets, a
// client, a group from newTG with no registered target, and an NLB that
// listens on the line port with the requested VIP.
func newNLBTwins(t *testing.T, c *harness.AWSClient, ami, itype, name string, a twinAddrs, newTG func(v *ovnVPC, name string) string) [2]*nlbTwin {
	t.Helper()
	pg := clusterPlacementGroup(t, c, name)
	var twins [2]*nlbTwin
	for i := range twins {
		v := newOVNVPC(t, c, ami, itype, a.cidr, a.subnet)
		tw := &nlbTwin{v: v}
		for _, ip := range a.targets {
			tw.targets = append(tw.targets, v.launchApp(t, c, v.subnets[0], ip))
		}
		tw.client = v.launchClient(t, c, v.subnets[0], a.client, pg)
		tw.tg = newTG(v, fmt.Sprintf("%s-tg-%d", name, i))
		lb := createOVNLB(t, c, fmt.Sprintf("%s-%d", name, i), []*elbv2.SubnetMapping{mapping(v.subnets[0], a.vip)}, nil)
		listen(t, c, lb, "TCP", linePort, tw.tg)
		tw.vip = activeVIP(t, c, lb, fmt.Sprintf("%s VPC %d", name, i))
		require.Equal(t, a.vip, tw.vip, "VPC %d: the requested VIP", i)
		require.Equal(t, a.client, tw.client.privateIP, "VPC %d: client address", i)
		twins[i] = tw
	}

	cluster, err := harness.ClusterFromEnv()
	require.NoError(t, err, "the twin VPCs need the chassis of both clients")
	n0 := harness.InstanceHostingNode(t, cluster, twins[0].client.id)
	n1 := harness.InstanceHostingNode(t, cluster, twins[1].client.id)
	require.Truef(t, n0 != nil && n1 != nil, "chassis of the two clients not found (node 0 %v, node 1 %v)", n0, n1)
	require.Equal(t, n0.Name, n1.Name, "both clients must run on one chassis")
	t.Logf("client chassis of both twins: %s", n0.Name)
	return twins
}

// twinSport is the source port of the open flow of each twin, so the two flows
// have identical five-tuples on one chassis.
const twinSport = 47002

// openFlow opens the long flow of the twin and checks that it reaches want.
func (tw *nlbTwin) openFlow(t *testing.T, want *ovnInstance) {
	t.Helper()
	rep := tw.client.mustCall(t, map[string]any{"op": "open", "id": "twin", "ip": tw.vip, "port": linePort, "sport": twinSport, "timeout": 5})
	require.Equal(t, "connected", rep.Status, "open the flow: %s", rep.Error)
	require.Equal(t, twinSport, rep.LocalPort, "source port")
	cl := tw.client
	t.Cleanup(func() { _, _ = cl.call(map[string]any{"op": "close", "id": "twin"}) })
	host, err := tw.exchange("open")
	require.NoError(t, err)
	require.Equal(t, want.id, host, "the open flow must reach %s", want.privateIP)
}

// exchange sends one line on the open flow and returns the target that answered.
func (tw *nlbTwin) exchange(word string) (string, error) {
	rep, err := tw.client.call(map[string]any{"op": "xchg", "id": "twin", "send": word, "timeout": 5})
	if err != nil {
		return "", err
	}
	host, _, line := lineReply(rep.Reply)
	if rep.Status != "ok" || line != word {
		return "", fmt.Errorf("status %q, answer %q (%s)", rep.Status, rep.Reply, rep.Error)
	}
	return host, nil
}

// waitFlowEnds waits until the open flow no longer gets an answer from target
// and returns when that was first seen.
func (tw *nlbTwin) waitFlowEnds(t *testing.T, target *ovnInstance) time.Time {
	t.Helper()
	var ended time.Time
	n := 0
	harness.EventuallyErr(t, func() error {
		n++
		host, err := tw.exchange(fmt.Sprintf("wait-%d", n))
		if err == nil && host == target.id {
			return fmt.Errorf("the open flow still reaches %s", target.privateIP)
		}
		t.Logf("open flow after the end: target %q, %v", host, err)
		ended = time.Now()
		return nil
	}, flushWait, 5*time.Second)
	return ended
}

// requireFlowContinues checks that the open flow keeps reaching target.
func (tw *nlbTwin) requireFlowContinues(t *testing.T, target *ovnInstance, what string) {
	t.Helper()
	for r := range 3 {
		host, err := tw.exchange(fmt.Sprintf("twin-%d", r))
		require.NoErrorf(t, err, "%s: round %d", what, r)
		require.Equalf(t, target.id, host, "%s: round %d", what, r)
	}
}

// --- Probe state on the nodes ------------------------------------------------------

var shellSafeID = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

func clusterNodes(t *testing.T) []harness.Node {
	t.Helper()
	cluster, err := harness.ClusterFromEnv()
	require.NoError(t, err, "the probe state check needs the cluster nodes")
	return cluster.Nodes
}

func runOnNode(n harness.Node, cmd string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b, err := harness.NewPeerSSH().Run(ctx, n.Addr, cmd)
	return string(b), err
}

// probeDeviceNodes returns the nodes that have a device of the probe port.
func probeDeviceNodes(t *testing.T, port string) []string {
	t.Helper()
	iface, vrf := host.NLBProbeIface(port), host.NLBProbeVRF(port)
	var nodes []string
	for _, n := range clusterNodes(t) {
		out, err := runOnNode(n, "ip -br link show")
		require.NoErrorf(t, err, "list links on %s", n.Name)
		for _, l := range strings.Split(out, "\n") {
			f := strings.Fields(l)
			if len(f) > 0 && (strings.SplitN(f[0], "@", 2)[0] == iface || f[0] == vrf) {
				nodes = append(nodes, n.Name)
				break
			}
		}
	}
	return nodes
}

// nbRowsOfNLB counts the Northbound rows of the NLB by table, and its probe
// port by name. It reads on the first node whose ovn-nbctl answers.
func nbRowsOfNLB(t *testing.T, lbID, probePort string) map[string]int {
	t.Helper()
	require.Regexp(t, shellSafeID, lbID)
	require.Regexp(t, shellSafeID, probePort)
	queries := map[string]string{"probe port": "find Logical_Switch_Port name=" + probePort}
	for _, table := range []string{"Load_Balancer", "Load_Balancer_Health_Check", "Logical_Switch_Port"} {
		queries[table] = fmt.Sprintf(`find %s 'external_ids:"%s"="%s"'`, table, ovn.ExternalIDNLBID, lbID)
	}
	for _, n := range clusterNodes(t) {
		counts := map[string]int{}
		for what, q := range queries {
			out, err := runOnNode(n, "sudo -n ovn-nbctl --bare --columns=_uuid "+q)
			if err != nil {
				t.Logf("%s: %v", n.Name, err)
				counts = nil
				break
			}
			counts[what] = len(strings.Fields(out))
		}
		if counts != nil {
			return counts
		}
	}
	t.Fatal("no node answered ovn-nbctl")
	return nil
}

// --- Cases -----------------------------------------------------------------------

// TestADR0020S9_NLBGroupEgressGatesTheHealthCheck shows that an NLB whose group has no outbound rule never marks its targets healthy, for an HTTP check and for a TCP check, although the target groups admit the probe; with the outbound rule back the targets become healthy. The NLB group has no inbound rule for the targets. After the delete, no probe device and no Northbound row of the NLB is left.
// Verifies: ADR-0020:S9
func TestADR0020S9_NLBGroupEgressGatesTheHealthCheck(t *testing.T) {
	c, ami, itype := ovnSetup(t)
	v := newOVNVPC(t, c, ami, itype, "10.233.0.0/16", "10.233.1.0/24")
	app := v.launchApp(t, c, v.subnets[0], "")
	client := v.launchClient(t, c, v.subnets[0], "", "")

	sg := nlbGroup(t, c, v, "ovn-egress-sg", client.privateIP+"/32", linePort)
	_, err := c.EC2.RevokeSecurityGroupEgress(&ec2.RevokeSecurityGroupEgressInput{GroupId: aws.String(sg), IpPermissions: allEgress()})
	require.NoError(t, err, "revoke the outbound rule of the NLB group")

	httpTG := v.httpCheckedGroup(t, c, "ovn-egress-http", "/hc.html")
	register(t, c, httpTG, app.id)
	tcpTG := createTargetGroup(t, c, v.f, "ovn-egress-tcp", "TCP", tcpPort, "")
	t.Cleanup(func() { deleteTargetGroup(t, c, tcpTG) })
	register(t, c, tcpTG, app.id)

	lb := createOVNLB(t, c, "ovn-egress", []*elbv2.SubnetMapping{mapping(v.subnets[0], "")}, []string{sg})
	listen(t, c, lb, "TCP", linePort, httpTG)
	listen(t, c, lb, "TCP", tcpPort, tcpTG)
	activeVIP(t, c, lb, "egress gate")

	harness.Phase(t, "egress gate: no outbound rule, no target becomes healthy")
	window := time.Now().Add(time.Duration(4*ovnHealthInterval*ovnHealthThreshold) * time.Second)
	for time.Now().Before(window) {
		for name, tg := range map[string]string{"HTTP check": httpTG, "TCP check": tcpTG} {
			states, err := targetStates(c, tg)
			require.NoError(t, err)
			require.NotEqualf(t, "healthy", states[app.id], "%s: the target became healthy with no outbound rule on the NLB group", name)
		}
		time.Sleep(5 * time.Second)
	}
	waitTargetState(t, c, httpTG, app.id, "unhealthy", healthRoutingBound)
	waitTargetState(t, c, tcpTG, app.id, "unhealthy", healthRoutingBound)

	harness.Phase(t, "egress gate: outbound rule back, the targets become healthy")
	_, err = c.EC2.AuthorizeSecurityGroupEgress(&ec2.AuthorizeSecurityGroupEgressInput{GroupId: aws.String(sg), IpPermissions: allEgress()})
	require.NoError(t, err, "authorize the outbound rule of the NLB group")
	waitTargetState(t, c, httpTG, app.id, "healthy", healthRoutingBound)
	waitTargetState(t, c, tcpTG, app.id, "healthy", healthRoutingBound)

	harness.Phase(t, "egress gate: delete leaves no probe state")
	probePort := ovn.NLBProbePortName(lb.ID, v.subnets[0])
	assert.Len(t, probeDeviceNodes(t, probePort), 1, "the probe port must be plugged on exactly one node before the delete")
	before := nbRowsOfNLB(t, lb.ID, probePort)
	t.Logf("Northbound rows of the NLB before the delete: %v", before)
	require.Positive(t, before["Load_Balancer"], "the Northbound query must see the NLB before the delete")
	require.Positive(t, before["probe port"], "the Northbound query must see the probe port before the delete")

	deleteLB(t, c, lb)
	harness.EventuallyErr(t, func() error {
		if nodes := probeDeviceNodes(t, probePort); len(nodes) > 0 {
			return fmt.Errorf("probe devices of %s left on %v", probePort, nodes)
		}
		for what, n := range nbRowsOfNLB(t, lb.ID, probePort) {
			if n > 0 {
				return fmt.Errorf("%d Northbound rows left in %s", n, what)
			}
		}
		return nil
	}, 2*time.Minute, 5*time.Second)
}

// TestADR0020S9_DeregisteredTargetDrainsThenConnectionTerminationFlushes shows that a deregistered target keeps its open flow for the deregistration delay and that, with connection termination on, the flow then ends, while the identical flow of a twin VPC on the same chassis continues.
// Verifies: ADR-0020:S9
func TestADR0020S9_DeregisteredTargetDrainsThenConnectionTerminationFlushes(t *testing.T) {
	c, ami, itype := ovnSetup(t)
	a := twinAddrs{cidr: "10.234.0.0/16", subnet: "10.234.1.0/24", client: "10.234.1.10", vip: "10.234.1.30", targets: []string{"10.234.1.20"}}
	twins := newNLBTwins(t, c, ami, itype, "ovn-drain", a, func(v *ovnVPC, name string) string {
		return v.targetGroup(t, c, name, "TCP", linePort)
	})
	for i, tw := range twins {
		setTargetGroupAttrs(t, c, tw.tg, map[string]string{
			"deregistration_delay.timeout_seconds":                fmt.Sprint(drainDelay),
			"deregistration_delay.connection_termination.enabled": "true",
		})
		register(t, c, tw.tg, tw.targets[0].id)
		harness.WaitForTargetsHealthy(t, c, tw.tg, 1, fmt.Sprintf("drain VPC %d", i), healthRoutingBound)
		waitLine(t, tw.client, tw.vip, linePort, tw.targets[0].id)
		tw.openFlow(t, tw.targets[0])
	}
	drained, twin := twins[0], twins[1]

	harness.Phase(t, "drain: deregister the target of VPC 0")
	deregisterTargets(t, c, drained.tg, []string{drained.targets[0].id})
	start := time.Now()
	waitTargetState(t, c, drained.tg, drained.targets[0].id, "draining", time.Minute)
	host, err := drained.exchange("draining")
	require.NoError(t, err, "the open flow must work while the target drains")
	require.Equal(t, drained.targets[0].id, host)
	harness.EventuallyErr(t, func() error {
		rep, err := drained.client.call(tcpReq(drained.vip, linePort, "new"))
		if err != nil {
			return err
		}
		if h, _, _ := lineReply(rep.Reply); rep.Status == "connected" && h == drained.targets[0].id {
			return fmt.Errorf("a new connection reached the draining target")
		}
		return nil
	}, time.Minute, 5*time.Second)

	harness.Phase(t, "drain: after the delay the flow ends and the twin flow continues")
	ended := drained.waitFlowEnds(t, drained.targets[0])
	t.Logf("the drained flow ended %s after the deregistration", ended.Sub(start).Round(time.Second))
	assert.GreaterOrEqual(t, ended.Sub(start), time.Duration(drainDelay-2)*time.Second, "the flow must not end before the deregistration delay")
	twin.requireFlowContinues(t, twin.targets[0], "twin flow")
}

// TestADR0020S9_UnhealthyTargetFlowsFlushedByDefault shows that, at the default target group attributes, the open flow to a target that becomes unhealthy ends while a healthy target remains, and that the identical flow of a twin VPC on the same chassis, whose target stays healthy, continues.
// Verifies: ADR-0020:S9
func TestADR0020S9_UnhealthyTargetFlowsFlushedByDefault(t *testing.T) {
	c, ami, itype := ovnSetup(t)
	a := twinAddrs{cidr: "10.235.0.0/16", subnet: "10.235.1.0/24", client: "10.235.1.10", vip: "10.235.1.30", targets: []string{"10.235.1.20", "10.235.1.21"}}
	twins := newNLBTwins(t, c, ami, itype, "ovn-unhealthy", a, func(v *ovnVPC, name string) string {
		return v.httpCheckedGroup(t, c, name, "/hc.html")
	})
	for i, tw := range twins {
		assert.Equal(t, "true", targetGroupAttrValue(t, c, tw.tg, "target_health_state.unhealthy.connection_termination.enabled"),
			"VPC %d: the AWS default terminates the connections of an unhealthy target", i)
		// The flow opens while the first target is the only one, so it lands there.
		register(t, c, tw.tg, tw.targets[0].id)
		harness.WaitForTargetsHealthy(t, c, tw.tg, 1, fmt.Sprintf("unhealthy VPC %d", i), healthRoutingBound)
		waitLine(t, tw.client, tw.vip, linePort, tw.targets[0].id)
		tw.openFlow(t, tw.targets[0])
		register(t, c, tw.tg, tw.targets[1].id)
		harness.WaitForTargetsHealthy(t, c, tw.tg, 2, fmt.Sprintf("unhealthy VPC %d", i), healthRoutingBound)
	}
	sick, twin := twins[0], twins[1]

	harness.Phase(t, "unhealthy: the first target of VPC 0 fails its health check")
	rep := sick.client.mustCall(t, map[string]any{"op": "http", "ip": sick.targets[0].privateIP, "port": healthPort, "path": "/fail"})
	require.Equal(t, "ok", rep.Status, "fail the health check: %s", rep.Error)
	waitTargetState(t, c, sick.tg, sick.targets[0].id, "unhealthy", healthRoutingBound)
	states, err := targetStates(c, sick.tg)
	require.NoError(t, err)
	require.Equal(t, "healthy", states[sick.targets[1].id], "the second target must stay healthy, so the group does not fail open")

	sick.waitFlowEnds(t, sick.targets[0])
	waitLine(t, sick.client, sick.vip, linePort, sick.targets[1].id)
	twin.requireFlowContinues(t, twin.targets[0], "twin flow")
	twinStates, err := targetStates(c, twin.tg)
	require.NoError(t, err)
	assert.Equal(t, "healthy", twinStates[twin.targets[0].id], "the twin target must stay healthy")
}
