package elbv2

import (
	"context"
	"encoding/json"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupNATSELBv2Test creates a NATS client + backend service wired together,
// exercising the full NATS serialization round-trip (same as gateway→daemon path).
func setupNATSELBv2Test(t *testing.T) (ELBv2Service, *ELBv2ServiceImpl) {
	t.Helper()

	_, nc, _ := testutil.StartTestJetStream(t)

	masterKey, err := iamdomain.GenerateMasterKey()
	require.NoError(t, err)
	backend, err := NewELBv2ServiceImplWithNATS(nil, nc, masterKey)
	require.NoError(t, err)

	// Wire backend as NATS subscriber (simulates daemon subscriptions)
	topics := map[string]func(*nats.Msg){
		"elbv2.CreateLoadBalancer":         func(msg *nats.Msg) { handleNATSMsg(msg, backend.CreateLoadBalancer) },
		"elbv2.DeleteLoadBalancer":         func(msg *nats.Msg) { handleNATSMsg(msg, backend.DeleteLoadBalancer) },
		"elbv2.DescribeLoadBalancers":      func(msg *nats.Msg) { handleNATSMsg(msg, backend.DescribeLoadBalancers) },
		"elbv2.CreateTargetGroup":          func(msg *nats.Msg) { handleNATSMsg(msg, backend.CreateTargetGroup) },
		"elbv2.DeleteTargetGroup":          func(msg *nats.Msg) { handleNATSMsg(msg, backend.DeleteTargetGroup) },
		"elbv2.DescribeTargetGroups":       func(msg *nats.Msg) { handleNATSMsg(msg, backend.DescribeTargetGroups) },
		"elbv2.RegisterTargets":            func(msg *nats.Msg) { handleNATSMsg(msg, backend.RegisterTargets) },
		"elbv2.DeregisterTargets":          func(msg *nats.Msg) { handleNATSMsg(msg, backend.DeregisterTargets) },
		"elbv2.DescribeTargetHealth":       func(msg *nats.Msg) { handleNATSMsg(msg, backend.DescribeTargetHealth) },
		"elbv2.CreateListener":             func(msg *nats.Msg) { handleNATSMsg(msg, backend.CreateListener) },
		"elbv2.DeleteListener":             func(msg *nats.Msg) { handleNATSMsg(msg, backend.DeleteListener) },
		"elbv2.ModifyListener":             func(msg *nats.Msg) { handleNATSMsg(msg, backend.ModifyListener) },
		"elbv2.ModifyListenerAttributes":   func(msg *nats.Msg) { handleNATSMsg(msg, backend.ModifyListenerAttributes) },
		"elbv2.DescribeListenerAttributes": func(msg *nats.Msg) { handleNATSMsg(msg, backend.DescribeListenerAttributes) },
		"elbv2.DescribeListeners":          func(msg *nats.Msg) { handleNATSMsg(msg, backend.DescribeListeners) },
		"elbv2.CreateRule":                 func(msg *nats.Msg) { handleNATSMsg(msg, backend.CreateRule) },
		"elbv2.DescribeRules":              func(msg *nats.Msg) { handleNATSMsg(msg, backend.DescribeRules) },
		"elbv2.AddTags":                    func(msg *nats.Msg) { handleNATSMsg(msg, backend.AddTags) },
		"elbv2.RemoveTags":                 func(msg *nats.Msg) { handleNATSMsg(msg, backend.RemoveTags) },
		"elbv2.DescribeTags":               func(msg *nats.Msg) { handleNATSMsg(msg, backend.DescribeTags) },
		"elbv2.SetSecurityGroups":          func(msg *nats.Msg) { handleNATSMsg(msg, backend.SetSecurityGroups) },
		"elbv2.SetIpAddressType":           func(msg *nats.Msg) { handleNATSMsg(msg, backend.SetIpAddressType) },

		"elbv2.ModifyTargetGroupAttributes":   func(msg *nats.Msg) { handleNATSMsg(msg, backend.ModifyTargetGroupAttributes) },
		"elbv2.DescribeTargetGroupAttributes": func(msg *nats.Msg) { handleNATSMsg(msg, backend.DescribeTargetGroupAttributes) },
		"elbv2.ModifyLoadBalancerAttributes":  func(msg *nats.Msg) { handleNATSMsg(msg, backend.ModifyLoadBalancerAttributes) },
		"elbv2.DescribeLoadBalancerAttributes": func(msg *nats.Msg) {
			handleNATSMsg(msg, backend.DescribeLoadBalancerAttributes)
		},
	}

	for topic, handler := range topics {
		sub, err := nc.Subscribe(topic, handler)
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}

	client := NewNATSELBv2Service(nc)
	return client, backend
}

// handleNATSMsg is the generic NATS handler that mirrors daemon's handleNATSRequest.
// Uses GenerateErrorPayload for errors, matching the real daemon behavior.
func handleNATSMsg[In any, Out any](msg *nats.Msg, fn func(context.Context, *In, string) (*Out, error)) {
	var input In
	if err := json.Unmarshal(msg.Data, &input); err != nil {
		_ = msg.Respond(awserrors.GenerateErrorPayload("ServerInternal"))
		return
	}
	accountID := msg.Header.Get(natsmsg.AccountIDHeader)
	result, err := fn(context.Background(), &input, accountID)
	if err != nil {
		_ = msg.Respond(awserrors.GenerateErrorPayload(err.Error()))
		return
	}
	data, _ := json.Marshal(result)
	_ = msg.Respond(data)
}

// --- Full round-trip E2E tests ---

func TestNATSE2E_CreateAndDescribeLoadBalancer(t *testing.T) {
	t.Parallel()
	client, _ := setupNATSELBv2Test(t)

	out, err := client.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:           aws.String("e2e-alb"),
		Subnets:        []*string{aws.String("subnet-aaa")},
		SecurityGroups: []*string{aws.String("sg-111")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.LoadBalancers, 1)
	assert.Equal(t, "e2e-alb", *out.LoadBalancers[0].LoadBalancerName)

	desc, err := client.DescribeLoadBalancers(context.Background(), &elbv2.DescribeLoadBalancersInput{
		Names: []*string{aws.String("e2e-alb")},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.LoadBalancers, 1)
	assert.Equal(t, *out.LoadBalancers[0].LoadBalancerArn, *desc.LoadBalancers[0].LoadBalancerArn)
}

func TestNATSE2E_FullWorkflow(t *testing.T) {
	t.Parallel()
	client, _ := setupNATSELBv2Test(t)

	// 1. Create target group
	tgOut, err := client.CreateTargetGroup(context.Background(), &elbv2.CreateTargetGroupInput{
		Name:     aws.String("e2e-tg"),
		Protocol: aws.String("HTTP"),
		Port:     aws.Int64(80),
		VpcId:    aws.String("vpc-e2e"),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, tgOut.TargetGroups, 1)
	tgArn := tgOut.TargetGroups[0].TargetGroupArn

	// 2. Register targets
	_, err = client.RegisterTargets(context.Background(), &elbv2.RegisterTargetsInput{
		TargetGroupArn: tgArn,
		Targets: []*elbv2.TargetDescription{
			{Id: aws.String("i-instance1")},
			{Id: aws.String("i-instance2"), Port: aws.Int64(8080)},
		},
	}, testAccountID)
	require.NoError(t, err)

	// 3. Verify targets registered
	healthOut, err := client.DescribeTargetHealth(context.Background(), &elbv2.DescribeTargetHealthInput{
		TargetGroupArn: tgArn,
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, healthOut.TargetHealthDescriptions, 2)
	// No listener forwards here yet, so the targets are "unused" (Target.NotInUse).
	assert.Equal(t, "unused", *healthOut.TargetHealthDescriptions[0].TargetHealth.State)

	// 4. Create load balancer
	lbOut, err := client.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:           aws.String("e2e-lb"),
		Subnets:        []*string{aws.String("subnet-1")},
		SecurityGroups: []*string{aws.String("sg-1")},
	}, testAccountID)
	require.NoError(t, err)
	lbArn := lbOut.LoadBalancers[0].LoadBalancerArn

	// 5. Create listener
	lstOut, err := client.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: lbArn,
		Protocol:        aws.String("HTTP"),
		Port:            aws.Int64(80),
		DefaultActions: []*elbv2.Action{
			{Type: aws.String("forward"), TargetGroupArn: tgArn},
		},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, lstOut.Listeners, 1)
	assert.Equal(t, int64(80), *lstOut.Listeners[0].Port)

	// Now a listener forwards to the TG, so its targets are in use again ("initial").
	healthOut, err = client.DescribeTargetHealth(context.Background(), &elbv2.DescribeTargetHealthInput{TargetGroupArn: tgArn}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, "initial", *healthOut.TargetHealthDescriptions[0].TargetHealth.State)

	// 6. Describe listeners
	lstDesc, err := client.DescribeListeners(context.Background(), &elbv2.DescribeListenersInput{
		LoadBalancerArn: lbArn,
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, lstDesc.Listeners, 1)

	// 7. Describe target groups filtered by LB
	tgDesc, err := client.DescribeTargetGroups(context.Background(), &elbv2.DescribeTargetGroupsInput{
		LoadBalancerArn: lbArn,
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, tgDesc.TargetGroups, 1)
	assert.Equal(t, "e2e-tg", *tgDesc.TargetGroups[0].TargetGroupName)

	// 8. Deregister one target
	_, err = client.DeregisterTargets(context.Background(), &elbv2.DeregisterTargetsInput{
		TargetGroupArn: tgArn,
		Targets:        []*elbv2.TargetDescription{{Id: aws.String("i-instance1")}},
	}, testAccountID)
	require.NoError(t, err)

	healthOut2, err := client.DescribeTargetHealth(context.Background(), &elbv2.DescribeTargetHealthInput{
		TargetGroupArn: tgArn,
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, healthOut2.TargetHealthDescriptions, 1)
	assert.Equal(t, "i-instance2", *healthOut2.TargetHealthDescriptions[0].Target.Id)

	// 9. Delete listener
	_, err = client.DeleteListener(context.Background(), &elbv2.DeleteListenerInput{
		ListenerArn: lstOut.Listeners[0].ListenerArn,
	}, testAccountID)
	require.NoError(t, err)

	// 10. Delete load balancer
	_, err = client.DeleteLoadBalancer(context.Background(), &elbv2.DeleteLoadBalancerInput{
		LoadBalancerArn: lbArn,
	}, testAccountID)
	require.NoError(t, err)

	// 11. Delete target group (should succeed now — no listener references it)
	_, err = client.DeregisterTargets(context.Background(), &elbv2.DeregisterTargetsInput{
		TargetGroupArn: tgArn,
		Targets:        []*elbv2.TargetDescription{{Id: aws.String("i-instance2"), Port: aws.Int64(8080)}},
	}, testAccountID)
	require.NoError(t, err)

	_, err = client.DeleteTargetGroup(context.Background(), &elbv2.DeleteTargetGroupInput{
		TargetGroupArn: tgArn,
	}, testAccountID)
	require.NoError(t, err)

	// 12. Verify everything is cleaned up
	lbDesc, err := client.DescribeLoadBalancers(context.Background(), &elbv2.DescribeLoadBalancersInput{}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, lbDesc.LoadBalancers)

	tgDesc2, err := client.DescribeTargetGroups(context.Background(), &elbv2.DescribeTargetGroupsInput{}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, tgDesc2.TargetGroups)
}

func TestNATSE2E_DeleteLoadBalancerCascadesListeners(t *testing.T) {
	t.Parallel()
	client, _ := setupNATSELBv2Test(t)

	// Create LB + TG + 2 listeners
	tgOut, _ := client.CreateTargetGroup(context.Background(), &elbv2.CreateTargetGroupInput{
		Name: aws.String("cascade-tg"),
	}, testAccountID)
	tgArn := tgOut.TargetGroups[0].TargetGroupArn

	lbOut, _ := client.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name: aws.String("cascade-lb"),
	}, testAccountID)
	lbArn := lbOut.LoadBalancers[0].LoadBalancerArn

	actions := []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: tgArn}}
	client.CreateListener(context.Background(), &elbv2.CreateListenerInput{LoadBalancerArn: lbArn, Port: aws.Int64(80), DefaultActions: actions}, testAccountID)
	client.CreateListener(context.Background(), &elbv2.CreateListenerInput{LoadBalancerArn: lbArn, Port: aws.Int64(443), DefaultActions: actions}, testAccountID)

	// Delete LB should cascade-delete listeners
	_, err := client.DeleteLoadBalancer(context.Background(), &elbv2.DeleteLoadBalancerInput{LoadBalancerArn: lbArn}, testAccountID)
	require.NoError(t, err)

	// TG should now be deletable (no listeners reference it)
	_, err = client.DeleteTargetGroup(context.Background(), &elbv2.DeleteTargetGroupInput{TargetGroupArn: tgArn}, testAccountID)
	require.NoError(t, err)
}

func TestNATSE2E_ModifyListener(t *testing.T) {
	t.Parallel()
	client, _ := setupNATSELBv2Test(t)

	tgOut, _ := client.CreateTargetGroup(context.Background(), &elbv2.CreateTargetGroupInput{Name: aws.String("e2e-mod-tg")}, testAccountID)
	tgArn := tgOut.TargetGroups[0].TargetGroupArn

	lbOut, _ := client.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{Name: aws.String("e2e-mod-lb")}, testAccountID)
	lbArn := lbOut.LoadBalancers[0].LoadBalancerArn

	lstOut, err := client.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: lbArn,
		Port:            aws.Int64(80),
		DefaultActions:  []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: tgArn}},
	}, testAccountID)
	require.NoError(t, err)

	modOut, err := client.ModifyListener(context.Background(), &elbv2.ModifyListenerInput{
		ListenerArn: lstOut.Listeners[0].ListenerArn,
		Port:        aws.Int64(8080),
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, modOut.Listeners, 1)
	assert.Equal(t, int64(8080), *modOut.Listeners[0].Port)

	desc, err := client.DescribeListeners(context.Background(), &elbv2.DescribeListenersInput{LoadBalancerArn: lbArn}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Listeners, 1)
	assert.Equal(t, int64(8080), *desc.Listeners[0].Port)
}

func TestNATSE2E_TargetGroupInUseProtection(t *testing.T) {
	t.Parallel()
	client, _ := setupNATSELBv2Test(t)

	tgOut, _ := client.CreateTargetGroup(context.Background(), &elbv2.CreateTargetGroupInput{Name: aws.String("protected-tg")}, testAccountID)
	lbOut, _ := client.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{Name: aws.String("protected-lb")}, testAccountID)

	client.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: lbOut.LoadBalancers[0].LoadBalancerArn,
		DefaultActions:  []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: tgOut.TargetGroups[0].TargetGroupArn}},
	}, testAccountID)

	// Should fail — TG is in use by a listener
	_, err := client.DeleteTargetGroup(context.Background(), &elbv2.DeleteTargetGroupInput{
		TargetGroupArn: tgOut.TargetGroups[0].TargetGroupArn,
	}, testAccountID)
	require.Error(t, err)
}

func TestNATSE2E_TagsLifecycle(t *testing.T) {
	t.Parallel()
	client, _ := setupNATSELBv2Test(t)

	lbOut, err := client.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{Name: aws.String("e2e-tags-lb")}, testAccountID)
	require.NoError(t, err)
	lbArn := lbOut.LoadBalancers[0].LoadBalancerArn

	_, err = client.AddTags(context.Background(), &elbv2.AddTagsInput{
		ResourceArns: []*string{lbArn},
		Tags: []*elbv2.Tag{
			{Key: aws.String("App"), Value: aws.String("nginx")},
			{Key: aws.String("Env"), Value: aws.String("prod")},
		},
	}, testAccountID)
	require.NoError(t, err)

	desc, err := client.DescribeTags(context.Background(), &elbv2.DescribeTagsInput{ResourceArns: []*string{lbArn}}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.TagDescriptions, 1)
	got := map[string]string{}
	for _, tag := range desc.TagDescriptions[0].Tags {
		got[*tag.Key] = *tag.Value
	}
	assert.Equal(t, map[string]string{"App": "nginx", "Env": "prod"}, got)

	_, err = client.RemoveTags(context.Background(), &elbv2.RemoveTagsInput{
		ResourceArns: []*string{lbArn},
		TagKeys:      []*string{aws.String("Env")},
	}, testAccountID)
	require.NoError(t, err)

	desc2, err := client.DescribeTags(context.Background(), &elbv2.DescribeTagsInput{ResourceArns: []*string{lbArn}}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc2.TagDescriptions, 1)
	got2 := map[string]string{}
	for _, tag := range desc2.TagDescriptions[0].Tags {
		got2[*tag.Key] = *tag.Value
	}
	assert.Equal(t, map[string]string{"App": "nginx"}, got2)
}

func TestNATSE2E_AttributeRoundTrip(t *testing.T) {
	t.Parallel()
	client, _ := setupNATSELBv2Test(t)

	tgOut, err := client.CreateTargetGroup(context.Background(), &elbv2.CreateTargetGroupInput{Name: aws.String("e2e-attr-tg")}, testAccountID)
	require.NoError(t, err)
	tgArn := tgOut.TargetGroups[0].TargetGroupArn

	_, err = client.ModifyTargetGroupAttributes(context.Background(), &elbv2.ModifyTargetGroupAttributesInput{
		TargetGroupArn: tgArn,
		Attributes: []*elbv2.TargetGroupAttribute{
			{Key: aws.String("deregistration_delay.timeout_seconds"), Value: aws.String("120")},
		},
	}, testAccountID)
	require.NoError(t, err)

	tgAttrs, err := client.DescribeTargetGroupAttributes(context.Background(), &elbv2.DescribeTargetGroupAttributesInput{TargetGroupArn: tgArn}, testAccountID)
	require.NoError(t, err)
	tgGot := map[string]string{}
	for _, a := range tgAttrs.Attributes {
		tgGot[*a.Key] = *a.Value
	}
	assert.Equal(t, "120", tgGot["deregistration_delay.timeout_seconds"])

	lbOut, err := client.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{Name: aws.String("e2e-attr-lb")}, testAccountID)
	require.NoError(t, err)
	lbArn := lbOut.LoadBalancers[0].LoadBalancerArn

	_, err = client.ModifyLoadBalancerAttributes(context.Background(), &elbv2.ModifyLoadBalancerAttributesInput{
		LoadBalancerArn: lbArn,
		Attributes: []*elbv2.LoadBalancerAttribute{
			{Key: aws.String("deletion_protection.enabled"), Value: aws.String("true")},
		},
	}, testAccountID)
	require.NoError(t, err)

	lbAttrs, err := client.DescribeLoadBalancerAttributes(context.Background(), &elbv2.DescribeLoadBalancerAttributesInput{LoadBalancerArn: lbArn}, testAccountID)
	require.NoError(t, err)
	lbGot := map[string]string{}
	for _, a := range lbAttrs.Attributes {
		lbGot[*a.Key] = *a.Value
	}
	assert.Equal(t, "true", lbGot["deletion_protection.enabled"])
}

func TestNATSE2E_RedirectListener(t *testing.T) {
	t.Parallel()
	client, _ := setupNATSELBv2Test(t)

	lbOut, err := client.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{Name: aws.String("e2e-redir-lb")}, testAccountID)
	require.NoError(t, err)
	lbArn := lbOut.LoadBalancers[0].LoadBalancerArn

	_, err = client.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: lbArn,
		Protocol:        aws.String("HTTP"),
		Port:            aws.Int64(80),
		DefaultActions: []*elbv2.Action{{
			Type: aws.String("redirect"),
			RedirectConfig: &elbv2.RedirectActionConfig{
				Protocol:   aws.String("HTTPS"),
				Port:       aws.String("443"),
				StatusCode: aws.String("HTTP_301"),
			},
		}},
	}, testAccountID)
	require.NoError(t, err)

	desc, err := client.DescribeListeners(context.Background(), &elbv2.DescribeListenersInput{LoadBalancerArn: lbArn}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.Listeners, 1)
	require.Len(t, desc.Listeners[0].DefaultActions, 1)
	action := desc.Listeners[0].DefaultActions[0]
	assert.Equal(t, "redirect", *action.Type)
	require.NotNil(t, action.RedirectConfig, "redirect action config must survive the NATS round-trip")
	assert.Equal(t, "HTTP_301", *action.RedirectConfig.StatusCode)
	assert.Equal(t, "HTTPS", *action.RedirectConfig.Protocol)
}

func TestNATSE2E_IPTargetType(t *testing.T) {
	t.Parallel()
	client, _ := setupNATSELBv2Test(t)

	tgOut, err := client.CreateTargetGroup(context.Background(), &elbv2.CreateTargetGroupInput{
		Name:       aws.String("e2e-ip-tg"),
		TargetType: aws.String("ip"),
	}, testAccountID)
	require.NoError(t, err)
	require.Equal(t, "ip", *tgOut.TargetGroups[0].TargetType)
	tgArn := tgOut.TargetGroups[0].TargetGroupArn

	_, err = client.RegisterTargets(context.Background(), &elbv2.RegisterTargetsInput{
		TargetGroupArn: tgArn,
		Targets: []*elbv2.TargetDescription{
			{Id: aws.String("10.0.1.20")},
			{Id: aws.String("10.0.1.21"), Port: aws.Int64(8080)},
		},
	}, testAccountID)
	require.NoError(t, err)

	health, err := client.DescribeTargetHealth(context.Background(), &elbv2.DescribeTargetHealthInput{TargetGroupArn: tgArn}, testAccountID)
	require.NoError(t, err)
	require.Len(t, health.TargetHealthDescriptions, 2)

	// A non-IP id must be rejected for an ip target group, end-to-end.
	_, err = client.RegisterTargets(context.Background(), &elbv2.RegisterTargetsInput{
		TargetGroupArn: tgArn,
		Targets:        []*elbv2.TargetDescription{{Id: aws.String("i-notanip")}},
	}, testAccountID)
	require.Error(t, err)
}

func TestNATSE2E_SetSecurityGroupsAndIpAddressType(t *testing.T) {
	t.Parallel()
	client, _ := setupNATSELBv2Test(t)

	lbOut, err := client.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name:           aws.String("e2e-net-lb"),
		SecurityGroups: []*string{aws.String("sg-aaa")},
	}, testAccountID)
	require.NoError(t, err)
	lbArn := lbOut.LoadBalancers[0].LoadBalancerArn

	_, err = client.SetSecurityGroups(context.Background(), &elbv2.SetSecurityGroupsInput{
		LoadBalancerArn: lbArn,
		SecurityGroups:  []*string{aws.String("sg-bbb"), aws.String("sg-ccc")},
	}, testAccountID)
	require.NoError(t, err)

	// Spinifex ALBs are IPv4-only; "ipv4" is the only accepted value.
	_, err = client.SetIpAddressType(context.Background(), &elbv2.SetIpAddressTypeInput{
		LoadBalancerArn: lbArn,
		IpAddressType:   aws.String("ipv4"),
	}, testAccountID)
	require.NoError(t, err)

	// A dualstack request must be rejected end-to-end.
	_, err = client.SetIpAddressType(context.Background(), &elbv2.SetIpAddressTypeInput{
		LoadBalancerArn: lbArn,
		IpAddressType:   aws.String("dualstack"),
	}, testAccountID)
	require.Error(t, err)

	desc, err := client.DescribeLoadBalancers(context.Background(), &elbv2.DescribeLoadBalancersInput{
		LoadBalancerArns: []*string{lbArn},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, desc.LoadBalancers, 1)
	assert.ElementsMatch(t, []string{"sg-bbb", "sg-ccc"}, aws.StringValueSlice(desc.LoadBalancers[0].SecurityGroups))
	assert.Equal(t, "ipv4", *desc.LoadBalancers[0].IpAddressType)
}
