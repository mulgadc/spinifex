package elbv2

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (g activeGateway) targets(t *testing.T, ids ...string) []*elbv2.TargetDescription {
	t.Helper()
	out := make([]*elbv2.TargetDescription, 0, len(ids))
	for _, id := range ids {
		out = append(out, &elbv2.TargetDescription{Id: aws.String(id)})
	}
	return out
}

func (g activeGateway) health(t *testing.T) map[string]string {
	t.Helper()
	out, err := g.svc.DescribeTargetHealth(context.Background(), &elbv2.DescribeTargetHealthInput{TargetGroupArn: g.tgArn}, testAccountID)
	require.NoError(t, err)
	states := map[string]string{}
	for _, d := range out.TargetHealthDescriptions {
		states[aws.StringValue(d.Target.Id)] = aws.StringValue(d.TargetHealth.State) + "/" + aws.StringValue(d.TargetHealth.Reason)
	}
	return states
}

// A deregistered gateway target drains: the node keeps it as draining for the
// deregistration delay, and the reaper removes it only after the delay.
func TestGatewayTargets_DeregistrationDrainsForTheDelay(t *testing.T) {
	t.Parallel()
	g := setupActiveGateway(t)
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	g.svc.clock = func() time.Time { return now }
	ctx := context.Background()
	_, err := g.svc.RegisterTargets(ctx, &elbv2.RegisterTargetsInput{TargetGroupArn: g.tgArn, Targets: g.targets(t, "10.0.30.20", "10.0.30.21")}, testAccountID)
	require.NoError(t, err)

	_, err = g.svc.DeregisterTargets(ctx, &elbv2.DeregisterTargetsInput{TargetGroupArn: g.tgArn, Targets: g.targets(t, "10.0.30.20")}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "draining/Target.DeregistrationInProgress", g.health(t)["10.0.30.20"])
	g.heartbeat(t)
	health := map[string]string{}
	for _, tg := range g.config(t).Targets {
		health[tg.Address] = tg.Health
	}
	assert.Equal(t, "draining", health["10.0.30.20"], "the node keeps the draining target for its flows")

	g.svc.expireDrainedTargets(ctx, now.Add(300*time.Second-time.Second))
	assert.Contains(t, g.health(t), "10.0.30.20", "the target drains for the whole delay")

	g.svc.expireDrainedTargets(ctx, now.Add(300*time.Second))
	assert.NotContains(t, g.health(t), "10.0.30.20")
	assert.Contains(t, g.health(t), "10.0.30.21")
	g.heartbeat(t)
	require.Len(t, g.config(t).Targets, 1)
}

// Registering a draining target again ends its deregistration.
func TestGatewayTargets_ReRegisterEndsTheDrain(t *testing.T) {
	t.Parallel()
	g := setupActiveGateway(t)
	ctx := context.Background()
	_, err := g.svc.RegisterTargets(ctx, &elbv2.RegisterTargetsInput{TargetGroupArn: g.tgArn, Targets: g.targets(t, "10.0.30.20")}, testAccountID)
	require.NoError(t, err)
	_, err = g.svc.DeregisterTargets(ctx, &elbv2.DeregisterTargetsInput{TargetGroupArn: g.tgArn, Targets: g.targets(t, "10.0.30.20")}, testAccountID)
	require.NoError(t, err)
	_, err = g.svc.RegisterTargets(ctx, &elbv2.RegisterTargetsInput{TargetGroupArn: g.tgArn, Targets: g.targets(t, "10.0.30.20")}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "initial/", g.health(t)["10.0.30.20"])
	g.svc.expireDrainedTargets(ctx, time.Now().Add(time.Hour))
	assert.Contains(t, g.health(t), "10.0.30.20")
}

// With a zero deregistration delay the target leaves at once.
func TestGatewayTargets_ZeroDelayRemovesAtOnce(t *testing.T) {
	t.Parallel()
	g := setupActiveGateway(t)
	ctx := context.Background()
	_, err := g.svc.ModifyTargetGroupAttributes(ctx, &elbv2.ModifyTargetGroupAttributesInput{
		TargetGroupArn: g.tgArn, Attributes: []*elbv2.TargetGroupAttribute{mkTGAttr(attrDeregistrationDelay, "0")},
	}, testAccountID)
	require.NoError(t, err)
	_, err = g.svc.RegisterTargets(ctx, &elbv2.RegisterTargetsInput{TargetGroupArn: g.tgArn, Targets: g.targets(t, "10.0.30.20")}, testAccountID)
	require.NoError(t, err)
	_, err = g.svc.DeregisterTargets(ctx, &elbv2.DeregisterTargetsInput{TargetGroupArn: g.tgArn, Targets: g.targets(t, "10.0.30.20")}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, g.health(t))
}
