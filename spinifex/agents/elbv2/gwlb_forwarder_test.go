package elbv2

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sentFrame struct {
	vlan  uint16
	frame []byte
}

type fakeTrunk struct{ sent []sentFrame }

func (f *fakeTrunk) ReadFrame([]byte) (int, uint16, error) { select {} }
func (f *fakeTrunk) WriteFrame(vlan uint16, frame []byte) error {
	f.sent = append(f.sent, sentFrame{vlan, append([]byte(nil), frame...)})
	return nil
}

type sentDatagram struct {
	dst netip.AddrPort
	b   []byte
}

type fakeUDP struct{ sent []sentDatagram }

func (f *fakeUDP) ReadFrom([]byte) (int, netip.AddrPort, error) { select {} }
func (f *fakeUDP) WriteTo(b []byte, dst netip.AddrPort) error {
	f.sent = append(f.sent, sentDatagram{dst, append([]byte(nil), b...)})
	return nil
}

const (
	epMAC     = "02:00:00:00:00:e1"
	routerMAC = "02:00:00:00:00:01"
)

func ipv4TCP(src, dst string, sport, dport uint16, flags uint8) []byte {
	p := make([]byte, 40)
	p[0], p[8], p[9] = 0x45, 64, ipProtoTCP
	binary.BigEndian.PutUint16(p[2:], 40)
	s, d := netip.MustParseAddr(src).As4(), netip.MustParseAddr(dst).As4()
	copy(p[12:], s[:])
	copy(p[16:], d[:])
	binary.BigEndian.PutUint16(p[20:], sport)
	binary.BigEndian.PutUint16(p[22:], dport)
	p[32], p[33] = 0x50, flags
	return p
}

func ethFrame(dst, src string, inner []byte) []byte {
	d, _ := net.ParseMAC(dst)
	s, _ := net.ParseMAC(src)
	f := append(append([]byte{}, d...), s...)
	f = binary.BigEndian.AppendUint16(f, etherTypeIPv4)
	return append(f, inner...)
}

func newTestForwarder(t *testing.T) (*Forwarder, *fakeTrunk, *fakeUDP) {
	t.Helper()
	trunk, gnv := &fakeTrunk{}, &fakeUDP{}
	clk := &flowClock{t: time.Unix(1_700_000_000, 0)}
	fwd := NewForwarder(NewFlowTable(clk.now, seqRand()), trunk, gnv)
	cfg := gwlbCfg(StickinessFiveTuple, tgt("10.0.9.1", "healthy"))
	cfg.Endpoints = []GWLBEndpoint{{ID: 0x0abc, VLAN: 101, MAC: epMAC, RouterMAC: routerMAC}}
	fwd.Apply(cfg)
	return fwd, trunk, gnv
}

// A packet from an endpoint reaches the appliance in GENEVE with the three
// options, and the appliance's return reaches the endpoint VLAN toward the router.
func TestForwarder_RoundTrip(t *testing.T) {
	fwd, trunk, gnv := newTestForwarder(t)
	syn := ipv4TCP("10.1.0.5", "203.0.113.7", 40001, 443, tcpFlagSYN)
	fwd.handleFrame(101, ethFrame(epMAC, routerMAC, syn))

	require.Len(t, gnv.sent, 1)
	assert.Equal(t, netip.MustParseAddrPort("10.0.9.1:6081"), gnv.sent[0].dst)
	h, inner, err := ParseGENEVE(gnv.sent[0].b)
	require.NoError(t, err)
	assert.Equal(t, uint64(0x0abc), h.EndpointID)
	assert.Equal(t, uint64(0), h.AttachmentID)
	assert.Equal(t, syn, inner)

	// The appliance returns the packet unchanged, as gwlbtun does.
	fwd.handleGENEVE(netip.MustParseAddrPort("10.0.9.1:6081"), gnv.sent[0].b)
	require.Len(t, trunk.sent, 1)
	assert.Equal(t, uint16(101), trunk.sent[0].vlan)
	assert.Equal(t, ethFrame(routerMAC, epMAC, syn), trunk.sent[0].frame)
}

func TestForwarder_Drops(t *testing.T) {
	fwd, trunk, gnv := newTestForwarder(t)
	syn := ipv4TCP("10.1.0.5", "203.0.113.7", 40001, 443, tcpFlagSYN)
	fwd.handleFrame(102, ethFrame(epMAC, routerMAC, syn))               // unknown VLAN
	fwd.handleFrame(101, ethFrame("02:00:00:00:00:99", routerMAC, syn)) // not the endpoint MAC
	fwd.handleFrame(101, ethFrame(epMAC, routerMAC, ipv4TCP("10.1.0.5", "203.0.113.7", 40002, 443, tcpFlagACK)))
	assert.Empty(t, gnv.sent)

	// An appliance cannot start a flow.
	pkt := AppendGENEVE(nil, GENEVEHeader{Protocol: etherTypeIPv4, EndpointID: 0x0abc, FlowCookie: 1}, syn)
	fwd.handleGENEVE(netip.MustParseAddrPort("10.0.9.1:6081"), pkt)
	assert.Empty(t, trunk.sent)
	assert.Equal(t, uint64(4), fwd.Stats.Dropped.Load())
}

// An inner packet of 8500 bytes reaches the appliance; one byte more is
// dropped, as AWS drops it at the GWLB interface.
func TestForwarder_DropsAboveTheAWSMTU(t *testing.T) {
	fwd, _, gnv := newTestForwarder(t)
	sized := func(sport uint16, n int) []byte {
		p := append(ipv4TCP("10.1.0.5", "203.0.113.7", sport, 443, tcpFlagSYN), make([]byte, n-40)...)
		binary.BigEndian.PutUint16(p[2:], uint16(n))
		return p
	}
	fwd.handleFrame(101, ethFrame(epMAC, routerMAC, sized(40001, 8500)))
	require.Len(t, gnv.sent, 1)
	fwd.handleFrame(101, ethFrame(epMAC, routerMAC, sized(40002, 8501)))
	assert.Len(t, gnv.sent, 1)
	assert.Equal(t, uint64(1), fwd.Stats.Dropped.Load())
}

// The agent applies a gwlb config to the forwarder's file and probes its
// health targets like an NLB.
func TestAgent_AppliesGWLBEngine(t *testing.T) {
	const cfgText = `{"targets":[]}`
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.FormValue("Action") {
		case "LBAgentHeartbeat":
			fmt.Fprint(w, `<LBAgentHeartbeatResponse><LBAgentHeartbeatResult><Status>active</Status><ConfigHash>g1</ConfigHash></LBAgentHeartbeatResult></LBAgentHeartbeatResponse>`)
		case "GetLBConfig":
			fmt.Fprintf(w, `<GetLBConfigResponse><GetLBConfigResult><ConfigText>%s</ConfigText><ConfigHash>g1</ConfigHash><Engine>gwlb</Engine>`+
				`<HealthTargets><member><ServerName>srv_a</ServerName><Address>10.0.9.1:80</Address><Protocol>TCP</Protocol></member></HealthTargets>`+
				`</GetLBConfigResult></GetLBConfigResponse>`, cfgText)
		}
	}))
	defer gw.Close()
	agent := newTestAgent(t, gw.URL)
	var started bool
	agent.reloadGWLBFn = func(cfg, _ string, mayStart bool) error { started = mayStart; return nil }
	agent.engineAliveFn = func(string) bool { return true }
	agent.tick()

	require.True(t, started)
	b, err := os.ReadFile(agent.gwlbConfigPath)
	require.NoError(t, err)
	assert.Equal(t, cfgText, string(b))
	assert.Equal(t, EngineGWLB, agent.engine)

	var probed int
	agent.probeFn = func(targets []HealthTarget) []ServerStatus { probed = len(targets); return nil }
	agent.tick()
	assert.Equal(t, 1, probed)
}
