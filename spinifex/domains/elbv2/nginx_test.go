package elbv2

import (
	"strings"
	"testing"

	lbagent "github.com/mulgadc/spinifex/spinifex/agents/elbv2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func nlbHealthCheck() HealthCheckConfig {
	return HealthCheckConfig{
		Protocol:           ProtocolTCP,
		Port:               "traffic-port",
		IntervalSeconds:    30,
		TimeoutSeconds:     10,
		HealthyThreshold:   3,
		UnhealthyThreshold: 3,
	}
}

func tcpListener(arn, listenerID, protocol string, port int64, tgArn string) *ListenerRecord {
	return &ListenerRecord{
		ListenerArn: arn,
		ListenerID:  listenerID,
		Protocol:    protocol,
		Port:        port,
		DefaultActions: []ListenerAction{
			{Type: ActionTypeForward, TargetGroupArn: tgArn},
		},
	}
}

func nlbTG(arn string, targets ...Target) *TargetGroupRecord {
	return &TargetGroupRecord{
		TargetGroupArn: arn,
		Protocol:       ProtocolTCP,
		HealthCheck:    nlbHealthCheck(),
		Targets:        targets,
	}
}

func TestGenerateNLBStream_TCP(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-tcp", Type: LoadBalancerTypeNetwork}
	tgArn := "arn:aws:elasticloadbalancing:us-east-1:1:targetgroup/db/tg-db"
	listeners := []*ListenerRecord{tcpListener("arn:lst-tcp", "lst-tcp", ProtocolTCP, 5432, tgArn)}
	tgByArn := map[string]*TargetGroupRecord{
		tgArn: nlbTG(tgArn,
			Target{Id: "i-1", Port: 5432, PrivateIP: "10.0.1.10", HealthState: TargetHealthHealthy},
			Target{Id: "i-2", Port: 5432, PrivateIP: "10.0.1.11", HealthState: TargetHealthHealthy},
		),
	}

	config, certs, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "10.0.1.5", nil)
	require.NoError(t, err)
	assert.Empty(t, certs)

	assert.Contains(t, config, "load_module /usr/lib/nginx/modules/ngx_stream_module.so;") // stream is a separate Alpine module
	assert.Contains(t, config, "stream {")
	assert.NotContains(t, config, "mode tcp") // not HAProxy
	assert.Contains(t, config, "listen 5432;")
	assert.NotContains(t, config, "listen 5432 udp")
	assert.Contains(t, config, "server 10.0.1.10:5432 max_fails=3 fail_timeout=30s;")
	assert.Contains(t, config, "server 10.0.1.11:5432 max_fails=3 fail_timeout=30s;")
	assert.Contains(t, config, "proxy_pass us_tg-db;")
	assert.Contains(t, config, "proxy_half_close on;", "a client's half-close must not drop the reply")
}

func TestGenerateNLBStream_UDP(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-udp", Type: LoadBalancerTypeNetwork}
	tgArn := "arn:tg-dns"
	listeners := []*ListenerRecord{tcpListener("arn:lst-udp", "lst-udp", ProtocolUDP, 53, tgArn)}
	tgByArn := map[string]*TargetGroupRecord{
		tgArn: nlbTG(tgArn, Target{Id: "i-dns", Port: 53, PrivateIP: "10.0.2.10", HealthState: TargetHealthHealthy}),
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "10.0.2.1", nil)
	require.NoError(t, err)

	assert.Contains(t, config, "listen 53 udp;")
	assert.Contains(t, config, "proxy_responses 1;")
	assert.NotContains(t, config, "proxy_half_close")
	assert.Contains(t, config, "10.0.2.10:53")
}

func TestGenerateNLBStream_TLS(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-tls", Type: LoadBalancerTypeNetwork}
	tgArn := "arn:tg-tls"
	lst := tcpListener("arn:lst-tls", "lst-tls", ProtocolTLS, 443, tgArn)
	lst.Certificates = []ListenerCertificate{{CertificateArn: "arn:cert-1", IsDefault: true}}
	tgByArn := map[string]*TargetGroupRecord{
		tgArn: nlbTG(tgArn, Target{Id: "i-tls", Port: 8443, PrivateIP: "10.0.3.10", HealthState: TargetHealthHealthy}),
	}
	certPEM := map[string]string{"arn:cert-1": "LEAF\nCHAIN\nKEY\n"}

	config, certs, err := GenerateHAProxyConfigWithCerts(lb, []*ListenerRecord{lst}, tgByArn, nil, "10.0.3.1", certPEM)
	require.NoError(t, err)

	wantPath := "/etc/nginx/certs/lb-tls-lst-tls.pem"
	assert.Contains(t, config, "listen 443 ssl;")
	assert.Contains(t, config, "ssl_certificate "+wantPath+";")
	assert.Contains(t, config, "ssl_certificate_key "+wantPath+";")
	assert.NotContains(t, config, "proxy_half_close")
	require.Contains(t, certs, wantPath)
	assert.Equal(t, "LEAF\nCHAIN\nKEY\n", certs[wantPath])
}

func TestGenerateNLBStream_TCPUDP(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-both", Type: LoadBalancerTypeNetwork}
	tgArn := "arn:tg-both"
	listeners := []*ListenerRecord{tcpListener("arn:lst-both", "lst-both", ProtocolTCPUDP, 5000, tgArn)}
	tgByArn := map[string]*TargetGroupRecord{
		tgArn: nlbTG(tgArn, Target{Id: "i-both", Port: 5000, PrivateIP: "10.0.4.10", HealthState: TargetHealthHealthy}),
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "10.0.4.1", nil)
	require.NoError(t, err)

	// Two server blocks on the same port: one TCP, one UDP.
	assert.Contains(t, config, "listen 5000;")
	assert.Contains(t, config, "listen 5000 udp;")
	blocks := strings.Split(config, "listen 5000")
	require.Len(t, blocks, 3)
	assert.Contains(t, blocks[1], "proxy_half_close on;", "the TCP block")
	assert.True(t, strings.HasPrefix(blocks[2], " udp;"), "the second block is UDP")
	assert.NotContains(t, blocks[2], "proxy_half_close", "the UDP block")
}

func TestGenerateNLBStream_SkipsDrainingAndNoIP(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-drain", Type: LoadBalancerTypeNetwork}
	tgArn := "arn:tg-drain"
	listeners := []*ListenerRecord{tcpListener("arn:lst-drain", "lst-drain", ProtocolTCP, 3306, tgArn)}
	tgByArn := map[string]*TargetGroupRecord{
		tgArn: nlbTG(tgArn,
			Target{Id: "i-active", Port: 3306, PrivateIP: "10.0.0.1", HealthState: TargetHealthHealthy},
			Target{Id: "i-drain", Port: 3306, PrivateIP: "10.0.0.2", HealthState: TargetHealthDraining},
			Target{Id: "i-no-ip", Port: 3306, PrivateIP: "", HealthState: TargetHealthInitial},
		),
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	assert.Contains(t, config, "10.0.0.1:3306")
	assert.NotContains(t, config, "10.0.0.2")
}

func TestGenerateNLBStream_EmptyUpstreamPlaceholder(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-empty", Type: LoadBalancerTypeNetwork}
	tgArn := "arn:tg-empty"
	listeners := []*ListenerRecord{tcpListener("arn:lst-empty", "lst-empty", ProtocolTCP, 80, tgArn)}
	tgByArn := map[string]*TargetGroupRecord{tgArn: nlbTG(tgArn)}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "0.0.0.0", nil)
	require.NoError(t, err)

	// nginx requires >=1 server per upstream; an empty TG renders a down placeholder.
	assert.Contains(t, config, "server 127.0.0.1:1 down;")
}

func TestBuildNLBHealthTargets_Resolution(t *testing.T) {
	t.Parallel()
	tgArn := "arn:aws:elasticloadbalancing:us-east-1:1:targetgroup/db/tg-db"
	tgByArn := map[string]*TargetGroupRecord{
		tgArn: nlbTG(tgArn,
			Target{Id: "i-2", Port: 5432, PrivateIP: "10.0.1.11", HealthState: TargetHealthHealthy},
			Target{Id: "i-1", Port: 5432, PrivateIP: "10.0.1.10", HealthState: TargetHealthHealthy},
			Target{Id: "i-drain", Port: 5432, PrivateIP: "10.0.1.12", HealthState: TargetHealthDraining},
			Target{Id: "i-no-ip", Port: 5432, PrivateIP: "", HealthState: TargetHealthInitial},
		),
	}

	got := buildNLBHealthTargets(tgByArn)
	require.Len(t, got, 2) // draining + no-IP excluded

	// Sorted by server name for deterministic delivery.
	assert.Equal(t, "srv_i-1_5432", got[0].ServerName)
	assert.Equal(t, "srv_i-2_5432", got[1].ServerName)
	assert.Equal(t, "10.0.1.10:5432", got[0].Address) // traffic-port -> target port
	assert.Equal(t, ProtocolTCP, got[0].Protocol)
}

func TestBuildNLBHealthTargets_ExplicitHCPortAndHTTP(t *testing.T) {
	t.Parallel()
	tgArn := "arn:tg-http"
	tg := nlbTG(tgArn, Target{Id: "i-1", Port: 8080, PrivateIP: "10.0.0.9", HealthState: TargetHealthHealthy})
	tg.HealthCheck.Protocol = ProtocolHTTP
	tg.HealthCheck.Port = "9000"
	tg.HealthCheck.Path = "/healthz"
	tg.HealthCheck.Matcher = "200"
	tgByArn := map[string]*TargetGroupRecord{tgArn: tg}

	got := buildNLBHealthTargets(tgByArn)
	require.Len(t, got, 1)
	assert.Equal(t, "10.0.0.9:9000", got[0].Address) // explicit numeric HC port wins
	assert.Equal(t, ProtocolHTTP, got[0].Protocol)
	assert.Equal(t, "/healthz", got[0].Path)
	assert.Empty(t, got[0].Matcher, "an NLB probe keeps the below-400 rule")

	tg.Protocol = ProtocolGENEVE
	got = buildNLBHealthTargets(tgByArn)
	require.Len(t, got, 1)
	assert.Equal(t, "200", got[0].Matcher)
}

// tlsListenerWithCerts is a TLS NLB listener whose first certificate is the
// default and the rest are SNI extras, matching AddListenerCertificates.
func tlsListenerWithCerts(listenerID, tgArn string, certArns ...string) *ListenerRecord {
	lst := tcpListener("arn:"+listenerID, listenerID, ProtocolTLS, 443, tgArn)
	for i, arn := range certArns {
		lst.Certificates = append(lst.Certificates, ListenerCertificate{CertificateArn: arn, IsDefault: i == 0})
	}
	return lst
}

// nlbTLSFixture is an NLB with one healthy target behind a TLS listener.
func nlbTLSFixture(listenerID string, certArns ...string) (*LoadBalancerRecord, *ListenerRecord, map[string]*TargetGroupRecord) {
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-sni", Type: LoadBalancerTypeNetwork}
	tgArn := "arn:tg-sni"
	return lb, tlsListenerWithCerts(listenerID, tgArn, certArns...), map[string]*TargetGroupRecord{
		tgArn: nlbTG(tgArn, Target{Id: "i-1", Port: 8443, PrivateIP: "10.0.4.10", HealthState: TargetHealthHealthy}),
	}
}

// combinedPEM mirrors resolveCertPEM's output: leaf, then key.
func combinedPEM(t *testing.T, cn string, dnsNames ...string) string {
	t.Helper()
	leaf, key := genLeafCertPEM(t, cn, dnsNames...)
	return string(leaf) + string(key)
}

func TestGenerateNLBStream_SNICertGetsItsOwnMapEntry(t *testing.T) {
	t.Parallel()
	lb, lst, tgByArn := nlbTLSFixture("lst-sni", "arn:cert-1", "arn:cert-2")
	certPEM := map[string]string{
		"arn:cert-1": combinedPEM(t, "default.example.com", "default.example.com"),
		"arn:cert-2": combinedPEM(t, "shop.example.com", "shop.example.com", "www.shop.example.com"),
	}

	config, certs, err := GenerateHAProxyConfigWithCerts(lb, []*ListenerRecord{lst}, tgByArn, nil, "10.0.4.1", certPEM)
	require.NoError(t, err)

	defaultPath := frontendCertPath(lbagent.NginxCertDir, lb, lst)
	sniPath := sniCertPath(lbagent.NginxCertDir, lb, lst, "arn:cert-2")

	// The map is what makes nginx serve more than one cert on a listener; the
	// directive must reference the variable, not a fixed path.
	assert.Contains(t, config, "map $ssl_server_name $sslcert_lst_sni {")
	assert.Contains(t, config, "hostnames;")
	assert.Contains(t, config, "default "+defaultPath+";")
	assert.Contains(t, config, `"shop.example.com" `+sniPath+";")
	assert.Contains(t, config, `"www.shop.example.com" `+sniPath+";")
	assert.Contains(t, config, "ssl_certificate $sslcert_lst_sni;")
	assert.Contains(t, config, "ssl_certificate_key $sslcert_lst_sni;")

	// Both PEMs must be staged, or the map points at a file that never arrives.
	require.Contains(t, certs, defaultPath)
	require.Contains(t, certs, sniPath)
	assert.Equal(t, certPEM["arn:cert-2"], certs[sniPath])
}

func TestGenerateNLBStream_WildcardSANBecomesMapKey(t *testing.T) {
	t.Parallel()
	lb, lst, tgByArn := nlbTLSFixture("lst-wild", "arn:cert-1", "arn:cert-2")
	certPEM := map[string]string{
		"arn:cert-1": combinedPEM(t, "example.com", "example.com"),
		"arn:cert-2": combinedPEM(t, "*.apps.example.com", "*.apps.example.com"),
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, []*ListenerRecord{lst}, tgByArn, nil, "10.0.4.1", certPEM)
	require.NoError(t, err)

	assert.Contains(t, config, `"*.apps.example.com" `+sniCertPath(lbagent.NginxCertDir, lb, lst, "arn:cert-2")+";")
}

// A single certificate must keep rendering a literal path: a variable makes nginx
// re-read the PEM on every handshake.
func TestGenerateNLBStream_SingleCertRendersLiteralPath(t *testing.T) {
	t.Parallel()
	lb, lst, tgByArn := nlbTLSFixture("lst-one", "arn:cert-1")
	certPEM := map[string]string{"arn:cert-1": combinedPEM(t, "example.com", "example.com")}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, []*ListenerRecord{lst}, tgByArn, nil, "10.0.4.1", certPEM)
	require.NoError(t, err)

	assert.Contains(t, config, "ssl_certificate "+frontendCertPath(lbagent.NginxCertDir, lb, lst)+";")
	assert.NotContains(t, config, "map $ssl_server_name")
}

// The default certificate already answers unmatched names, so a second cert that
// only repeats them cannot be selected — and its key must not be shipped.
func TestGenerateNLBStream_UnselectableSNICertNotDelivered(t *testing.T) {
	t.Parallel()
	lb, lst, tgByArn := nlbTLSFixture("lst-dup", "arn:cert-1", "arn:cert-2")
	certPEM := map[string]string{
		"arn:cert-1": combinedPEM(t, "example.com", "example.com"),
		"arn:cert-2": combinedPEM(t, "example.com", "example.com"),
	}

	config, certs, err := GenerateHAProxyConfigWithCerts(lb, []*ListenerRecord{lst}, tgByArn, nil, "10.0.4.1", certPEM)
	require.NoError(t, err)

	assert.NotContains(t, config, "map $ssl_server_name")
	assert.Contains(t, config, "ssl_certificate "+frontendCertPath(lbagent.NginxCertDir, lb, lst)+";")
	assert.NotContains(t, certs, sniCertPath(lbagent.NginxCertDir, lb, lst, "arn:cert-2"))
}

// A subject is caller-supplied on import, so a name that could break the config
// must never reach a map key.
func TestCertDNSNames_DropsNamesThatAreNotHostnames(t *testing.T) {
	t.Parallel()
	pemText := combinedPEM(t, "ok.example.com", "ok.example.com", "bad name; }", "-leading-hyphen.com", "UPPER.example.com")

	assert.Equal(t, []string{"ok.example.com", "upper.example.com"}, certDNSNames(pemText))
	assert.Nil(t, certDNSNames("not a pem"), "unparseable material yields no names")
}

func TestGenerateNLBStream_UnhealthyTargetLeavesUpstreamButStaysProbed(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-unh", Type: LoadBalancerTypeNetwork}
	tgArn := "arn:aws:elasticloadbalancing:us-east-1:1:targetgroup/db/tg-db"
	listeners := []*ListenerRecord{tcpListener("arn:lst", "lst", ProtocolTCP, 5432, tgArn)}
	tgByArn := map[string]*TargetGroupRecord{
		tgArn: nlbTG(tgArn,
			Target{Id: "i-ok", Port: 5432, PrivateIP: "10.0.1.10", HealthState: TargetHealthHealthy},
			Target{Id: "i-bad", Port: 5432, PrivateIP: "10.0.1.11", HealthState: TargetHealthUnhealthy},
		),
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "10.0.1.5", nil)
	require.NoError(t, err)
	assert.Contains(t, config, "server 10.0.1.10:5432 ")
	assert.NotContains(t, config, "10.0.1.11")

	probed := buildNLBHealthTargets(tgByArn)
	var addrs []string
	for _, p := range probed {
		addrs = append(addrs, p.Address)
	}
	assert.ElementsMatch(t, []string{"10.0.1.10:5432", "10.0.1.11:5432"}, addrs)
}

func TestGenerateNLBStream_AllUnhealthyFailsOpen(t *testing.T) {
	t.Parallel()
	lb := &LoadBalancerRecord{LoadBalancerID: "lb-allunh", Type: LoadBalancerTypeNetwork}
	tgArn := "arn:aws:elasticloadbalancing:us-east-1:1:targetgroup/db/tg-db"
	listeners := []*ListenerRecord{tcpListener("arn:lst", "lst", ProtocolTCP, 5432, tgArn)}
	tgByArn := map[string]*TargetGroupRecord{
		tgArn: nlbTG(tgArn,
			Target{Id: "i-1", Port: 5432, PrivateIP: "10.0.1.10", HealthState: TargetHealthUnhealthy},
			Target{Id: "i-2", Port: 5432, PrivateIP: "10.0.1.11", HealthState: TargetHealthUnhealthy},
			Target{Id: "i-drain", Port: 5432, PrivateIP: "10.0.1.12", HealthState: TargetHealthDraining},
		),
	}

	config, _, err := GenerateHAProxyConfigWithCerts(lb, listeners, tgByArn, nil, "10.0.1.5", nil)
	require.NoError(t, err)
	assert.Contains(t, config, "server 10.0.1.10:5432 ")
	assert.Contains(t, config, "server 10.0.1.11:5432 ")
	assert.NotContains(t, config, "10.0.1.12")
}
