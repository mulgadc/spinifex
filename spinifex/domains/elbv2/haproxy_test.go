package elbv2

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateHAProxyConfig_SingleListenerAndBackend(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{
		LoadBalancerID: "lb-abc123",
		Name:           "my-alb",
	}

	listeners := []*ListenerRecord{
		{
			ListenerArn:     "arn:aws:elasticloadbalancing:us-east-1:123:listener/app/my-alb/lb-abc123/lst-111",
			LoadBalancerArn: lb.LoadBalancerArn,
			Protocol:        ProtocolHTTP,
			Port:            80,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeForward, TargetGroupArn: "arn:aws:elasticloadbalancing:us-east-1:123:targetgroup/my-tg/tg-222"},
			},
		},
	}

	tgByArn := map[string]*TargetGroupRecord{
		"arn:aws:elasticloadbalancing:us-east-1:123:targetgroup/my-tg/tg-222": {
			TargetGroupArn: "arn:aws:elasticloadbalancing:us-east-1:123:targetgroup/my-tg/tg-222",
			Name:           "my-tg",
			HealthCheck: HealthCheckConfig{
				Path:               "/health",
				Matcher:            "200",
				IntervalSeconds:    30,
				UnhealthyThreshold: 2,
				HealthyThreshold:   5,
			},
			Targets: []Target{
				{Id: "i-aaa111", Port: 8080, PrivateIP: "10.0.1.10", HealthState: TargetHealthHealthy},
				{Id: "i-bbb222", Port: 8080, PrivateIP: "10.0.1.11", HealthState: TargetHealthHealthy},
			},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "10.0.1.5", nil)
	require.NoError(t, err)

	// Verify global section
	assert.Contains(t, config, "stats socket")
	assert.Contains(t, config, "lb-abc123.sock")

	// Verify frontend
	assert.Contains(t, config, "bind *:80")
	assert.Contains(t, config, "default_backend")

	// Verify backend
	// AWS shape: HTTP/1.1, Host is the target IP (plus port when not 80), ELB User-Agent.
	assert.Contains(t, config, "    option httpchk\n"+
		"    http-check send meth GET ver HTTP/1.1"+
		" hdr Host %[bc_dst]%[bc_dst_port,regsub(^,:),regsub(^:80$,)]"+
		" hdr User-Agent ELB-HealthChecker/2.0 uri /health\n"+
		"    http-check expect status 200\n")
	assert.NotContains(t, config, "option httpchk GET")
	assert.Contains(t, config, "10.0.1.10:8080")
	assert.Contains(t, config, "10.0.1.11:8080")
	assert.Contains(t, config, "check inter 30s fall 2 rise 5")
}

// An HTTPS target group (backend-protocol HTTPS, e.g. argocd-server) must
// re-encrypt: the server line carries `check-ssl ssl verify none` so haproxy's
// own check and proxied traffic both speak TLS. Without it the check fails and
// the server is marked DOWN, returning 503.
func TestGenerateHAProxyConfig_HTTPSBackendReencrypts(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-tls"}
	tgArn := "arn:aws:elasticloadbalancing:us-east-1:123:targetgroup/tls-tg/tg-tls"
	listeners := []*ListenerRecord{
		{
			ListenerArn: "arn:lst-tls",
			Protocol:    ProtocolHTTP,
			Port:        80,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeForward, TargetGroupArn: tgArn},
			},
		},
	}
	tgByArn := map[string]*TargetGroupRecord{
		tgArn: {
			TargetGroupArn: tgArn,
			Name:           "tls-tg",
			Protocol:       ProtocolHTTPS,
			HealthCheck:    HealthCheckConfig{Path: "/healthz", Matcher: "200", IntervalSeconds: 10, UnhealthyThreshold: 2, HealthyThreshold: 2},
			Targets: []Target{
				{Id: "i-tls1", Port: 30081, PrivateIP: "10.0.2.10", HealthState: TargetHealthHealthy},
			},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "10.0.2.5", nil)
	require.NoError(t, err)
	assert.Contains(t, config, "10.0.2.10:30081 check check-ssl ssl verify none inter 10s")
	// 443 is the HTTPS default port, so AWS omits it from the Host header.
	assert.Contains(t, config, "hdr Host %[bc_dst]%[bc_dst_port,regsub(^,:),regsub(^:443$,)]")
}

// A '#' starts a comment in haproxy config, so uri must come last on the send
// line: a fragment in the path then only trims the uri, not the headers.
func TestGenerateHAProxyConfig_HealthCheckURIIsLastOnSendLine(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-frag"}
	tgArn := "arn:tg-frag"
	listeners := []*ListenerRecord{
		{ListenerArn: "arn:lst-frag", Port: 80, DefaultActions: []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: tgArn}}},
	}
	hc := DefaultHealthCheck()
	hc.Path = "/healthz?probe=lb#frag"
	tgByArn := map[string]*TargetGroupRecord{
		tgArn: {HealthCheck: hc, Targets: []Target{{Id: "i-f", Port: 80, PrivateIP: "10.0.0.9", HealthState: TargetHealthHealthy}}},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "0.0.0.0", nil)
	require.NoError(t, err)
	assert.Contains(t, config, "hdr User-Agent ELB-HealthChecker/2.0 uri /healthz?probe=lb#frag\n")
}

func TestGenerateHAProxyConfig_MultipleListeners(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-multi"}

	tgArn1 := "arn:tg1"
	tgArn2 := "arn:tg2"

	listeners := []*ListenerRecord{
		{
			ListenerArn: "arn:lst1",
			Port:        80,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeForward, TargetGroupArn: tgArn1},
			},
		},
		{
			ListenerArn: "arn:lst2",
			Port:        8080,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeForward, TargetGroupArn: tgArn2},
			},
		},
	}

	tgByArn := map[string]*TargetGroupRecord{
		tgArn1: {
			HealthCheck: DefaultHealthCheck(),
			Targets:     []Target{{Id: "i-1", Port: 80, PrivateIP: "10.0.0.1", HealthState: TargetHealthHealthy}},
		},
		tgArn2: {
			HealthCheck: DefaultHealthCheck(),
			Targets:     []Target{{Id: "i-2", Port: 9090, PrivateIP: "10.0.0.2", HealthState: TargetHealthHealthy}},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	assert.Contains(t, config, "bind *:80")
	assert.Contains(t, config, "bind *:8080")
	assert.Contains(t, config, "10.0.0.1:80")
	assert.Contains(t, config, "10.0.0.2:9090")
}

func TestGenerateHAProxyConfig_SkipsDrainingTargets(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-drain"}
	tgArn := "arn:tg-drain"

	listeners := []*ListenerRecord{
		{
			ListenerArn:    "arn:lst-drain",
			Port:           80,
			DefaultActions: []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: tgArn}},
		},
	}

	tgByArn := map[string]*TargetGroupRecord{
		tgArn: {
			HealthCheck: DefaultHealthCheck(),
			Targets: []Target{
				{Id: "i-active", Port: 80, PrivateIP: "10.0.0.1", HealthState: TargetHealthHealthy},
				{Id: "i-draining", Port: 80, PrivateIP: "10.0.0.2", HealthState: TargetHealthDraining},
				{Id: "i-no-ip", Port: 80, PrivateIP: "", HealthState: TargetHealthInitial},
			},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	assert.Contains(t, config, "10.0.0.1:80")
	assert.NotContains(t, config, "10.0.0.2") // draining
	assert.NotContains(t, config, "i-no-ip")  // no IP
}

func TestGenerateHAProxyConfig_SharedTargetGroup(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-shared"}
	tgArn := "arn:shared-tg"

	// Two listeners pointing to same TG
	listeners := []*ListenerRecord{
		{ListenerArn: "arn:lst-a", Port: 80, DefaultActions: []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: tgArn}}},
		{ListenerArn: "arn:lst-b", Port: 443, DefaultActions: []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: tgArn}}},
	}

	tgByArn := map[string]*TargetGroupRecord{
		tgArn: {
			HealthCheck: DefaultHealthCheck(),
			Targets:     []Target{{Id: "i-1", Port: 80, PrivateIP: "10.0.0.1", HealthState: TargetHealthHealthy}},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	// Backend should only appear once
	assert.Equal(t, 1, strings.Count(config, "balance roundrobin"))
}

// TestGenerateHAProxyConfig_FixedResponseDefault covers a fixed-response default action
// with host-header rules forwarding to target groups. The generator must synthesize a
// default backend; a dangling `default_backend bk_` makes HAProxy fail to start.
func TestGenerateHAProxyConfig_FixedResponseDefault(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-ingress"}
	listenerArn := "arn:aws:elasticloadbalancing:ap-southeast-2:1:listener/app/wd-ingress/lb-ingress/lst-616760baf6a3031c3"
	appTG := "arn:aws:elasticloadbalancing:ap-southeast-2:1:targetgroup/wd-identity/tg-app1"

	listeners := []*ListenerRecord{
		{
			ListenerArn: listenerArn,
			Port:        80,
			Protocol:    ProtocolHTTP,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeFixedResponse, FixedResponse: &FixedResponseAction{
					StatusCode:  "404",
					ContentType: "text/plain",
					MessageBody: "no route",
				}},
			},
		},
	}

	rulesByListener := map[string][]*RuleRecord{
		listenerArn: {
			{
				RuleID:      "rule1",
				ListenerArn: listenerArn,
				Priority:    1,
				Conditions:  []RuleCondition{{Field: RuleFieldHostHeader, Values: []string{"identity.toc.spinifex.local"}}},
				Actions:     []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: appTG}},
			},
		},
	}

	tgByArn := map[string]*TargetGroupRecord{
		appTG: {
			TargetGroupArn: appTG,
			HealthCheck:    DefaultHealthCheck(),
			Targets:        []Target{{Id: "i-app1", Port: 8080, PrivateIP: "10.42.0.9", HealthState: TargetHealthHealthy}},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, rulesByListener, "10.42.0.13", nil)
	require.NoError(t, err)

	// No dangling default backend.
	assert.NotContains(t, config, "default_backend bk_\n")
	// Synthetic default backend named off the listener ARN, returning the fixed response.
	assert.Contains(t, config, "default_backend bkdefault_lst-616760baf6a3031c3")
	assert.Contains(t, config, "backend bkdefault_lst-616760baf6a3031c3")
	assert.Contains(t, config, `http-request return status 404 content-type 'text/plain' string 'no route'`)
	// Host-header rule still routes to the app backend.
	assert.Contains(t, config, "use_backend bk_tg-app1 if")
	assert.Contains(t, config, "10.42.0.9:8080")
}

// TestGenerateHAProxyConfig_FixedResponseRejectsUnsafeBody falls back to a bare
// status when the body or content-type contains injection bytes.
func TestGenerateHAProxyConfig_FixedResponseRejectsUnsafeBody(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-evil"}
	listeners := []*ListenerRecord{
		{
			ListenerArn: "arn:lst-evil",
			Port:        80,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeFixedResponse, FixedResponse: &FixedResponseAction{
					StatusCode:  "200",
					ContentType: "text/plain",
					MessageBody: "evil\"\n  acl x always_true",
				}},
			},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, nil, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	assert.Contains(t, config, "http-request return status 200")
	assert.NotContains(t, config, "always_true")
	assert.NotContains(t, config, `string 'evil`)
}

// TestGenerateHAProxyConfig_FixedResponseIsLiteral renders the content type and
// body in single quotes, where HAProxy performs no environment expansion, so a
// body referencing the lb-agent's environment is served verbatim.
func TestGenerateHAProxyConfig_FixedResponseIsLiteral(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-env"}
	listeners := []*ListenerRecord{
		{
			ListenerArn: "arn:lst-env",
			Port:        80,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeFixedResponse, FixedResponse: &FixedResponseAction{
					StatusCode:  "200",
					ContentType: "text/plain",
					MessageBody: `sk=${LB_SECRET_KEY} ak=$LB_ACCESS_KEY it's "q" \ #x`,
				}},
			},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, nil, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	assert.Contains(t, config, `http-request return status 200 content-type 'text/plain' string 'sk=${LB_SECRET_KEY} ak=$LB_ACCESS_KEY it'\''s "q" \ #x'`+"\n")
	assert.NotContains(t, config, `"${LB_SECRET_KEY}`)
}

// TestGenerateHAProxyConfig_FixedResponseKeepsStoredTab keeps a stored body with
// a tab, which is literal inside single quotes and rendered before API checks existed.
func TestGenerateHAProxyConfig_FixedResponseKeepsStoredTab(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-tab"}
	listeners := []*ListenerRecord{
		{
			ListenerArn: "arn:lst-tab",
			Port:        80,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeFixedResponse, FixedResponse: &FixedResponseAction{
					StatusCode:  "503",
					ContentType: "text/html",
					MessageBody: "<pre>\tdown</pre>",
				}},
			},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, nil, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	assert.Contains(t, config, "http-request return status 503 content-type 'text/html' string '<pre>\tdown</pre>'\n")
}

// TestGenerateHAProxyConfig_RedirectSchemeDefault renders the canonical
// HTTP→HTTPS redirect (scheme-only change, all other fields default) as a
// `redirect scheme https` directive so HAProxy preserves host/path/query.
func TestGenerateHAProxyConfig_RedirectSchemeDefault(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-redir"}
	listenerArn := "arn:aws:elasticloadbalancing:ap-southeast-2:1:listener/app/r/lb-redir/lst-aa"
	listeners := []*ListenerRecord{
		{
			ListenerArn: listenerArn,
			Port:        80,
			Protocol:    ProtocolHTTP,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeRedirect, Redirect: &RedirectAction{
					Protocol:   "HTTPS",
					Host:       "#{host}",
					Path:       "/#{path}",
					Query:      "#{query}",
					StatusCode: "HTTP_301",
				}},
			},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, nil, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	assert.Contains(t, config, "default_backend bkdefault_lst-aa")
	assert.Contains(t, config, "http-request redirect scheme https code 301")
	assert.NotContains(t, config, "location")
}

// TestGenerateHAProxyConfig_RedirectLocation renders a redirect that changes
// the host as a rebuilt `location` with HAProxy placeholders preserved.
func TestGenerateHAProxyConfig_RedirectLocation(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-redir2"}
	listenerArn := "arn:aws:elasticloadbalancing:ap-southeast-2:1:listener/app/r/lb-redir2/lst-bb"
	listeners := []*ListenerRecord{
		{
			ListenerArn: listenerArn,
			Port:        80,
			Protocol:    ProtocolHTTP,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeRedirect, Redirect: &RedirectAction{
					Protocol:   "HTTPS",
					Host:       "www.example.com",
					Path:       "/#{path}",
					Query:      "#{query}",
					StatusCode: "HTTP_302",
				}},
			},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, nil, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	assert.Contains(t, config, "http-request redirect location https://www.example.com%[path]?%[query] code 302")
}

// TestGenerateHAProxyConfig_RedirectCustomAll exercises the location form with
// a placeholder protocol (resolved from the listener), an explicit port, and a
// custom literal path + query.
func TestGenerateHAProxyConfig_RedirectCustomAll(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-redir3"}
	listenerArn := "arn:aws:elasticloadbalancing:ap-southeast-2:1:listener/app/r/lb-redir3/lst-dd"
	listeners := []*ListenerRecord{
		{
			ListenerArn:  listenerArn,
			Port:         80,
			Protocol:     ProtocolHTTPS,
			Certificates: []ListenerCertificate{{CertificateArn: "c"}},
			DefaultActions: []ListenerAction{
				{Type: ActionTypeRedirect, Redirect: &RedirectAction{
					Protocol:   "#{protocol}",
					Host:       "alt.example.com",
					Port:       "8443",
					Path:       "/moved",
					Query:      "ref=1",
					StatusCode: "HTTP_302",
				}},
			},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, nil, nil, "0.0.0.0", map[string]string{"c": "PEM"})
	require.NoError(t, err)

	assert.Contains(t, config, "http-request redirect location https://alt.example.com:8443/moved?ref=1 code 302")
}

// TestGenerateHAProxyConfig_RedirectRule renders a per-rule redirect action via
// a synthetic backend reached by use_backend.
func TestGenerateHAProxyConfig_RedirectRule(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-rr"}
	listenerArn := "arn:aws:elasticloadbalancing:ap-southeast-2:1:listener/app/r/lb-rr/lst-cc"
	appTG := "arn:aws:elasticloadbalancing:ap-southeast-2:1:targetgroup/app/tg-app"
	listeners := []*ListenerRecord{
		{
			ListenerArn: listenerArn,
			Port:        80,
			Protocol:    ProtocolHTTP,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeForward, TargetGroupArn: appTG},
			},
		},
	}
	rulesByListener := map[string][]*RuleRecord{
		listenerArn: {
			{
				RuleID:      "ruleR",
				ListenerArn: listenerArn,
				Priority:    1,
				Conditions:  []RuleCondition{{Field: RuleFieldPathPattern, Values: []string{"/old/*"}}},
				Actions: []ListenerAction{{Type: ActionTypeRedirect, Redirect: &RedirectAction{
					Protocol:   "HTTPS",
					StatusCode: "HTTP_301",
				}}},
			},
		},
	}
	tgByArn := map[string]*TargetGroupRecord{
		appTG: {TargetGroupArn: appTG, HealthCheck: DefaultHealthCheck()},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, rulesByListener, "0.0.0.0", nil)
	require.NoError(t, err)

	assert.Contains(t, config, "use_backend bkrule_ruleR if")
	assert.Contains(t, config, "backend bkrule_ruleR")
	assert.Contains(t, config, "http-request redirect scheme https code 301")
}

// TestGenerateHAProxyConfig_RedirectRejectsInjection fails the render when a
// redirect field carries HAProxy meta-characters that survived to the store.
func TestGenerateHAProxyConfig_RedirectRejectsInjection(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-evil2"}
	listeners := []*ListenerRecord{
		{
			ListenerArn: "arn:lst-evil2",
			Port:        80,
			Protocol:    ProtocolHTTP,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeRedirect, Redirect: &RedirectAction{
					Host:       "evil\"\n  acl x always_true",
					StatusCode: "HTTP_301",
				}},
			},
		},
	}

	_, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, nil, nil, "0.0.0.0", nil)
	require.Error(t, err)
}

func TestGenerateHAProxyConfig_NoListeners(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-empty"}
	config, _, err := GenerateHAProxyConfigWithCerts(lb, nil, nil, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	// Should still produce a valid config (global + defaults, no frontends/backends)
	assert.Contains(t, config, "global")
	assert.Contains(t, config, "defaults")
	assert.NotContains(t, config, "frontend")
	assert.NotContains(t, config, "backend")
}

func TestSanitizeName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		prefix string
		input  string
		want   string
	}{
		{"bk", "tg-abc123", "bk_tg-abc123"},
		{"ft", "arn:aws:elasticloadbalancing:us-east-1:123:listener/app/my-alb/lb-123/lst-456", "bk" + ""},
		{"srv", "i-abcdef123", "srv_i-abcdef123"},
	}

	// Just verify no panics and reasonable output
	for _, tc := range tests {
		result := sanitizeName(tc.prefix, tc.input)
		assert.True(t, strings.HasPrefix(result, tc.prefix+"_"))
		assert.NotContains(t, result, ":")
		assert.NotContains(t, result, "/")
	}
}

func TestGenerateALBConfig_StillWorks(t *testing.T) {
	t.Parallel()
	// Regression: ALB (no Type set) should still generate HTTP-mode config
	lb := &LoadBalancerRecord{
		LoadBalancerID: "lb-alb-regression",
		Name:           "alb-regression",
		Type:           LoadBalancerTypeApplication,
	}

	tgArn := "arn:tg-alb-reg"
	listeners := []*ListenerRecord{
		{
			ListenerArn: "arn:lst-alb-reg",
			Protocol:    ProtocolHTTP,
			Port:        80,
			DefaultActions: []ListenerAction{
				{Type: ActionTypeForward, TargetGroupArn: tgArn},
			},
		},
	}

	tgByArn := map[string]*TargetGroupRecord{
		tgArn: {
			HealthCheck: HealthCheckConfig{
				Protocol:           ProtocolHTTP,
				Path:               "/health",
				Matcher:            "200",
				IntervalSeconds:    30,
				HealthyThreshold:   5,
				UnhealthyThreshold: 2,
			},
			Targets: []Target{
				{Id: "i-alb1", Port: 80, PrivateIP: "10.0.0.1", HealthState: TargetHealthHealthy},
			},
		},
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	assert.Contains(t, config, "mode http")
	assert.Contains(t, config, "option httplog")
	assert.Contains(t, config, "ver HTTP/1.1 hdr Host %[bc_dst]")
	assert.Contains(t, config, "uri /health\n    http-check expect status 200\n")
	assert.NotContains(t, config, "mode tcp")
	assert.NotContains(t, config, "option tcplog")
}

func albFailoverConfig(t *testing.T, targets ...Target) string {
	t.Helper()
	lb := &LoadBalancerRecord{
		LoadBalancerArn: "arn:aws:elasticloadbalancing:us-east-1:123:loadbalancer/app/my-alb/lb-abc123",
		LoadBalancerID:  "lb-abc123",
		Type:            LoadBalancerTypeApplication,
	}
	tgArn := "arn:aws:elasticloadbalancing:us-east-1:123:targetgroup/my-tg/tg-222"
	listeners := []*ListenerRecord{{
		ListenerArn:     "arn:lst",
		LoadBalancerArn: lb.LoadBalancerArn,
		Protocol:        ProtocolHTTP,
		Port:            80,
		DefaultActions:  []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: tgArn}},
	}}
	tgByArn := map[string]*TargetGroupRecord{tgArn: {
		TargetGroupArn: tgArn,
		HealthCheck:    HealthCheckConfig{Path: "/health", Matcher: "200", IntervalSeconds: 30, UnhealthyThreshold: 2, HealthyThreshold: 5},
		Targets:        targets,
	}}
	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "10.0.1.5", nil)
	require.NoError(t, err)
	return config
}

func TestGenerateHAProxy_FailOpenBackupCopies(t *testing.T) {
	t.Parallel()
	config := albFailoverConfig(t,
		Target{Id: "i-aaa111", Port: 8080, PrivateIP: "10.0.1.10", HealthState: TargetHealthHealthy},
		Target{Id: "i-bbb222", Port: 8080, PrivateIP: "10.0.1.11", HealthState: TargetHealthUnhealthy},
		Target{Id: "i-drain", Port: 8080, PrivateIP: "10.0.1.12", HealthState: TargetHealthDraining},
		Target{Id: "i-noip", Port: 8080, PrivateIP: "", HealthState: TargetHealthHealthy},
	)

	assert.Contains(t, config, "    option allbackups\n")
	// Checked servers are unchanged; the unhealthy one stays so haproxy's own check decides.
	assert.Contains(t, config, "server srv_i-aaa111_8080 10.0.1.10:8080 check inter 30s fall 2 rise 5\n")
	assert.Contains(t, config, "server srv_i-bbb222_8080 10.0.1.11:8080 check inter 30s fall 2 rise 5\n")
	// Backup copies: same address, distinct name, no check.
	assert.Contains(t, config, "server srv_i-aaa111_8080.fo 10.0.1.10:8080 backup\n")
	assert.Contains(t, config, "server srv_i-bbb222_8080.fo 10.0.1.11:8080 backup\n")
	// Draining and IP-less targets get neither a server nor a copy.
	assert.NotContains(t, config, "10.0.1.12")
	assert.NotContains(t, config, "srv_i-noip")
}

func TestGenerateHAProxy_BackupCopyKeepsTLSToHTTPSTargets(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-abc123", Type: LoadBalancerTypeApplication}
	tgArn := "arn:tg-https"
	listeners := []*ListenerRecord{{
		ListenerArn: "arn:lst", Protocol: ProtocolHTTP, Port: 80,
		DefaultActions: []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: tgArn}},
	}}
	tgByArn := map[string]*TargetGroupRecord{tgArn: {
		TargetGroupArn: tgArn,
		Protocol:       ProtocolHTTPS,
		HealthCheck:    HealthCheckConfig{Path: "/", Matcher: "200", IntervalSeconds: 30, UnhealthyThreshold: 2, HealthyThreshold: 2},
		Targets:        []Target{{Id: "i-1", Port: 8443, PrivateIP: "10.0.1.10", HealthState: TargetHealthHealthy}},
	}}
	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "10.0.1.5", nil)
	require.NoError(t, err)
	assert.Contains(t, config, "server srv_i-1_8443.fo 10.0.1.10:8443 backup ssl verify none\n")
}

func TestGenerateHAProxy_NoServersNoAllBackups(t *testing.T) {
	t.Parallel()
	config := albFailoverConfig(t, Target{Id: "i-drain", Port: 8080, PrivateIP: "10.0.1.12", HealthState: TargetHealthDraining})
	assert.NotContains(t, config, "allbackups")
}

// TestGenerateHAProxyConfig_HealthCheckTimings renders the check timings of a
// target group: the AWS defaults, custom values, the default timeout for a
// record stored without one, and no check timeout where a check could then
// last longer than the interval.
func TestGenerateHAProxyConfig_HealthCheckTimings(t *testing.T) {
	t.Parallel()
	custom := HealthCheckConfig{Path: "/", Matcher: "200", IntervalSeconds: 10, TimeoutSeconds: 3, HealthyThreshold: 4, UnhealthyThreshold: 3}
	long := custom
	long.TimeoutSeconds = 120
	unset := custom
	unset.TimeoutSeconds = 0
	tight := custom
	tight.IntervalSeconds, tight.TimeoutSeconds = 6, 5
	for name, c := range map[string]struct {
		hc      HealthCheckConfig
		timeout string
		server  string
	}{
		"defaults":           {DefaultHealthCheck(), "timeout check 5s", " check inter 30s fall 2 rise 5\n"},
		"custom":             {custom, "timeout check 3s", " check inter 10s fall 3 rise 4\n"},
		"timeout unset":      {unset, "timeout check 5s", " check inter 10s fall 3 rise 4\n"},
		"longer than inter":  {long, "", " check inter 10s fall 3 rise 4\n"},
		"connect plus check": {tight, "", " check inter 6s fall 3 rise 4\n"},
	} {
		tgArn := "arn:aws:elasticloadbalancing:us-east-1:123:targetgroup/t-tg/tg-t"
		listeners := []*ListenerRecord{{
			ListenerArn: "arn:lst-t", Protocol: ProtocolHTTP, Port: 80,
			DefaultActions: []ListenerAction{{Type: ActionTypeForward, TargetGroupArn: tgArn}},
		}}
		tgByArn := map[string]*TargetGroupRecord{tgArn: {
			TargetGroupArn: tgArn, Name: "t-tg", HealthCheck: c.hc,
			Targets: []Target{{Id: "i-a", Port: 8080, PrivateIP: "10.0.1.10", HealthState: TargetHealthHealthy}},
		}}
		config, _, err := GenerateHAProxyConfigWithCerts(&LoadBalancerRecord{LoadBalancerID: "lb-t"}, listeners, tgByArn, nil, "10.0.1.5", nil)
		require.NoError(t, err, name)
		assert.Contains(t, config, fmt.Sprintf("    timeout connect %ds\n", haproxyConnectTimeout), name)
		if c.timeout == "" {
			assert.NotContains(t, config, "timeout check", name)
			assert.Contains(t, config, "    balance roundrobin\n    option httpchk\n", name)
		} else {
			assert.Contains(t, config, "    balance roundrobin\n    "+c.timeout+"\n    option httpchk\n", name)
			assert.Equal(t, 1, strings.Count(config, "timeout check"), name)
		}
		assert.Contains(t, config, "server srv_i-a_8080 10.0.1.10:8080"+c.server, name)
	}
}
