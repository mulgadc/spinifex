package elbv2

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type flowClock struct{ t time.Time }

func (c *flowClock) now() time.Time          { return c.t }
func (c *flowClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// seqRand returns 1, 2, 3, ... so cookies are distinct and fail-open picks are known.
func seqRand() func() uint32 {
	var n uint32
	return func() uint32 { n++; return n }
}

func gwlbCfg(stickiness string, targets ...GWLBTarget) GWLBConfig {
	return GWLBConfig{
		TCPIdleTimeoutSeconds: 350, OtherIdleTimeoutSeconds: 120, Stickiness: stickiness,
		FailoverOnDeregistration: "no_rebalance", FailoverOnUnhealthy: "no_rebalance", Targets: targets,
	}
}

func tgt(addr, health string) GWLBTarget {
	return GWLBTarget{ServerName: addr, Address: addr, Port: GENEVEPort, Health: health}
}

func newTable(t *testing.T, cfg GWLBConfig) (*FlowTable, *flowClock) {
	t.Helper()
	clk := &flowClock{t: time.Unix(1_700_000_000, 0)}
	ft := NewFlowTable(clk.now, seqRand())
	ft.Apply(cfg)
	return ft, clk
}

func tcp(src string, sport uint16, dst string, dport uint16, flags uint8) innerTuple {
	return innerTuple{Proto: ipProtoTCP, Src: netip.MustParseAddr(src), SrcPort: sport, Dst: netip.MustParseAddr(dst), DstPort: dport, TCPFlags: flags}
}

func udp(src string, sport uint16, dst string, dport uint16) innerTuple {
	return innerTuple{Proto: ipProtoUDP, Src: netip.MustParseAddr(src), SrcPort: sport, Dst: netip.MustParseAddr(dst), DstPort: dport}
}

func reverse(t innerTuple, flags uint8) innerTuple {
	t.Src, t.Dst, t.SrcPort, t.DstPort, t.TCPFlags = t.Dst, t.Src, t.DstPort, t.SrcPort, flags
	return t
}

const synAck = tcpFlagSYN | tcpFlagACK

// A SYN and its SYN-ACK through one endpoint reach the same one of two
// appliances, for every stickiness type.
func TestFlowTable_BothDirectionsReachOneAppliance(t *testing.T) {
	for _, st := range []string{StickinessFiveTuple, StickinessThreeTuple, StickinessTwoTuple} {
		ft, _ := newTable(t, gwlbCfg(st, tgt("10.0.9.1", "healthy"), tgt("10.0.9.2", "healthy")))
		for port := uint16(40000); port < 40064; port++ {
			syn := tcp("10.1.0.5", port, "203.0.113.7", 443, tcpFlagSYN)
			a, c1, ok := ft.FromEndpoint(7, syn)
			require.True(t, ok)
			b, c2, ok := ft.FromEndpoint(7, reverse(syn, synAck))
			require.True(t, ok)
			assert.Equal(t, a, b, st)
			assert.Equal(t, c1, c2, st)
		}
	}
}

// Five-tuple stickiness spreads connections over both appliances.
func TestFlowTable_FiveTupleSpreads(t *testing.T) {
	ft, _ := newTable(t, gwlbCfg(StickinessFiveTuple, tgt("10.0.9.1", "healthy"), tgt("10.0.9.2", "healthy")))
	seen := map[netip.Addr]bool{}
	for port := uint16(40000); port < 40064; port++ {
		a, _, ok := ft.FromEndpoint(7, tcp("10.1.0.5", port, "203.0.113.7", 443, tcpFlagSYN))
		require.True(t, ok)
		seen[a] = true
	}
	assert.Len(t, seen, 2)
}

// Two connections that share a 2-tuple go to one appliance, with separate
// cookies, and expire separately.
func TestFlowTable_SharedTwoTupleKeepsSeparateFlows(t *testing.T) {
	ft, clk := newTable(t, gwlbCfg(StickinessTwoTuple, tgt("10.0.9.1", "healthy"), tgt("10.0.9.2", "healthy"), tgt("10.0.9.3", "healthy")))
	c1 := tcp("10.1.0.5", 40001, "203.0.113.7", 443, tcpFlagSYN)
	c2 := tcp("10.1.0.5", 40002, "203.0.113.7", 8443, tcpFlagSYN)
	a1, k1, ok := ft.FromEndpoint(7, c1)
	require.True(t, ok)
	clk.advance(200 * time.Second)
	a2, k2, ok := ft.FromEndpoint(7, c2)
	require.True(t, ok)
	assert.Equal(t, a1, a2)
	assert.NotEqual(t, k1, k2)

	clk.advance(151 * time.Second) // c1 idle 351 s, c2 idle 151 s
	_, _, ok = ft.FromEndpoint(7, reverse(c1, tcpFlagACK))
	assert.False(t, ok, "the first connection expired")
	_, _, ok = ft.FromEndpoint(7, reverse(c2, tcpFlagACK))
	assert.True(t, ok, "the second connection is still live")
}

// After the TCP idle timeout only a SYN starts the flow again, with a new cookie.
func TestFlowTable_TCPIdleExpiryNeedsSYN(t *testing.T) {
	ft, clk := newTable(t, gwlbCfg(StickinessFiveTuple, tgt("10.0.9.1", "healthy")))
	syn := tcp("10.1.0.5", 40001, "203.0.113.7", 443, tcpFlagSYN)
	_, first, ok := ft.FromEndpoint(7, syn)
	require.True(t, ok)
	clk.advance(350 * time.Second)
	_, _, ok = ft.FromEndpoint(7, reverse(syn, tcpFlagACK))
	require.True(t, ok, "350 s idle is not expired")

	clk.advance(351 * time.Second)
	_, _, ok = ft.FromEndpoint(7, reverse(syn, tcpFlagACK))
	assert.False(t, ok)
	_, _, ok = ft.FromEndpoint(7, reverse(syn, synAck))
	assert.False(t, ok, "a SYN-ACK does not start a flow")
	_, again, ok := ft.FromEndpoint(7, syn)
	require.True(t, ok)
	assert.NotEqual(t, first, again)
}

// A UDP flow expires after 120 s and any packet starts a new one.
func TestFlowTable_UDPIdleExpiry(t *testing.T) {
	ft, clk := newTable(t, gwlbCfg(StickinessFiveTuple, tgt("10.0.9.1", "healthy")))
	u := udp("10.1.0.5", 5353, "10.2.0.9", 53)
	_, first, ok := ft.FromEndpoint(7, u)
	require.True(t, ok)
	clk.advance(121 * time.Second)
	ft.Sweep()
	assert.Equal(t, 0, ft.Len())
	_, again, ok := ft.FromEndpoint(7, u)
	require.True(t, ok)
	assert.NotEqual(t, first, again)
}

// With no_rebalance a flow stays on an unhealthy appliance and new flows avoid
// it; with rebalance the flow moves.
func TestFlowTable_FailoverOnUnhealthy(t *testing.T) {
	for _, mode := range []string{"no_rebalance", "rebalance"} {
		cfg := gwlbCfg(StickinessFiveTuple, tgt("10.0.9.1", "healthy"), tgt("10.0.9.2", "healthy"))
		cfg.FailoverOnUnhealthy, cfg.FailoverOnDeregistration = mode, mode
		ft, _ := newTable(t, cfg)
		syn := tcp("10.1.0.5", 40001, "203.0.113.7", 443, tcpFlagSYN)
		first, _, ok := ft.FromEndpoint(7, syn)
		require.True(t, ok)

		down := cfg
		down.Targets = []GWLBTarget{tgt("10.0.9.1", "healthy"), tgt("10.0.9.2", "healthy")}
		for i := range down.Targets {
			if down.Targets[i].Address == first.String() {
				down.Targets[i].Health = "unhealthy"
			}
		}
		ft.Apply(down)
		now, _, ok := ft.FromEndpoint(7, reverse(syn, tcpFlagACK))
		require.True(t, ok)
		if mode == "no_rebalance" {
			assert.Equal(t, first, now)
		} else {
			assert.NotEqual(t, first, now)
		}
		for port := uint16(41000); port < 41032; port++ {
			a, _, ok := ft.FromEndpoint(7, tcp("10.1.0.5", port, "203.0.113.7", 443, tcpFlagSYN))
			require.True(t, ok)
			assert.NotEqual(t, first, a, "a new flow avoids the unhealthy appliance")
		}
	}
}

// A deregistered appliance keeps its flows while it drains and takes no new
// ones; once it is removed, only rebalance moves its flows.
func TestFlowTable_FailoverOnDeregistration(t *testing.T) {
	for _, mode := range []string{"no_rebalance", "rebalance"} {
		cfg := gwlbCfg(StickinessFiveTuple, tgt("10.0.9.1", "healthy"), tgt("10.0.9.2", "healthy"))
		cfg.FailoverOnDeregistration = mode
		ft, _ := newTable(t, cfg)
		syn := tcp("10.1.0.5", 40001, "203.0.113.7", 443, tcpFlagSYN)
		first, _, ok := ft.FromEndpoint(7, syn)
		require.True(t, ok)
		other := "10.0.9.1"
		if first.String() == other {
			other = "10.0.9.2"
		}

		draining := cfg
		draining.Targets = []GWLBTarget{tgt(first.String(), "draining"), tgt(other, "healthy")}
		ft.Apply(draining)
		now, _, ok := ft.FromEndpoint(7, reverse(syn, tcpFlagACK))
		require.True(t, ok)
		assert.Equal(t, first, now, "%s: a draining appliance keeps its flow", mode)
		for port := uint16(41000); port < 41032; port++ {
			a, _, ok := ft.FromEndpoint(7, tcp("10.1.0.5", port, "203.0.113.7", 443, tcpFlagSYN))
			require.True(t, ok)
			assert.NotEqual(t, first, a, "a new flow avoids the draining appliance")
		}

		gone := cfg
		gone.Targets = []GWLBTarget{tgt(other, "healthy")}
		ft.Apply(gone)
		now, _, ok = ft.FromEndpoint(7, reverse(syn, tcpFlagACK))
		require.True(t, ok)
		if mode == "no_rebalance" {
			assert.Equal(t, first, now)
		} else {
			assert.Equal(t, other, now.String())
		}
	}
}

// When no appliance is healthy a new flow goes to a random one that is not
// draining; with none left the packet is dropped.
func TestFlowTable_FailOpen(t *testing.T) {
	// Each new flow draws once to pick and once for its cookie; n/2 makes the
	// picks 0, 1, 2, ... so both open appliances are drawn.
	var n uint32
	clk := &flowClock{t: time.Unix(1_700_000_000, 0)}
	ft := NewFlowTable(clk.now, func() uint32 { n++; return n / 2 })
	ft.Apply(gwlbCfg(StickinessFiveTuple, tgt("10.0.9.1", "unhealthy"), tgt("10.0.9.2", "draining"), tgt("10.0.9.3", "initial")))
	seen := map[netip.Addr]bool{}
	for port := uint16(40000); port < 40008; port++ {
		a, _, ok := ft.FromEndpoint(7, tcp("10.1.0.5", port, "203.0.113.7", 443, tcpFlagSYN))
		require.True(t, ok)
		seen[a] = true
	}
	assert.Equal(t, map[netip.Addr]bool{netip.MustParseAddr("10.0.9.1"): true, netip.MustParseAddr("10.0.9.3"): true}, seen)

	ft.Apply(gwlbCfg(StickinessFiveTuple, tgt("10.0.9.2", "draining")))
	_, _, ok := ft.FromEndpoint(7, tcp("10.1.0.5", 1, "203.0.113.7", 443, tcpFlagSYN))
	assert.False(t, ok)
}

// A returned packet is accepted only from the appliance the flow was sent to,
// with the flow's endpoint, cookie and tuple.
func TestFlowTable_ApplianceReturnRules(t *testing.T) {
	ft, clk := newTable(t, gwlbCfg(StickinessFiveTuple, tgt("10.0.9.1", "healthy")))
	syn := tcp("10.1.0.5", 40001, "203.0.113.7", 443, tcpFlagSYN)
	target, cookie, ok := ft.FromEndpoint(7, syn)
	require.True(t, ok)
	h := GENEVEHeader{Protocol: etherTypeIPv4, EndpointID: 7, FlowCookie: cookie}

	assert.True(t, ft.FromAppliance(target, h, syn))
	assert.True(t, ft.FromAppliance(target, h, reverse(syn, synAck)))

	wrongCookie, wrongEndpoint := h, h
	wrongCookie.FlowCookie++
	wrongEndpoint.EndpointID = 8
	assert.False(t, ft.FromAppliance(target, wrongCookie, syn), "unknown cookie")
	assert.False(t, ft.FromAppliance(target, wrongEndpoint, syn), "unknown endpoint")
	assert.False(t, ft.FromAppliance(netip.MustParseAddr("10.0.9.2"), h, syn), "another appliance")
	assert.False(t, ft.FromAppliance(target, h, tcp("10.1.0.5", 40002, "203.0.113.7", 443, tcpFlagACK)), "another tuple")
	assert.False(t, ft.FromAppliance(target, h, udp("10.1.0.6", 1, "10.2.0.9", 53)), "an appliance cannot start a flow")

	clk.advance(351 * time.Second)
	assert.False(t, ft.FromAppliance(target, h, syn), "expired flow")
}

func TestParseInner_IPv4AndIPv6(t *testing.T) {
	v4 := make([]byte, 40)
	v4[0], v4[9] = 0x45, ipProtoTCP
	copy(v4[12:], []byte{10, 1, 0, 5})
	copy(v4[16:], []byte{203, 0, 113, 7})
	copy(v4[20:], []byte{0x9c, 0x41, 0x01, 0xbb})
	v4[33] = tcpFlagSYN
	got, err := parseInner(v4)
	require.NoError(t, err)
	assert.Equal(t, tcp("10.1.0.5", 40001, "203.0.113.7", 443, tcpFlagSYN), got)

	v6 := make([]byte, 48)
	v6[0], v6[6] = 0x60, ipProtoUDP
	src, dst := netip.MustParseAddr("2001:db8::5").As16(), netip.MustParseAddr("2001:db8:1::9").As16()
	copy(v6[8:], src[:])
	copy(v6[24:], dst[:])
	copy(v6[40:], []byte{0x14, 0xe9, 0x00, 0x35})
	got, err = parseInner(v6)
	require.NoError(t, err)
	assert.Equal(t, udp("2001:db8::5", 5353, "2001:db8:1::9", 53), got)

	_, err = parseInner([]byte{0x45, 0})
	assert.ErrorIs(t, err, errInnerPacket)
}
