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

func TestCreateRule_InputValidation(t *testing.T) {
	t.Parallel()
	env := newRuleTestEnv(t, "cr-val")

	cases := []struct {
		name  string
		input *elbv2.CreateRuleInput
		want  string
	}{
		{"nil input", nil, "MissingParameter"},
		{"missing listener arn", &elbv2.CreateRuleInput{Priority: aws.Int64(1)}, "MissingParameter"},
		{"missing priority", &elbv2.CreateRuleInput{ListenerArn: aws.String(env.listenerArn)}, "MissingParameter"},
		{"unknown listener", &elbv2.CreateRuleInput{ListenerArn: aws.String("arn:does-not-exist"), Priority: aws.Int64(1)}, "ListenerNotFound"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := env.svc.CreateRule(context.Background(), tc.input, testAccountID)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestCreateRule_WrongAccount(t *testing.T) {
	t.Parallel()
	env := newRuleTestEnv(t, "cr-acct")
	_, err := env.svc.CreateRule(context.Background(), &elbv2.CreateRuleInput{
		ListenerArn: aws.String(env.listenerArn),
		Priority:    aws.Int64(1),
		Conditions:  []*elbv2.RuleCondition{{Field: aws.String("path-pattern"), Values: aws.StringSlice([]string{"/a"})}},
		Actions:     []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: aws.String(env.tgAltArn)}},
	}, "other-account")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ListenerNotFound")
}

func TestCreateRule_NLBListenerRejected(t *testing.T) {
	t.Parallel()
	svc := setupTestService(t)
	lb, err := svc.CreateLoadBalancer(context.Background(), &elbv2.CreateLoadBalancerInput{
		Name: aws.String("cr-nlb"),
		Type: aws.String("network"),
	}, testAccountID)
	require.NoError(t, err)
	tg, err := svc.CreateTargetGroup(context.Background(), &elbv2.CreateTargetGroupInput{
		Name:     aws.String("cr-nlb-tg"),
		Protocol: aws.String(elbv2.ProtocolEnumTcp),
		Port:     aws.Int64(5432),
	}, testAccountID)
	require.NoError(t, err)
	lst, err := svc.CreateListener(context.Background(), &elbv2.CreateListenerInput{
		LoadBalancerArn: lb.LoadBalancers[0].LoadBalancerArn,
		Protocol:        aws.String(elbv2.ProtocolEnumTcp),
		Port:            aws.Int64(5432),
		DefaultActions:  []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: tg.TargetGroups[0].TargetGroupArn}},
	}, testAccountID)
	require.NoError(t, err)

	_, err = svc.CreateRule(context.Background(), &elbv2.CreateRuleInput{
		ListenerArn: lst.Listeners[0].ListenerArn,
		Priority:    aws.Int64(1),
		Conditions:  []*elbv2.RuleCondition{{Field: aws.String("path-pattern"), Values: aws.StringSlice([]string{"/a"})}},
		Actions:     []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: tg.TargetGroups[0].TargetGroupArn}},
	}, testAccountID)
	assert.EqualError(t, err, "Rules are unsupported for non-dualstack network load balancer listeners: "+awserrors.ErrorValidationError)

	rules, err := svc.store.ListRulesByListener(t.Context(), *lst.Listeners[0].ListenerArn)
	require.NoError(t, err)
	assert.Empty(t, rules)
}

func TestModifyRule_InputValidation(t *testing.T) {
	t.Parallel()
	env := newRuleTestEnv(t, "mod-val")
	_, err := env.svc.ModifyRule(context.Background(), nil, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")

	_, err = env.svc.ModifyRule(context.Background(), &elbv2.ModifyRuleInput{RuleArn: aws.String("")}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")

	_, err = env.svc.ModifyRule(context.Background(), &elbv2.ModifyRuleInput{RuleArn: aws.String("arn:nope")}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RuleNotFound")
}

func TestModifyRule_RewriteActions(t *testing.T) {
	t.Parallel()
	env := newRuleTestEnv(t, "mod-act")
	cr, err := env.svc.CreateRule(context.Background(), &elbv2.CreateRuleInput{
		ListenerArn: aws.String(env.listenerArn),
		Priority:    aws.Int64(5),
		Conditions:  []*elbv2.RuleCondition{{Field: aws.String("path-pattern"), Values: aws.StringSlice([]string{"/a"})}},
		Actions:     []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: aws.String(env.tgAltArn)}},
	}, testAccountID)
	require.NoError(t, err)

	out, err := env.svc.ModifyRule(context.Background(), &elbv2.ModifyRuleInput{
		RuleArn: cr.Rules[0].RuleArn,
		Actions: []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: aws.String(env.tgArn)}},
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, env.tgArn, *out.Rules[0].Actions[0].TargetGroupArn)
}

func TestDeleteRule_InputValidation(t *testing.T) {
	t.Parallel()
	env := newRuleTestEnv(t, "del-val")
	_, err := env.svc.DeleteRule(context.Background(), nil, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")

	_, err = env.svc.DeleteRule(context.Background(), &elbv2.DeleteRuleInput{RuleArn: aws.String("")}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")

	// AWS ELBv2 delete is idempotent: absent rule -> success, not NotFound.
	out, err := env.svc.DeleteRule(context.Background(), &elbv2.DeleteRuleInput{RuleArn: aws.String("arn:none")}, testAccountID)
	require.NoError(t, err)
	assert.NotNil(t, out)
}

func TestDeleteRule_DefaultRuleRefused(t *testing.T) {
	t.Parallel()
	env := newRuleTestEnv(t, "del-default")
	ruleArn, err := defaultRuleArn(env.listenerArn)
	require.NoError(t, err)

	_, err = env.svc.DeleteRule(context.Background(), &elbv2.DeleteRuleInput{RuleArn: aws.String(ruleArn)}, testAccountID)
	assert.EqualError(t, err, "Default rule '"+ruleArn+"' cannot be deleted: "+awserrors.ErrorOperationNotPermitted)

	// Another account's default rule stays on the idempotent absent-rule path.
	_, err = env.svc.DeleteRule(context.Background(), &elbv2.DeleteRuleInput{RuleArn: aws.String(ruleArn)}, "other-account")
	require.NoError(t, err)
}

func TestDescribeRules_InputValidation(t *testing.T) {
	t.Parallel()
	env := newRuleTestEnv(t, "desc-val")
	_, err := env.svc.DescribeRules(context.Background(), nil, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")

	_, err = env.svc.DescribeRules(context.Background(), &elbv2.DescribeRulesInput{}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")
}

func TestDescribeRules_ByRuleArns(t *testing.T) {
	t.Parallel()
	env := newRuleTestEnv(t, "desc-arns")
	cr, err := env.svc.CreateRule(context.Background(), &elbv2.CreateRuleInput{
		ListenerArn: aws.String(env.listenerArn),
		Priority:    aws.Int64(1),
		Conditions:  []*elbv2.RuleCondition{{Field: aws.String("path-pattern"), Values: aws.StringSlice([]string{"/a"})}},
		Actions:     []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: aws.String(env.tgAltArn)}},
	}, testAccountID)
	require.NoError(t, err)

	out, err := env.svc.DescribeRules(context.Background(), &elbv2.DescribeRulesInput{
		RuleArns: []*string{cr.Rules[0].RuleArn},
	}, testAccountID)
	require.NoError(t, err)
	require.Len(t, out.Rules, 1)
	assert.Equal(t, *cr.Rules[0].RuleArn, *out.Rules[0].RuleArn)

	_, err = env.svc.DescribeRules(context.Background(), &elbv2.DescribeRulesInput{
		RuleArns: []*string{aws.String("arn:nope")},
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RuleNotFound")
}

func TestSetRulePriorities_InputValidation(t *testing.T) {
	t.Parallel()
	env := newRuleTestEnv(t, "spri-val")
	_, err := env.svc.SetRulePriorities(context.Background(), nil, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")

	_, err = env.svc.SetRulePriorities(context.Background(), &elbv2.SetRulePrioritiesInput{}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")

	_, err = env.svc.SetRulePriorities(context.Background(), &elbv2.SetRulePrioritiesInput{
		RulePriorities: []*elbv2.RulePriorityPair{nil},
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")
}

func TestSetRulePriorities_InvalidPriority(t *testing.T) {
	t.Parallel()
	env := newRuleTestEnv(t, "spri-bad")
	cr, _ := env.svc.CreateRule(context.Background(), &elbv2.CreateRuleInput{
		ListenerArn: aws.String(env.listenerArn),
		Priority:    aws.Int64(1),
		Conditions:  []*elbv2.RuleCondition{{Field: aws.String("path-pattern"), Values: aws.StringSlice([]string{"/a"})}},
		Actions:     []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: aws.String(env.tgAltArn)}},
	}, testAccountID)

	_, err := env.svc.SetRulePriorities(context.Background(), &elbv2.SetRulePrioritiesInput{
		RulePriorities: []*elbv2.RulePriorityPair{
			{RuleArn: cr.Rules[0].RuleArn, Priority: aws.Int64(0)},
		},
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "InvalidRulePriority")

	_, err = env.svc.SetRulePriorities(context.Background(), &elbv2.SetRulePrioritiesInput{
		RulePriorities: []*elbv2.RulePriorityPair{
			{RuleArn: aws.String("arn:none"), Priority: aws.Int64(1)},
		},
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RuleNotFound")
}

func TestValidateConditions_TooMany(t *testing.T) {
	t.Parallel()
	in := make([]*elbv2.RuleCondition, MaxConditionsPerRule+1)
	for i := range in {
		in[i] = &elbv2.RuleCondition{Field: aws.String("path-pattern"), Values: aws.StringSlice([]string{"/a"})}
	}
	_, err := validateAndConvertConditions(in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "InvalidParameterValue")
}

func TestValidateConditions_Empty(t *testing.T) {
	t.Parallel()
	_, err := validateAndConvertConditions(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")

	_, err = validateAndConvertConditions([]*elbv2.RuleCondition{nil})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")
}

func TestValidateConditions_InvalidField(t *testing.T) {
	t.Parallel()
	_, err := validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("unknown-field"), Values: aws.StringSlice([]string{"x"})},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "InvalidParameterValue")
}

func TestValidateConditions_HTTPHeader(t *testing.T) {
	t.Parallel()
	// Missing HttpHeaderConfig.
	_, err := validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("http-header")},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")

	// Empty name.
	_, err = validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("http-header"), HttpHeaderConfig: &elbv2.HttpHeaderConditionConfig{HttpHeaderName: aws.String(""), Values: aws.StringSlice([]string{"v"})}},
	})
	require.Error(t, err)

	// Invalid value (control byte).
	_, err = validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("http-header"), HttpHeaderConfig: &elbv2.HttpHeaderConditionConfig{HttpHeaderName: aws.String("X-Test"), Values: aws.StringSlice([]string{"bad\x01value"})}},
	})
	require.Error(t, err)

	// Valid.
	out, err := validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("http-header"), HttpHeaderConfig: &elbv2.HttpHeaderConditionConfig{HttpHeaderName: aws.String("X-Test"), Values: aws.StringSlice([]string{"yes"})}},
	})
	require.NoError(t, err)
	assert.Equal(t, "X-Test", out[0].HTTPHeaderName)
}

func TestValidateConditions_Method(t *testing.T) {
	t.Parallel()
	_, err := validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("http-request-method")},
	})
	require.Error(t, err)

	_, err = validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("http-request-method"), HttpRequestMethodConfig: &elbv2.HttpRequestMethodConditionConfig{Values: aws.StringSlice([]string{"BREW"})}},
	})
	require.Error(t, err)

	out, err := validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("http-request-method"), HttpRequestMethodConfig: &elbv2.HttpRequestMethodConditionConfig{Values: aws.StringSlice([]string{"POST"})}},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"POST"}, out[0].Values)
}

func TestValidateConditions_QueryString(t *testing.T) {
	t.Parallel()
	_, err := validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("query-string")},
	})
	require.Error(t, err)

	_, err = validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("query-string"), QueryStringConfig: &elbv2.QueryStringConditionConfig{Values: []*elbv2.QueryStringKeyValuePair{{Key: aws.String("k")}}}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MissingParameter")

	out, err := validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("query-string"), QueryStringConfig: &elbv2.QueryStringConditionConfig{Values: []*elbv2.QueryStringKeyValuePair{
			{Key: aws.String("k"), Value: aws.String("v")},
			{Value: aws.String("just-value")},
		}}},
	})
	require.NoError(t, err)
	require.Len(t, out[0].QueryStringKVs, 2)
	assert.Equal(t, "k", out[0].QueryStringKVs[0].Key)
	assert.Empty(t, out[0].QueryStringKVs[1].Key)
}

func TestValidateConditions_SourceIP(t *testing.T) {
	t.Parallel()
	_, err := validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("source-ip")},
	})
	require.Error(t, err)

	_, err = validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("source-ip"), SourceIpConfig: &elbv2.SourceIpConditionConfig{Values: aws.StringSlice([]string{"not-a-cidr"})}},
	})
	require.Error(t, err)

	out, err := validateAndConvertConditions([]*elbv2.RuleCondition{
		{Field: aws.String("source-ip"), SourceIpConfig: &elbv2.SourceIpConditionConfig{Values: aws.StringSlice([]string{"10.0.0.0/8"})}},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.0/8"}, out[0].Values)
}

func TestWildcardMatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in       string
		wantFlag string
		wantLit  string
	}{
		{"/api", "str", "/api"},
		{"/api*", "beg", "/api"},
		{"*.example.com", "end", ".example.com"},
		{"*foo*", "sub", "foo"},
		{"a?b", "sub", "a?b"},
		{"*", "sub", ""},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			t.Parallel()
			flag, lit := wildcardMatch(tc.in)
			assert.Equal(t, tc.wantFlag, flag)
			assert.Equal(t, tc.wantLit, lit)
		})
	}
}

func TestValidateRenderSafe(t *testing.T) {
	t.Parallel()
	require.NoError(t, validateRenderSafe("/api/v1"))
	for _, bad := range []string{"", "a b", "a\tb", "a\nb", "a\rb", "a#b", `a"b`} {
		err := validateRenderSafe(bad)
		require.Errorf(t, err, "expected reject %q", bad)
	}
}

// TestHAProxyRender_AllConditionFields exercises every supported field-type
// ACL emission path in one render. Each rule uses a distinct backend so the
// match expressions can be located in the generated config.
func TestHAProxyRender_AllConditionFields(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb1", LoadBalancerArn: "arn:lb1", Type: LoadBalancerTypeApplication}
	listener := &ListenerRecord{
		ListenerArn: "arn:lst1", ListenerID: "lst1", LoadBalancerArn: "arn:lb1",
		Protocol: ProtocolHTTP, Port: 80,
		DefaultActions: []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: "arn:aws:elbv2:tg/default"}},
	}
	mkTG := func(arn, name string) *TargetGroupRecord {
		return &TargetGroupRecord{Name: name, TargetGroupArn: arn, Protocol: ProtocolHTTP, HealthCheck: HealthCheckConfig{Path: "/", Matcher: "200", IntervalSeconds: 30, UnhealthyThreshold: 2, HealthyThreshold: 5}}
	}
	tgByArn := map[string]*TargetGroupRecord{
		"arn:aws:elbv2:tg/default": mkTG("arn:aws:elbv2:tg/default", "default"),
		"arn:aws:elbv2:tg/h":       mkTG("arn:aws:elbv2:tg/h", "h"),
		"arn:aws:elbv2:tg/m":       mkTG("arn:aws:elbv2:tg/m", "m"),
		"arn:aws:elbv2:tg/q":       mkTG("arn:aws:elbv2:tg/q", "q"),
		"arn:aws:elbv2:tg/ip":      mkTG("arn:aws:elbv2:tg/ip", "ip"),
	}
	rules := []*RuleRecord{
		{RuleArn: "arn:r-h", RuleID: "rh", ListenerArn: "arn:lst1", Priority: 1,
			Conditions: []RuleCondition{{Field: RuleFieldHTTPHeader, HTTPHeaderName: "X-Color", Values: []string{"red", "blue"}}},
			Actions:    []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: "arn:aws:elbv2:tg/h"}}},
		{RuleArn: "arn:r-m", RuleID: "rm", ListenerArn: "arn:lst1", Priority: 2,
			Conditions: []RuleCondition{{Field: RuleFieldHTTPRequestMethod, Values: []string{"POST", "PUT"}}},
			Actions:    []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: "arn:aws:elbv2:tg/m"}}},
		{RuleArn: "arn:r-q", RuleID: "rq", ListenerArn: "arn:lst1", Priority: 3,
			Conditions: []RuleCondition{{Field: RuleFieldQueryString, QueryStringKVs: []RuleQueryStringKV{{Key: "lang", Value: "en"}, {Value: "trace"}}}},
			Actions:    []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: "arn:aws:elbv2:tg/q"}}},
		{RuleArn: "arn:r-ip", RuleID: "rip", ListenerArn: "arn:lst1", Priority: 4,
			Conditions: []RuleCondition{{Field: RuleFieldSourceIP, Values: []string{"10.0.0.0/8"}}},
			Actions:    []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: "arn:aws:elbv2:tg/ip"}}},
	}

	cfg, _, err := GenerateHAProxyConfigWithCerts(lb, []*ListenerRecord{listener}, tgByArn,
		map[string][]*RuleRecord{"arn:lst1": rules}, "0.0.0.0", nil)
	require.NoError(t, err)

	for _, want := range []string{
		"hdr(X-Color) -i -m str red",
		"hdr(X-Color) -i -m str blue",
		"method POST",
		"method PUT",
		"urlp(lang) -m str en",
		"url_sub trace",
		"src 10.0.0.0/8",
		"use_backend bk_h if",
		"use_backend bk_m if",
		"use_backend bk_q if",
		"use_backend bk_ip if",
	} {
		assert.Containsf(t, cfg, want, "expected %q in config; got:\n%s", want, cfg)
	}
}

func TestHAProxyRender_UnsupportedField(t *testing.T) {
	t.Parallel()
	_, err := buildHAProxyACLExprs(RuleCondition{Field: "nonsense", Values: []string{"x"}})
	require.Error(t, err)
}

func TestBuildHAProxyRule_RoutesToBackend(t *testing.T) {
	t.Parallel()
	rule, err := buildHAProxyRule(&RuleRecord{
		RuleID:     "r1",
		Conditions: []RuleCondition{{Field: RuleFieldPathPattern, Values: []string{"/a"}}},
	}, "bk_target")
	require.NoError(t, err)
	assert.Equal(t, "bk_target", rule.Backend)
}

func TestRegisterRuleBackend_RejectsUnknownAction(t *testing.T) {
	t.Parallel()
	noopBackend := func(string) {}
	noopFixed := func(string, *FixedResponseAction) {}
	noopRedirect := func(string, *HAProxyRedirect) {}
	_, err := registerRuleBackend(&RuleRecord{
		RuleID:  "r1",
		Actions: []ListenerAction{{Type: "authenticate-cognito"}},
	}, &ListenerRecord{Protocol: ProtocolHTTP}, noopBackend, noopFixed, noopRedirect)
	require.Error(t, err)
}

// TestTargetGroupsForLB_IncludesRuleTGs guards against the rule-TG visibility bug:
// without rule-action enumeration, the health checker never resolves rule-only TGs
// and they time out at 0/1 healthy (TargetGroupsForLB walked only DefaultActions).
func TestTargetGroupsForLB_IncludesRuleTGs(t *testing.T) {
	t.Parallel()
	env := newRuleTestEnv(t, "tgs-rule")
	_, err := env.svc.CreateRule(context.Background(), &elbv2.CreateRuleInput{
		ListenerArn: aws.String(env.listenerArn),
		Priority:    aws.Int64(1),
		Conditions:  []*elbv2.RuleCondition{{Field: aws.String("path-pattern"), Values: aws.StringSlice([]string{"/a"})}},
		Actions:     []*elbv2.Action{{Type: aws.String("forward"), TargetGroupArn: aws.String(env.tgAltArn)}},
	}, testAccountID)
	require.NoError(t, err)

	lb, err := env.svc.store.GetLoadBalancerByArn(t.Context(), env.lbArn)
	require.NoError(t, err)
	require.NotNil(t, lb)

	_, tgs, err := env.svc.store.TargetGroupsForLB(t.Context(), lb.LoadBalancerID)
	require.NoError(t, err)

	arns := make(map[string]bool, len(tgs))
	for _, tg := range tgs {
		arns[tg.TargetGroupArn] = true
	}
	assert.Truef(t, arns[env.tgArn], "default TG missing: have %v", arns)
	assert.Truef(t, arns[env.tgAltArn], "rule TG missing: have %v", arns)
}
