package elbv2

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupGatewayListenerLB returns an active gateway service, a gateway load
// balancer and a GENEVE group.
func setupGatewayListenerLB(t *testing.T) (*ELBv2ServiceImpl, *string, *string, string) {
	t.Helper()
	svc, vpcSvc, _, subA1, _, _ := setupGatewayService(t)
	out, err := svc.CreateLoadBalancer(context.Background(), gatewayInput("gw", subA1), testAccountID)
	require.NoError(t, err)
	tg := createGENEVEGroup(t, svc, geneveGroupInput("g"))
	return svc, out.LoadBalancers[0].LoadBalancerArn, tg.TargetGroupArn, vpcID(t, vpcSvc)
}

// A gateway listener has no protocol and no port, as AWS showed it.
func TestCreateListener_Gateway(t *testing.T) {
	t.Parallel()
	svc, lbArn, tgArn, _ := setupGatewayListenerLB(t)
	out, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{LoadBalancerArn: lbArn, DefaultActions: forwardTo(tgArn)}, testAccountID)
	require.NoError(t, err)
	l := out.Listeners[0]
	assert.Nil(t, l.Protocol)
	assert.Nil(t, l.Port)
	assert.Contains(t, aws.StringValue(l.ListenerArn), ":listener/gwy/gw/")

	desc, err := svc.DescribeListeners(context.Background(), &elbv2.DescribeListenersInput{LoadBalancerArn: lbArn}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Listeners, 1)
	assert.Nil(t, desc.Listeners[0].Protocol)
	assert.Nil(t, desc.Listeners[0].Port)

	_, err = svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{LoadBalancerArn: lbArn, DefaultActions: forwardTo(tgArn)}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorELBv2DuplicateListener,
		"A listener already exists on this port for this load balancer '"+aws.StringValue(lbArn)+"'")

	_, err = svc.CreateRule(context.Background(), &elbv2.CreateRuleInput{
		ListenerArn: l.ListenerArn, Priority: aws.Int64(1), Actions: forwardTo(tgArn),
		Conditions: []*elbv2.RuleCondition{{Field: aws.String("path-pattern"), Values: aws.StringSlice([]string{"/a"})}},
	}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorInternalFailure, "")

	_, err = svc.ModifyListener(context.Background(), &elbv2.ModifyListenerInput{ListenerArn: l.ListenerArn, Port: aws.Int64(80)}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorValidationError, "A port cannot be specified for gateway listeners")
}

// The listener refusals AWS gave in the capture.
func TestCreateListener_GatewayRefusals(t *testing.T) {
	t.Parallel()
	svc, lbArn, tgArn, vpc := setupGatewayListenerLB(t)
	for _, in := range map[string]*elbv2.CreateListenerInput{
		"protocol": {LoadBalancerArn: lbArn, Protocol: aws.String("TCP"), DefaultActions: forwardTo(tgArn)},
		"port":     {LoadBalancerArn: lbArn, Port: aws.Int64(6081), DefaultActions: forwardTo(tgArn)},
	} {
		_, err := svc.CreateListener(context.Background(), in, testAccountID)
		requireAWSError(t, err, awserrors.ErrorValidationError, "A port cannot be specified for gateway listeners")
	}

	tcp, err := svc.CreateTargetGroup(context.Background(), &elbv2.CreateTargetGroupInput{
		Name: aws.String("tcp"), Protocol: aws.String("TCP"), Port: aws.Int64(80), VpcId: aws.String(vpc),
	}, testAccountID)
	require.NoError(t, err)
	tcpArn := tcp.TargetGroups[0].TargetGroupArn
	_, err = svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{LoadBalancerArn: lbArn, DefaultActions: forwardTo(tcpArn)}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorELBv2TargetGroupNotFound, "Target groups '["+aws.StringValue(tcpArn)+"]' not found")
}

// Below the feature level a gateway listener is refused and none is stored.
func TestCreateListener_GatewayBelowLevel(t *testing.T) {
	t.Parallel()
	svc, lbArn, tgArn, _ := setupGatewayListenerLB(t)
	svc.SetGatewayActivation(admitGateway(false, nil))
	_, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{LoadBalancerArn: lbArn, DefaultActions: forwardTo(tgArn)}, testAccountID)
	requireAWSError(t, err, awserrors.ErrorInvalidParameterValue, "")
	desc, err := svc.DescribeListeners(context.Background(), &elbv2.DescribeListenersInput{LoadBalancerArn: lbArn}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, desc.Listeners)
}
