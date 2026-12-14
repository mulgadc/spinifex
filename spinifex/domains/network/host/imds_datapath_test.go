package host

import (
	"context"
	"errors"
	"strings"
	"testing"

	hostcommand "github.com/mulgadc/spinifex/spinifex/runtime/host/command"
)

func testDatapath() IMDSTapDatapath {
	return IMDSTapDatapath{
		Tap:         "tapabc123",
		Endpoint:    "ime-12345678",
		EndpointMAC: "02:00:00:00:01:fe",
		GuestMAC:    "02:00:00:00:01:05",
		GatewayMAC:  "02:aa:aa:aa:aa:aa",
		PatchIMDS:   "imp-12345678",
		PatchInt:    "imi-12345678",
		IfaceID:     "port-eni-12345678",
	}
}

func TestIMDSEndpointName(t *testing.T) {
	got := IMDSEndpointName("eni-0abc1234deadbeef")
	if len(got) > 15 {
		t.Errorf("endpoint name %q exceeds IFNAMSIZ-1 (15)", got)
	}
	if !strings.HasPrefix(got, "ime-") {
		t.Errorf("endpoint name %q missing ime- prefix", got)
	}
	// "ime-" + 8 hex chars = 12, regardless of ENI length.
	if len(got) != len("ime-")+8 {
		t.Errorf("endpoint name %q is not ime- + 8 hex chars", got)
	}
	// Deterministic: the same ENI always maps to the same name.
	if again := IMDSEndpointName("eni-0abc1234deadbeef"); again != got {
		t.Errorf("endpoint name not deterministic: %q vs %q", got, again)
	}
}

// TestShortENIIDDistinguishesSharedSuffix guards the hashing of the full ENI:
// truncating to the trailing chars made two ENIs differing only in a prefix
// (sharing an 8-char suffix) collide on every per-tap port name.
func TestShortENIIDDistinguishesSharedSuffix(t *testing.T) {
	const a = "eni-1111deadbeef"
	const b = "eni-2222deadbeef" // same trailing 8 chars ("deadbeef")
	if IMDSEndpointName(a) == IMDSEndpointName(b) {
		t.Errorf("ENIs sharing a suffix collide on endpoint name: %q", IMDSEndpointName(a))
	}
	if IMDSPatchPort(a) == IMDSPatchPort(b) {
		t.Errorf("ENIs sharing a suffix collide on patch port: %q", IMDSPatchPort(a))
	}
	if IMDSIntPatchPort(a) == IMDSIntPatchPort(b) {
		t.Errorf("ENIs sharing a suffix collide on br-int patch port: %q", IMDSIntPatchPort(a))
	}
}

func TestIMDSPatchPortNames(t *testing.T) {
	const eni = "eni-0abc1234deadbeef"
	imds := IMDSPatchPort(eni)
	intp := IMDSIntPatchPort(eni)
	if len(imds) > 15 || len(intp) > 15 {
		t.Errorf("patch names exceed IFNAMSIZ-1 (15): %q %q", imds, intp)
	}
	if !strings.HasPrefix(imds, "imp-") || !strings.HasPrefix(intp, "imi-") {
		t.Errorf("patch name prefixes wrong: %q %q", imds, intp)
	}
	// Endpoint and both patch ports must be distinct for the same ENI.
	ep := IMDSEndpointName(eni)
	if imds == intp || imds == ep || intp == ep {
		t.Errorf("per-tap port names collide: endpoint=%q patch_imds=%q patch_int=%q", ep, imds, intp)
	}
}

func TestIMDSEndpointMACDeterministic(t *testing.T) {
	a := IMDSEndpointMAC("eni-0abc1234")
	b := IMDSEndpointMAC("eni-0abc1234")
	c := IMDSEndpointMAC("eni-9999")
	if a != b {
		t.Errorf("endpoint MAC not deterministic: %q vs %q", a, b)
	}
	if a == c {
		t.Errorf("distinct ENIs share an endpoint MAC: %q", a)
	}
}

func TestIMDSFlowCookiePerTap(t *testing.T) {
	c1 := imdsFlowCookie("ime-11111111")
	c2 := imdsFlowCookie("ime-22222222")
	if c1 == c2 {
		t.Errorf("distinct endpoints share a flow cookie: %q", c1)
	}
	for _, c := range []string{c1, c2} {
		if !strings.HasPrefix(c, imdsCookiePrefix) {
			t.Errorf("cookie %q missing group prefix %q", c, imdsCookiePrefix)
		}
	}
}

func TestInstallTapDatapathValidate(t *testing.T) {
	s := newStubRunner()
	d := testDatapath()
	d.GatewayMAC = ""
	if err := InstallTapDatapath(context.Background(), s, d); err == nil ||
		!strings.Contains(err.Error(), "GatewayMAC") {
		t.Fatalf("expected GatewayMAC validation error, got %v", err)
	}
	if len(s.calls) != 0 {
		t.Errorf("validation must fail before issuing commands; calls: %v", s.calls)
	}
}

func TestInstallTapDatapath(t *testing.T) {
	s := newStubRunner()
	s.expect("ovs-vsctl", nil, nil)
	s.expect("ip", nil, nil)
	s.expect(hostcommand.EndpointSysctlHelper, nil, nil)
	s.expect("ovs-ofctl", nil, nil)

	d := testDatapath()
	if err := InstallTapDatapath(context.Background(), s, d); err != nil {
		t.Fatalf("InstallTapDatapath: %v", err)
	}
	cookie := imdsFlowCookie(d.Endpoint)

	want := []string{
		// Endpoint: internal port, MAC, up, captured addresses, sysctls.
		"ovs-vsctl --may-exist add-port " + IMDSBridge + " " + d.Endpoint + " -- set Interface " + d.Endpoint + " type=internal",
		"ip link set " + d.Endpoint + " address " + d.EndpointMAC,
		"ip link set " + d.Endpoint + " up",
		"ip addr replace " + imdsMetaAddr + "/32 dev " + d.Endpoint,
		"ip addr replace " + imdsDNSAddr + "/32 dev " + d.Endpoint,
		hostcommand.EndpointSysctlHelper + " " + d.Endpoint + " rp_filter 0",
		hostcommand.EndpointSysctlHelper + " " + d.Endpoint + " accept_local 1",
		// Flows are not cleared here: installIMDSDatapath clears the shared cookie
		// once up front so this install does not wipe the patch's forward flows.
		// ARP responder, one per captured addr, for guests that resolve the
		// link-local addresses on-link instead of routing via the gateway.
		"ovs-ofctl add-flow " + IMDSBridge + " cookie=" + cookie + ",table=0,priority=250,in_port=" + d.Tap + ",arp,arp_tpa=" + imdsMetaAddr + ",arp_op=1,actions=move:NXM_OF_ETH_SRC[]->NXM_OF_ETH_DST[],mod_dl_src:" + d.GatewayMAC + ",load:0x2->NXM_OF_ARP_OP[],move:NXM_NX_ARP_SHA[]->NXM_NX_ARP_THA[],move:NXM_OF_ARP_SPA[]->NXM_OF_ARP_TPA[],load:0x02aaaaaaaaaa->NXM_NX_ARP_SHA[],load:0xa9fea9fe->NXM_OF_ARP_SPA[],IN_PORT",
		"ovs-ofctl add-flow " + IMDSBridge + " cookie=" + cookie + ",table=0,priority=250,in_port=" + d.Tap + ",arp,arp_tpa=" + imdsDNSAddr + ",arp_op=1,actions=move:NXM_OF_ETH_SRC[]->NXM_OF_ETH_DST[],mod_dl_src:" + d.GatewayMAC + ",load:0x2->NXM_OF_ARP_OP[],move:NXM_NX_ARP_SHA[]->NXM_NX_ARP_THA[],move:NXM_OF_ARP_SPA[]->NXM_OF_ARP_TPA[],load:0x02aaaaaaaaaa->NXM_NX_ARP_SHA[],load:0xa9fea9fd->NXM_OF_ARP_SPA[],IN_PORT",
		// Ingress demux (gateway dst MAC -> endpoint MAC), one per service port.
		"ovs-ofctl add-flow " + IMDSBridge + " cookie=" + cookie + ",table=0,priority=200,in_port=" + d.Tap + ",tcp,nw_dst=" + imdsMetaAddr + ",tp_dst=80,actions=mod_dl_dst:" + d.EndpointMAC + ",output:" + d.Endpoint,
		"ovs-ofctl add-flow " + IMDSBridge + " cookie=" + cookie + ",table=0,priority=200,in_port=" + d.Tap + ",udp,nw_dst=" + imdsDNSAddr + ",tp_dst=53,actions=mod_dl_dst:" + d.EndpointMAC + ",output:" + d.Endpoint,
		"ovs-ofctl add-flow " + IMDSBridge + " cookie=" + cookie + ",table=0,priority=200,in_port=" + d.Tap + ",tcp,nw_dst=" + imdsDNSAddr + ",tp_dst=53,actions=mod_dl_dst:" + d.EndpointMAC + ",output:" + d.Endpoint,
		// Any other packet to a captured address is dropped, below the demux
		// and above the tap<->patch forward flows.
		"ovs-ofctl add-flow " + IMDSBridge + " cookie=" + cookie + ",table=0,priority=150,in_port=" + d.Tap + ",ip,nw_dst=" + imdsMetaAddr + ",actions=drop",
		"ovs-ofctl add-flow " + IMDSBridge + " cookie=" + cookie + ",table=0,priority=150,in_port=" + d.Tap + ",ip,nw_dst=" + imdsDNSAddr + ",actions=drop",
		// Egress (L2 rewritten to look like the gateway).
		"ovs-ofctl add-flow " + IMDSBridge + " cookie=" + cookie + ",table=0,priority=200,in_port=" + d.Endpoint + ",ip,actions=mod_dl_src:" + d.GatewayMAC + ",mod_dl_dst:" + d.GuestMAC + ",output:" + d.Tap,
	}
	for _, w := range want {
		if !s.called(w) {
			t.Errorf("missing command:\n  %q\ncalls: %v", w, s.calls)
		}
	}

	// InstallTapDatapath must not clear flows: installIMDSDatapath owns the single
	// up-front clear, so a clear here would wipe the patch's forward flows.
	if s.called("ovs-ofctl del-flows") {
		t.Errorf("InstallTapDatapath must not clear flows; calls: %v", s.calls)
	}
}

// TestInstallTapDatapathReattachIsIdempotent guards the recovery/stop re-attach
// path: captured addresses are added with `ip addr replace`, a no-op when the
// surviving endpoint already owns them. `ip addr add` errored on the duplicate
// ("Address already assigned"), aborting the launch.
func TestInstallTapDatapathReattachIsIdempotent(t *testing.T) {
	s := newStubRunner()
	s.expect("ovs-vsctl", nil, nil)
	s.expect("ip", nil, nil)
	s.expect(hostcommand.EndpointSysctlHelper, nil, nil)
	s.expect("ovs-ofctl", nil, nil)

	d := testDatapath()
	if err := InstallTapDatapath(context.Background(), s, d); err != nil {
		t.Fatalf("InstallTapDatapath: %v", err)
	}
	if !s.called("ip addr replace " + imdsMetaAddr + "/32 dev " + d.Endpoint) {
		t.Errorf("captured addr must be added with idempotent `ip addr replace`; calls: %v", s.calls)
	}
	if s.called("ip addr add ") {
		t.Errorf("`ip addr add` errors on a duplicate re-attach; use `ip addr replace`; calls: %v", s.calls)
	}
}

func TestRemoveTapDatapath(t *testing.T) {
	s := newStubRunner()
	s.expect("ovs-ofctl", nil, nil)
	s.expect("ovs-vsctl", nil, nil)

	d := testDatapath()
	if err := RemoveTapDatapath(context.Background(), s, d); err != nil {
		t.Fatalf("RemoveTapDatapath: %v", err)
	}
	cookie := imdsFlowCookie(d.Endpoint)
	for _, w := range []string{
		"ovs-ofctl del-flows " + IMDSBridge + " cookie=" + cookie + "/-1",
		"ovs-vsctl --if-exists del-port " + IMDSBridge + " " + d.Endpoint,
	} {
		if !s.called(w) {
			t.Errorf("missing command %q; calls: %v", w, s.calls)
		}
	}
}

// TestRemoveTapDatapathDeletesEndpointDespitePatchError guards against the
// teardown leaking the endpoint when the br-int patch delete fails: every
// del-port must run regardless, and the surfaced error must join both failures.
func TestRemoveTapDatapathDeletesEndpointDespitePatchError(t *testing.T) {
	s := newStubRunner()
	s.expect("ovs-ofctl", nil, nil)
	d := testDatapath()
	s.expect("ovs-vsctl --if-exists del-port "+IMDSBridge+" "+d.PatchIMDS, nil, nil)
	s.expect("ovs-vsctl --if-exists del-port br-int "+d.PatchInt, []byte("boom"), errors.New("exit 1"))
	s.expect("ovs-vsctl --if-exists del-port "+IMDSBridge+" "+d.Endpoint, nil, nil)

	err := RemoveTapDatapath(context.Background(), s, d)
	if err == nil {
		t.Fatal("expected error when br-int patch delete fails")
	}
	if !strings.Contains(err.Error(), d.PatchInt) {
		t.Errorf("error must mention failed br-int patch %q, got: %v", d.PatchInt, err)
	}
	// The endpoint delete must still have run, or it leaks on br-imds.
	if !s.called("ovs-vsctl --if-exists del-port " + IMDSBridge + " " + d.Endpoint) {
		t.Errorf("endpoint must be deleted even after a patch delete failure; calls: %v", s.calls)
	}
}

// A guest that treats 169.254.0.0/16 as on-link ARPs for the captured addresses
// rather than routing via the gateway. The reply must advertise GatewayMAC, the
// same L2 identity the egress flow presents, so the guest sees one MAC for the
// address whichever way it resolved it.
func TestIMDSARPResponderFlow(t *testing.T) {
	d := testDatapath()
	spec, err := imdsARPResponderFlow(d, imdsMetaAddr)
	if err != nil {
		t.Fatalf("imdsARPResponderFlow: %v", err)
	}

	for _, want := range []string{
		"priority=250",
		"in_port=" + d.Tap,
		"arp_tpa=" + imdsMetaAddr,
		"arp_op=1",
		"mod_dl_src:" + d.GatewayMAC,
		"load:0x2->NXM_OF_ARP_OP[]",
		"load:0x02aaaaaaaaaa->NXM_NX_ARP_SHA[]",
		"load:0xa9fea9fe->NXM_OF_ARP_SPA[]",
		"IN_PORT",
	} {
		if !strings.Contains(spec, want) {
			t.Errorf("flow missing %q:\n  %s", want, spec)
		}
	}
}

// Every captured address gets a responder, or the one left out is unreachable
// from an on-link guest.
func TestIMDSARPResponderCoversEveryCapturedAddr(t *testing.T) {
	d := testDatapath()
	for _, addr := range imdsCaptureAddrs {
		spec, err := imdsARPResponderFlow(d, addr)
		if err != nil {
			t.Fatalf("imdsARPResponderFlow(%s): %v", addr, err)
		}
		if !strings.Contains(spec, "arp_tpa="+addr) {
			t.Errorf("flow for %s does not match it:\n  %s", addr, spec)
		}
	}
}

// A malformed MAC or address must fail loudly rather than install a flow that
// silently answers ARP with nonsense.
func TestIMDSARPResponderFlowRejectsBadInput(t *testing.T) {
	d := testDatapath()
	d.GatewayMAC = "not-a-mac"
	if _, err := imdsARPResponderFlow(d, imdsMetaAddr); err == nil {
		t.Error("expected an error for a malformed gateway MAC")
	}

	if _, err := imdsARPResponderFlow(testDatapath(), "fe80::1"); err == nil {
		t.Error("expected an error for a non-IPv4 captured address")
	}
	if _, err := imdsARPResponderFlow(testDatapath(), "not-an-ip"); err == nil {
		t.Error("expected an error for a malformed captured address")
	}
}

// The drop sits between the demux and the forward flows: above the demux it
// would drop metadata and DNS, below the forward it would never match.
func TestIMDSDropPriorityIsBetweenDemuxAndForward(t *testing.T) {
	if imdsDropPriority >= imdsDemuxPriority || imdsDropPriority <= imdsForwardPriority {
		t.Fatalf("drop priority %d not between forward %d and demux %d", imdsDropPriority, imdsForwardPriority, imdsDemuxPriority)
	}
}
