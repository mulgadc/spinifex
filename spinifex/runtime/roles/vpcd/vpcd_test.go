package vpcd

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/ec2/guestmetadata"
	"github.com/mulgadc/spinifex/spinifex/domains/network/external"
)

func TestPreflightOVN_AllPass(t *testing.T) {
	origBrInt := checkBrInt
	origCtrl := checkOVNController
	defer func() {
		checkBrInt = origBrInt
		checkOVNController = origCtrl
	}()

	checkBrInt = func() error { return nil }
	checkOVNController = func() error { return nil }

	if err := preflightOVN(); err != nil {
		t.Errorf("expected no error, got %v", err)
	}
}

func TestPreflightOVN_BrIntMissing(t *testing.T) {
	origBrInt := checkBrInt
	origCtrl := checkOVNController
	defer func() {
		checkBrInt = origBrInt
		checkOVNController = origCtrl
	}()

	checkBrInt = func() error {
		return fmt.Errorf("br-int does not exist: run ./scripts/setup-ovn.sh --management")
	}
	checkOVNController = func() error { return nil }

	err := preflightOVN()
	if err == nil {
		t.Fatal("expected error when br-int is missing")
	}
	if !strings.Contains(err.Error(), "br-int") {
		t.Errorf("expected error to mention br-int, got: %v", err)
	}
}

func TestPreflightOVN_ControllerNotRunning(t *testing.T) {
	origBrInt := checkBrInt
	origCtrl := checkOVNController
	defer func() {
		checkBrInt = origBrInt
		checkOVNController = origCtrl
	}()

	checkBrInt = func() error { return nil }
	checkOVNController = func() error {
		return fmt.Errorf("ovn-controller is not running: run ./scripts/setup-ovn.sh --management")
	}

	err := preflightOVN()
	if err == nil {
		t.Fatal("expected error when ovn-controller is down")
	}
	if !strings.Contains(err.Error(), "ovn-controller") {
		t.Errorf("expected error to mention ovn-controller, got: %v", err)
	}
}

// TestParseChassisList_FiltersStaleLocal verifies that stale chassis entries on
// the local host (same hostname, different system-id) are filtered out.
func TestParseChassisList_FiltersStaleLocal(t *testing.T) {
	// ovn-sbctl --bare --columns=name,hostname output: two chassis on
	// the same host, "chassis-node1" is stale.
	raw := "chassis-node1\njulian-wattle\n\nchassis-test\njulian-wattle\n"

	names := parseChassisList(raw, "chassis-test", "julian-wattle")
	if len(names) != 1 {
		t.Fatalf("expected 1 chassis (stale filtered), got %d: %v", len(names), names)
	}
	if names[0] != "chassis-test" {
		t.Errorf("expected chassis-test, got %s", names[0])
	}
}

// TestParseChassisList_KeepsRemoteChassis verifies that chassis on other hosts
// are preserved even if there are stale entries on the local host.
func TestParseChassisList_KeepsRemoteChassis(t *testing.T) {
	raw := "chassis-nodeA\nlocal-host\n\nchassis-old\nlocal-host\n\nchassis-nodeB\nremote-host\n"

	names := parseChassisList(raw, "chassis-nodeA", "local-host")
	if len(names) != 2 {
		t.Fatalf("expected 2 chassis (stale filtered), got %d: %v", len(names), names)
	}
	expected := map[string]bool{"chassis-nodeA": true, "chassis-nodeB": true}
	for _, n := range names {
		if !expected[n] {
			t.Errorf("unexpected chassis: %s", n)
		}
	}
}

// TestParseChassisList_AllRemote verifies no filtering when all chassis are remote.
func TestParseChassisList_AllRemote(t *testing.T) {
	raw := "chassis-node1\nhost-a\n\nchassis-node2\nhost-b\n\nchassis-node3\nhost-c\n"

	names := parseChassisList(raw, "chassis-local", "host-local")
	if len(names) != 3 {
		t.Fatalf("expected 3 chassis, got %d: %v", len(names), names)
	}
}

// TestParseChassisList_Empty verifies empty input returns nil.
func TestParseChassisList_Empty(t *testing.T) {
	names := parseChassisList("", "chassis-test", "local-host")
	if len(names) != 0 {
		t.Errorf("expected empty, got %v", names)
	}
}

func TestPreflightOVN_BothFail_ReportsFirst(t *testing.T) {
	origBrInt := checkBrInt
	origCtrl := checkOVNController
	defer func() {
		checkBrInt = origBrInt
		checkOVNController = origCtrl
	}()

	checkBrInt = func() error {
		return fmt.Errorf("br-int does not exist")
	}
	checkOVNController = func() error {
		return fmt.Errorf("ovn-controller is not running")
	}

	err := preflightOVN()
	if err == nil {
		t.Fatal("expected error when both fail")
	}
	// Should report br-int first (checked first)
	if !strings.Contains(err.Error(), "br-int") {
		t.Errorf("expected first error to mention br-int, got: %v", err)
	}
}

// verifyBridgeMode is the post-detect sanity check.
// portToBr and readLinkMaster are injected for tests.

func stubBridgeProbes(t *testing.T, ovsPorts map[string]string, links map[string]string) {
	t.Helper()
	origPort := portToBr
	origLink := readLinkMaster
	t.Cleanup(func() {
		portToBr = origPort
		readLinkMaster = origLink
	})
	portToBr = func(port string) (string, error) {
		br, ok := ovsPorts[port]
		if !ok {
			return "", fmt.Errorf("no port named %q", port)
		}
		return br, nil
	}
	readLinkMaster = func(iface string) (string, error) {
		m, ok := links[iface]
		if !ok {
			return "", fmt.Errorf("no link named %q", iface)
		}
		return m, nil
	}
}

func TestVerifyBridgeMode_DirectOK(t *testing.T) {
	stubBridgeProbes(t, map[string]string{"enp0s3": "br-wan"}, nil)
	if err := verifyBridgeMode(BridgeModeDirect, "enp0s3", "br-wan"); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
}

func TestVerifyBridgeMode_DirectMismatch(t *testing.T) {
	stubBridgeProbes(t, map[string]string{"enp0s3": "br-wan"}, nil)
	err := verifyBridgeMode(BridgeModeDirect, "enp0s3", "br-ext")
	if err == nil || !strings.Contains(err.Error(), "br-ext") {
		t.Fatalf("expected mismatch error, got: %v", err)
	}
}

func TestVerifyBridgeMode_DirectMissingNIC(t *testing.T) {
	stubBridgeProbes(t, map[string]string{}, nil)
	err := verifyBridgeMode(BridgeModeDirect, "enp0s3", "br-wan")
	if err == nil {
		t.Fatal("expected error when WAN NIC not in OVSDB")
	}
}

func TestVerifyBridgeMode_VethOK(t *testing.T) {
	stubBridgeProbes(t,
		map[string]string{"veth-wan-ovs": OvnExternalBridge},
		map[string]string{"veth-wan-br": "br-wan"})
	if err := verifyBridgeMode(BridgeModeVeth, "", "br-wan"); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
}

func TestVerifyBridgeMode_VethMissingOvsPort(t *testing.T) {
	stubBridgeProbes(t, map[string]string{}, map[string]string{"veth-wan-br": "br-wan"})
	err := verifyBridgeMode(BridgeModeVeth, "", "br-wan")
	if err == nil || !strings.Contains(err.Error(), "veth-wan-ovs") {
		t.Fatalf("expected veth-wan-ovs error, got: %v", err)
	}
}

func TestVerifyBridgeMode_VethWrongOvsBridge(t *testing.T) {
	stubBridgeProbes(t,
		map[string]string{"veth-wan-ovs": "br-wan"},
		map[string]string{"veth-wan-br": "br-wan"})
	err := verifyBridgeMode(BridgeModeVeth, "", "br-wan")
	if err == nil || !strings.Contains(err.Error(), OvnExternalBridge) {
		t.Fatalf("expected br-ext mismatch, got: %v", err)
	}
}

func TestVerifyBridgeMode_VethWrongLinuxMaster(t *testing.T) {
	stubBridgeProbes(t,
		map[string]string{"veth-wan-ovs": OvnExternalBridge},
		map[string]string{"veth-wan-br": "br-other"})
	err := verifyBridgeMode(BridgeModeVeth, "", "br-wan")
	if err == nil || !strings.Contains(err.Error(), "br-other") {
		t.Fatalf("expected master mismatch, got: %v", err)
	}
}

func TestVerifyBridgeMode_UnknownModeLists(t *testing.T) {
	err := verifyBridgeMode("bogus", "enp0s3", "br-wan")
	if err == nil {
		t.Fatal("expected error for unsupported mode")
	}
	if !strings.Contains(err.Error(), BridgeModeDirect) || !strings.Contains(err.Error(), BridgeModeVeth) {
		t.Errorf("expected error to list supported values, got: %v", err)
	}
}

func TestVerifyBridgeMode_EmptyModeRejected(t *testing.T) {
	err := verifyBridgeMode("", "", "")
	if err == nil {
		t.Fatal("expected error for empty mode")
	}
}

func TestVerifyBridgeMode_DirectMissingExternalIface(t *testing.T) {
	err := verifyBridgeMode(BridgeModeDirect, "", "br-wan")
	if err == nil || !strings.Contains(err.Error(), "external_interface") {
		t.Fatalf("expected external_interface error, got: %v", err)
	}
}

func TestVerifyBridgeMode_DirectMissingBindBridge(t *testing.T) {
	err := verifyBridgeMode(BridgeModeDirect, "enp0s3", "")
	if err == nil || !strings.Contains(err.Error(), "WAN bridge") {
		t.Fatalf("expected WAN bridge error, got: %v", err)
	}
}

func TestVerifyBridgeMode_VethMissingBindBridge(t *testing.T) {
	err := verifyBridgeMode(BridgeModeVeth, "", "")
	if err == nil || !strings.Contains(err.Error(), "wan_bridge") {
		t.Fatalf("expected wan_bridge error, got: %v", err)
	}
}

func TestVerifyBridgeMode_VethLinuxBrMissing(t *testing.T) {
	stubBridgeProbes(t,
		map[string]string{"veth-wan-ovs": OvnExternalBridge},
		nil)
	err := verifyBridgeMode(BridgeModeVeth, "", "br-wan")
	if err == nil || !strings.Contains(err.Error(), "veth-wan-br") {
		t.Fatalf("expected veth-wan-br error, got: %v", err)
	}
}

// detectBridgeMode selects the bridge mode after detection.

func stubDetectProbes(t *testing.T, links []string) {
	t.Helper()
	origExists := ifaceExists
	t.Cleanup(func() {
		ifaceExists = origExists
	})
	linkSet := map[string]bool{}
	for _, l := range links {
		linkSet[l] = true
	}
	ifaceExists = func(name string) bool { return linkSet[name] }
}

func TestDetectBridgeMode_VethWins(t *testing.T) {
	stubDetectProbes(t, []string{"veth-wan-ovs"})
	if got := detectBridgeMode("enp0s3", ""); got != BridgeModeVeth {
		t.Errorf("want %q, got %q", BridgeModeVeth, got)
	}
}

func TestDetectBridgeMode_FallthroughDirect(t *testing.T) {
	stubDetectProbes(t, nil)
	if got := detectBridgeMode("enp0s3", ""); got != BridgeModeDirect {
		t.Errorf("want %q, got %q", BridgeModeDirect, got)
	}
}

func TestResolveBridgeConfig_UsesExplicitMode(t *testing.T) {
	stubDetectProbes(t, nil)
	mode, br := resolveBridgeConfig(BridgeModeVeth, "enp0s3", "")
	if mode != BridgeModeVeth || br != "br-wan" {
		t.Errorf("got (%q,%q), want (%q,br-wan)", mode, br, BridgeModeVeth)
	}
}

func TestResolveBridgeConfig_AutoDetects(t *testing.T) {
	stubDetectProbes(t, []string{"veth-wan-ovs"})
	mode, _ := resolveBridgeConfig("", "enp0s3", "")
	if mode != BridgeModeVeth {
		t.Errorf("want auto-detect veth, got %q", mode)
	}
}

func TestResolveBridgeConfig_EmptyStaysEmptyWithNoIface(t *testing.T) {
	mode, _ := resolveBridgeConfig("", "", "")
	if mode != "" {
		t.Errorf("empty mode + no iface should stay empty; got %q", mode)
	}
}

func TestResolveBridgeConfig_DefaultsBindBridge(t *testing.T) {
	_, br := resolveBridgeConfig(BridgeModeDirect, "enp0s3", "")
	if br != "br-wan" {
		t.Errorf("WAN bridge should default to br-wan, got %q", br)
	}
}

// stubExternalCIDR replaces externalCIDRFromBridge with a sequence of
// responses. Each call consumes the next entry; the last entry repeats.
func stubExternalCIDR(t *testing.T, responses []externalCIDRResponse) {
	t.Helper()
	orig := externalCIDRFromBridge
	t.Cleanup(func() { externalCIDRFromBridge = orig })
	i := 0
	externalCIDRFromBridge = func(bridge string) (netip.Prefix, error) {
		r := responses[i]
		if i < len(responses)-1 {
			i++
		}
		return r.prefix, r.err
	}
}

type externalCIDRResponse struct {
	prefix netip.Prefix
	err    error
}

// stubExternalCIDRTiming shortens the resolve retry delay and startup timeout to
// a few milliseconds so retry/timeout paths do not burn real wall-clock seconds.
func stubExternalCIDRTiming(t *testing.T) {
	t.Helper()
	origDelay := externalCIDRRetryDelay
	origTimeout := externalCIDRResolveTimeout
	t.Cleanup(func() {
		externalCIDRRetryDelay = origDelay
		externalCIDRResolveTimeout = origTimeout
	})
	externalCIDRRetryDelay = time.Millisecond
	externalCIDRResolveTimeout = 20 * time.Millisecond
}

func TestResolveExternalCIDR_ImmediateSuccess(t *testing.T) {
	want := netip.MustParsePrefix("192.168.1.10/24")
	stubExternalCIDR(t, []externalCIDRResponse{{prefix: want}})
	got, err := resolveExternalCIDR(context.Background(), "br-wan", 1*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestResolveExternalCIDR_RetriesThenSucceeds(t *testing.T) {
	stubExternalCIDRTiming(t)
	want := netip.MustParsePrefix("10.0.0.5/16")
	stubExternalCIDR(t, []externalCIDRResponse{
		{err: fmt.Errorf("no IPv4")},
		{err: fmt.Errorf("no IPv4")},
		{prefix: want},
	})
	got, err := resolveExternalCIDR(context.Background(), "br-wan", 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected error after retry: %v", err)
	}
	if got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestResolveExternalCIDR_TimeoutFailsStart(t *testing.T) {
	stubExternalCIDRTiming(t)
	stubExternalCIDR(t, []externalCIDRResponse{{err: fmt.Errorf("no IPv4")}})
	_, err := resolveExternalCIDR(context.Background(), "br-wan", 10*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "not resolved") {
		t.Errorf("expected 'not resolved' error, got: %v", err)
	}
}

func TestResolveExternalCIDR_ContextCancel(t *testing.T) {
	stubExternalCIDR(t, []externalCIDRResponse{{err: fmt.Errorf("no IPv4")}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := resolveExternalCIDR(ctx, "br-wan", 10*time.Second)
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("expected 'cancelled' error, got: %v", err)
	}
}

// Exercises the original externalCIDRFromBridge body (not the test stub) by
// resolving against the loopback interface, which is guaranteed to exist and
// carry an IPv4 address on every supported host.
func TestExternalCIDRFromBridge_Loopback(t *testing.T) {
	got, err := externalCIDRFromBridge("lo")
	if err != nil {
		t.Fatalf("loopback resolve: %v", err)
	}
	if !got.Addr().Is4() {
		t.Errorf("expected IPv4 address, got %v", got)
	}
	if !got.Addr().IsLoopback() {
		t.Errorf("expected loopback address, got %v", got.Addr())
	}
}

func TestExternalCIDRFromBridge_UnknownInterface(t *testing.T) {
	_, err := externalCIDRFromBridge("nonexistent-iface-zzz")
	if err == nil {
		t.Fatal("expected error for unknown interface")
	}
	if !strings.Contains(err.Error(), "interface") {
		t.Errorf("expected 'interface' in error, got: %v", err)
	}
}

func TestEnsureExternalCIDRReady_NoExternalMode(t *testing.T) {
	if err := ensureExternalCIDRReady(context.Background(), "", "br-wan"); err != nil {
		t.Fatalf("empty externalMode must be a no-op, got: %v", err)
	}
}

func TestEnsureExternalCIDRReady_ResolvesSuccessfully(t *testing.T) {
	stubExternalCIDR(t, []externalCIDRResponse{{prefix: netip.MustParsePrefix("10.0.0.1/24")}})
	if err := ensureExternalCIDRReady(context.Background(), "direct", "br-wan"); err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
}

func TestEnsureExternalCIDRReady_PropagatesError(t *testing.T) {
	stubExternalCIDRTiming(t)
	stubExternalCIDR(t, []externalCIDRResponse{{err: fmt.Errorf("no IPv4")}})
	err := ensureExternalCIDRReady(context.Background(), "direct", "br-wan")
	if err == nil {
		t.Fatal("expected error when resolveExternalCIDR fails")
	}
}

func TestResolverDNSServer(t *testing.T) {
	// With northstar configured, guests get the link-local VPC DNS address
	// served by the per-tap shim; the nameservers are its forward targets.
	cfg := &Config{
		ResolverNameservers: []string{"192.168.1.31", "192.168.1.32"},
		ExternalPools:       []external.ExternalPoolConfig{{DNSServers: []string{"8.8.8.8"}}},
	}
	if got := resolverDNSServer(cfg); got != guestmetadata.VPCDNSServerIP {
		t.Errorf("resolverDNSServer = %q, want %q", got, guestmetadata.VPCDNSServerIP)
	}

	// Without resolvers, fall back to the upstream pool DNS.
	cfg = &Config{ExternalPools: []external.ExternalPoolConfig{{DNSServers: []string{"8.8.8.8", "1.1.1.1"}}}}
	if got := resolverDNSServer(cfg); got != "{8.8.8.8, 1.1.1.1}" {
		t.Errorf("resolverDNSServer fallback = %q, want pool DNS", got)
	}
}

func TestNewQueryLogger_OnlyWhenEnabledWithShim(t *testing.T) {
	assert := func(cond bool, msg string) {
		t.Helper()
		if !cond {
			t.Error(msg)
		}
	}
	assert(newQueryLogger(&Config{ResolverNameservers: []string{"10.0.0.1"}}) == nil, "off by default")
	assert(newQueryLogger(&Config{DNSQueryLog: true}) == nil, "no shim, nothing to log")
	assert(newQueryLogger(&Config{DNSQueryLog: true, ResolverNameservers: []string{"10.0.0.1"}, Region: "us-east-1"}) != nil, "enabled with a shim builds the logger")
}
