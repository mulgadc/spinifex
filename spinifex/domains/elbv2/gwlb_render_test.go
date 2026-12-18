package elbv2

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	lbagent "github.com/mulgadc/spinifex/spinifex/agents/elbv2"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// activeGateway is a gateway load balancer whose node runs, with a listener
// that forwards to an ip-type GENEVE group.
type activeGateway struct {
	svc      *ELBv2ServiceImpl
	lbID     string
	lbArn    *string
	listener *string
	tgArn    *string
}

func setupActiveGateway(t *testing.T) activeGateway {
	t.Helper()
	svc, _, _, subA1, _, _ := setupGatewayService(t)
	out, err := svc.CreateLoadBalancer(context.Background(), gatewayInput("gw", subA1), testAccountID)
	require.NoError(t, err)
	// The node launch writes the record in the background; join it so its
	// write lands before the active state is forced, not during a heartbeat.
	svc.WaitLaunches()
	lbArn := out.LoadBalancers[0].LoadBalancerArn
	in := geneveGroupInput("g")
	in.TargetType = aws.String("ip")
	tg := createGENEVEGroup(t, svc, in)
	l, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{LoadBalancerArn: lbArn, DefaultActions: forwardTo(tg.TargetGroupArn)}, testAccountID)
	require.NoError(t, err)
	lb, err := svc.store.GetLoadBalancerByArn(t.Context(), aws.StringValue(lbArn))
	require.NoError(t, err)
	_, err = svc.store.UpdateLoadBalancer(t.Context(), lb.LoadBalancerID, func(rec *LoadBalancerRecord) (bool, error) {
		rec.State, rec.InstanceID = StateActive, "i-gwnode"
		return true, nil
	})
	require.NoError(t, err)
	return activeGateway{svc: svc, lbID: lb.LoadBalancerID, lbArn: lbArn, listener: l.Listeners[0].ListenerArn, tgArn: tg.TargetGroupArn}
}

func (g activeGateway) record(t *testing.T) *LoadBalancerRecord {
	t.Helper()
	lb, err := g.svc.store.GetLoadBalancer(t.Context(), g.lbID)
	require.NoError(t, err)
	return lb
}

func (g activeGateway) heartbeat(t *testing.T) string {
	t.Helper()
	out, err := g.svc.LBAgentHeartbeat(context.Background(), &LBAgentHeartbeatInput{LBID: aws.String(g.lbID)}, testAccountID)
	require.NoError(t, err)
	return aws.StringValue(out.ConfigHash)
}

func (g activeGateway) config(t *testing.T) lbagent.GWLBConfig {
	t.Helper()
	out, err := g.svc.GetLBConfig(context.Background(), &GetLBConfigInput{LBID: aws.String(g.lbID)}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, EngineGWLB, aws.StringValue(out.Engine))
	var cfg lbagent.GWLBConfig
	require.NoError(t, json.Unmarshal([]byte(aws.StringValue(out.ConfigText)), &cfg))
	return cfg
}

// A GENEVE target change records the target and returns; the stored node
// configuration moves only when the next heartbeat converges it.
func TestGatewayConfig_RegisterConvergesOnHeartbeat(t *testing.T) {
	t.Parallel()
	g := setupActiveGateway(t)
	first := g.heartbeat(t)
	require.NotEmpty(t, first)
	assert.Empty(t, g.config(t).Targets)

	_, err := g.svc.RegisterTargets(context.Background(), &elbv2.RegisterTargetsInput{
		TargetGroupArn: g.tgArn, Targets: []*elbv2.TargetDescription{{Id: aws.String("10.0.30.20")}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, first, g.record(t).ConfigHash, "RegisterTargets must not render the node configuration")

	second := g.heartbeat(t)
	assert.NotEqual(t, first, second)
	cfg := g.config(t)
	require.Len(t, cfg.Targets, 1)
	assert.Equal(t, "10.0.30.20", cfg.Targets[0].Address)
	assert.Equal(t, int64(GENEVEPort), cfg.Targets[0].Port)
	assert.Equal(t, lbagent.StickinessFiveTuple, cfg.Stickiness)
	assert.Equal(t, 350, cfg.TCPIdleTimeoutSeconds)
	assert.Equal(t, 120, cfg.OtherIdleTimeoutSeconds)
	assert.Equal(t, FailoverNoRebalance, cfg.FailoverOnUnhealthy)
	assert.Equal(t, 300, cfg.DeregistrationDelaySeconds)
	require.Len(t, g.record(t).HealthTargets, 1)
	assert.Equal(t, "10.0.30.20:80", g.record(t).HealthTargets[0].Address)

	_, err = g.svc.DeregisterTargets(context.Background(), &elbv2.DeregisterTargetsInput{
		TargetGroupArn: g.tgArn, Targets: []*elbv2.TargetDescription{{Id: aws.String("10.0.30.20")}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, second, g.record(t).ConfigHash, "DeregisterTargets must not render the node configuration")
}

// The group and listener attributes reach the node configuration.
func TestGatewayConfig_Attributes(t *testing.T) {
	t.Parallel()
	g := setupActiveGateway(t)
	_, err := g.svc.ModifyTargetGroupAttributes(context.Background(), &elbv2.ModifyTargetGroupAttributesInput{
		TargetGroupArn: g.tgArn,
		Attributes: []*elbv2.TargetGroupAttribute{
			mkTGAttr(AttrStickinessEnabled, "true"), mkTGAttr(AttrStickinessType, StickinessSourceIPDestIP),
			mkTGAttr(AttrFailoverOnDeregistration, FailoverRebalance), mkTGAttr(AttrFailoverOnUnhealthy, FailoverRebalance),
		},
	}, testAccountID)
	require.NoError(t, err)
	before := g.record(t).ConfigHash
	_, err = g.svc.ModifyListenerAttributes(context.Background(), &ModifyListenerAttributesInput{
		ListenerArn: g.listener, Attributes: []ListenerAttribute{mkListenerAttr(AttrListenerIdleTimeout, "60")},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, before, g.record(t).ConfigHash, "attribute writes must not render the node configuration")
	g.heartbeat(t)
	cfg := g.config(t)
	assert.Equal(t, lbagent.StickinessTwoTuple, cfg.Stickiness)
	assert.Equal(t, FailoverRebalance, cfg.FailoverOnDeregistration)
	assert.Equal(t, FailoverRebalance, cfg.FailoverOnUnhealthy)
	assert.Equal(t, 60, cfg.TCPIdleTimeoutSeconds)
}

// A heartbeat with nothing to change does not write the record.
func TestGatewayConfig_HeartbeatWritesOnlyOnChange(t *testing.T) {
	t.Parallel()
	g := setupActiveGateway(t)
	g.heartbeat(t)
	entry, err := g.svc.store.kv.Get(t.Context(), KeyPrefixLB+g.lbID)
	require.NoError(t, err)
	g.heartbeat(t)
	again, err := g.svc.store.kv.Get(t.Context(), KeyPrefixLB+g.lbID)
	require.NoError(t, err)
	assert.Equal(t, entry.Revision(), again.Revision())
}

// The listener attribute set AWS reports for a gateway listener, and its checks.
func TestListenerAttributes_Gateway(t *testing.T) {
	t.Parallel()
	g := setupActiveGateway(t)
	ctx := context.Background()
	desc, err := g.svc.DescribeListenerAttributes(ctx, &DescribeListenerAttributesInput{ListenerArn: g.listener}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, []ListenerAttribute{
		mkListenerAttr(AttrListenerResetOnIdle, "false"),
		mkListenerAttr(AttrListenerIdleTimeout, "350"),
	}, desc.Attributes)

	modify := func(key, value string) error {
		_, err := g.svc.ModifyListenerAttributes(ctx, &ModifyListenerAttributesInput{
			ListenerArn: g.listener, Attributes: []ListenerAttribute{mkListenerAttr(key, value)},
		}, testAccountID)
		return err
	}
	requireAWSError(t, modify(AttrListenerIdleTimeout, "59"), awserrors.ErrorValidationError,
		"'tcp.idle_timeout.seconds' value '59' must be between '60-6000' inclusive")
	requireAWSError(t, modify(AttrListenerIdleTimeout, "6001"), awserrors.ErrorValidationError,
		"'tcp.idle_timeout.seconds' value '6001' must be between '60-6000' inclusive")
	requireAWSError(t, modify(AttrListenerResetOnIdle, "true"), awserrors.ErrorELBv2InvalidConfigurationRequest, "")
	requireAWSError(t, modify("routing.http.response.server.enabled", "true"), awserrors.ErrorValidationError,
		"Listener attribute key 'routing.http.response.server.enabled' is not recognized")

	require.NoError(t, modify(AttrListenerIdleTimeout, "6000"))
	desc, err = g.svc.DescribeListenerAttributes(ctx, &DescribeListenerAttributesInput{ListenerArn: g.listener}, testAccountID)
	require.NoError(t, err)
	assert.Contains(t, desc.Attributes, mkListenerAttr(AttrListenerIdleTimeout, "6000"))

	_, err = g.svc.DescribeListenerAttributes(ctx, &DescribeListenerAttributesInput{ListenerArn: g.listener}, "999999999999")
	requireAWSError(t, err, awserrors.ErrorELBv2ListenerNotFound, "")
}

// A gateway load balancer has the two attributes AWS reports, and the ALB idle
// timeout key is not recognized.
func TestLoadBalancerAttributes_Gateway(t *testing.T) {
	t.Parallel()
	g := setupActiveGateway(t)
	desc, err := g.svc.DescribeLoadBalancerAttributes(context.Background(), &elbv2.DescribeLoadBalancerAttributesInput{LoadBalancerArn: g.lbArn}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, []*elbv2.LoadBalancerAttribute{
		mkLBAttr("deletion_protection.enabled", "false"),
		mkLBAttr("load_balancing.cross_zone.enabled", "false"),
	}, desc.Attributes)
	_, err = g.svc.ModifyLoadBalancerAttributes(context.Background(), &elbv2.ModifyLoadBalancerAttributesInput{
		LoadBalancerArn: g.lbArn, Attributes: []*elbv2.LoadBalancerAttribute{mkLBAttr(attrIdleTimeout, "60")},
	}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorValidationError, "Load balancer attribute key 'idle_timeout.timeout_seconds' is not recognized")
}

type fakeGatewayEndpoints struct {
	served []ServedEndpoint
	marked []string
}

func (f *fakeGatewayEndpoints) ServedEndpoints(context.Context, string) ([]ServedEndpoint, error) {
	return f.served, nil
}

func (f *fakeGatewayEndpoints) MarkServed(_ context.Context, _, endpointID string) error {
	f.marked = append(f.marked, endpointID)
	for i := range f.served {
		if f.served[i].EndpointID == endpointID {
			f.served[i].Available = true
		}
	}
	return nil
}

func (g activeGateway) beat(t *testing.T, instanceID string, nics ...*LBAgentNICStatus) {
	t.Helper()
	_, err := g.svc.LBAgentHeartbeat(context.Background(), &LBAgentHeartbeatInput{
		LBID: aws.String(g.lbID), InstanceID: aws.String(instanceID), NICs: nics,
	}, testAccountID)
	require.NoError(t, err)
}

func endpointProbe(mac string, ok bool, failures int64) *LBAgentNICStatus {
	return &LBAgentNICStatus{MAC: aws.String(mac), ProbeOK: aws.Bool(ok), ConsecutiveFailures: aws.Int64(failures)}
}

func (g activeGateway) stateCode(t *testing.T) string {
	t.Helper()
	out, err := g.svc.DescribeLoadBalancers(context.Background(), &elbv2.DescribeLoadBalancersInput{LoadBalancerArns: []*string{g.lbArn}}, testAccountID)
	require.NoError(t, err)
	return aws.StringValue(out.LoadBalancers[0].State.Code)
}

// The node is told its endpoints by VLAN; a pending connection becomes
// available only on a clean probe from the current VM, and a failing path of
// an available endpoint, with the node otherwise healthy, impairs the load
// balancer until the path recovers.
func TestGatewayConfig_EndpointsAndTheirPath(t *testing.T) {
	t.Parallel()
	g := setupActiveGateway(t)
	eps := &fakeGatewayEndpoints{served: []ServedEndpoint{
		{EndpointID: "vpce-b", ServiceID: "vpce-svc-1", ID: 2, VLAN: 9, MAC: "02:00:00:00:00:0b", IP: "10.0.3.20", RouterMAC: "0a:00:00:00:00:03", RouterIP: "10.0.3.1"},
		{EndpointID: "vpce-a", ServiceID: "vpce-svc-1", ID: 1, VLAN: 3, MAC: "02:00:00:00:00:0a", IP: "10.0.2.20", RouterMAC: "0a:00:00:00:00:02", RouterIP: "10.0.2.1"},
	}}
	g.svc.SetGatewayEndpoints(eps)

	g.beat(t, "i-oldvm", endpointProbe("02:00:00:00:00:0a", true, 0))
	cfg := g.config(t)
	assert.Equal(t, topology.TrunkMAC(g.lbID), cfg.TrunkMAC)
	require.Len(t, cfg.Endpoints, 2)
	assert.Equal(t, []int{3, 9}, []int{cfg.Endpoints[0].VLAN, cfg.Endpoints[1].VLAN})
	assert.Equal(t, lbagent.GWLBEndpoint{ID: 1, VLAN: 3, MAC: "02:00:00:00:00:0a", IP: "10.0.2.20", RouterMAC: "0a:00:00:00:00:02", RouterIP: "10.0.2.1"}, cfg.Endpoints[0])
	assert.Empty(t, eps.marked, "a probe from a VM the LB does not name marks nothing")

	g.beat(t, "i-gwnode", endpointProbe("02:00:00:00:00:0a", true, 0), endpointProbe("02:00:00:00:00:0b", true, 1))
	assert.Equal(t, []string{"vpce-a"}, eps.marked)
	g.beat(t, "i-gwnode", endpointProbe("02:00:00:00:00:0a", true, 0))
	assert.Equal(t, []string{"vpce-a"}, eps.marked, "an available connection is not marked again")
	assert.True(t, g.config(t).Endpoints[0].Available)

	assert.Equal(t, StateActive, g.stateCode(t))
	g.beat(t, "i-gwnode", endpointProbe("02:00:00:00:00:0a", false, 3))
	assert.Equal(t, StateActiveImpaired, g.stateCode(t))
	g.beat(t, "i-gwnode", endpointProbe("02:00:00:00:00:0a", true, 0))
	assert.Equal(t, StateActive, g.stateCode(t))
}

// With no endpoint bound the node gets no trunk, so an older node without
// the trunk NIC does not look for one.
func TestGatewayConfig_NoEndpointsNoTrunk(t *testing.T) {
	t.Parallel()
	g := setupActiveGateway(t)
	g.svc.SetGatewayEndpoints(&fakeGatewayEndpoints{})
	g.heartbeat(t)
	cfg := g.config(t)
	assert.Empty(t, cfg.TrunkMAC)
	assert.Empty(t, cfg.Endpoints)
}
