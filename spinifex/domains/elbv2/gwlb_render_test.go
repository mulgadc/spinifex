package elbv2

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	lbagent "github.com/mulgadc/spinifex/spinifex/agents/elbv2"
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
	_, err = g.svc.ModifyListenerAttributes(context.Background(), &ModifyListenerAttributesInput{
		ListenerArn: g.listener, Attributes: []ListenerAttribute{mkListenerAttr(AttrListenerIdleTimeout, "60")},
	}, testAccountID)
	require.NoError(t, err)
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
