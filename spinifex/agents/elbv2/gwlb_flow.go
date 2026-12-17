package elbv2

import (
	"encoding/binary"
	"errors"
	"hash/fnv"
	"net/netip"
	"sync"
	"time"
)

const (
	ipProtoTCP  = 6
	ipProtoUDP  = 17
	ipProtoSCTP = 132
	tcpFlagSYN  = 0x02
	tcpFlagACK  = 0x10
)

var errInnerPacket = errors.New("gwlb: inner packet is not a valid IPv4 or IPv6 packet")

// innerTuple is the flow identity of an inner packet as it travels.
type innerTuple struct {
	Proto            uint8
	Src, Dst         netip.Addr
	SrcPort, DstPort uint16
	TCPFlags         uint8
}

// parseInner reads the tuple of an IPv4 or IPv6 packet. Ports are read only
// for TCP, UDP and SCTP on the first fragment.
func parseInner(pkt []byte) (innerTuple, error) {
	var t innerTuple
	var l4 []byte
	switch {
	case len(pkt) >= 20 && pkt[0]>>4 == 4:
		ihl := int(pkt[0]&0x0f) * 4
		if ihl < 20 || len(pkt) < ihl {
			return t, errInnerPacket
		}
		t.Proto = pkt[9]
		t.Src = netip.AddrFrom4([4]byte(pkt[12:16]))
		t.Dst = netip.AddrFrom4([4]byte(pkt[16:20]))
		if binary.BigEndian.Uint16(pkt[6:])&0x1fff == 0 {
			l4 = pkt[ihl:]
		}
	case len(pkt) >= 40 && pkt[0]>>4 == 6:
		t.Proto = pkt[6]
		t.Src = netip.AddrFrom16([16]byte(pkt[8:24]))
		t.Dst = netip.AddrFrom16([16]byte(pkt[24:40]))
		l4 = pkt[40:]
	default:
		return t, errInnerPacket
	}
	switch t.Proto {
	case ipProtoTCP, ipProtoUDP, ipProtoSCTP:
		if len(l4) >= 4 {
			t.SrcPort = binary.BigEndian.Uint16(l4[0:])
			t.DstPort = binary.BigEndian.Uint16(l4[2:])
		}
		if t.Proto == ipProtoTCP && len(l4) >= 14 {
			t.TCPFlags = l4[13]
		}
	}
	return t, nil
}

// flowKey is the bidirectional identity of a flow: the request and its
// response give the same key.
type flowKey struct {
	Endpoint uint64
	Proto    uint8
	A, B     netip.Addr
	AP, BP   uint16
}

func keyOf(endpoint uint64, t innerTuple) flowKey {
	k := flowKey{Endpoint: endpoint, Proto: t.Proto, A: t.Src, AP: t.SrcPort, B: t.Dst, BP: t.DstPort}
	if c := k.A.Compare(k.B); c > 0 || (c == 0 && k.AP > k.BP) {
		k.A, k.B, k.AP, k.BP = k.B, k.A, k.BP, k.AP
	}
	return k
}

type cookieKey struct {
	Endpoint uint64
	Cookie   uint32
}

type flow struct {
	key    flowKey
	target netip.Addr
	cookie uint32
	last   time.Time
}

type flowTarget struct {
	addr   netip.Addr
	health string
}

// FlowTable keeps the gateway load balancer flows of one node. A new flow
// takes a target by a symmetric hash of its stickiness tuple; a returned
// packet is accepted only when its endpoint, cookie and tuple match a flow.
type FlowTable struct {
	mu       sync.Mutex
	now      func() time.Time
	rand     func() uint32
	cfg      GWLBConfig
	targets  []flowTarget
	byAddr   map[netip.Addr]flowTarget
	flows    map[flowKey]*flow
	byCookie map[cookieKey]*flow
}

// NewFlowTable returns an empty table; now and rand are injected for tests.
func NewFlowTable(now func() time.Time, rand func() uint32) *FlowTable {
	return &FlowTable{now: now, rand: rand, byAddr: map[netip.Addr]flowTarget{}, flows: map[flowKey]*flow{}, byCookie: map[cookieKey]*flow{}}
}

// Apply replaces the configuration. Existing flows keep their targets under
// the failover rules on their next packet.
func (ft *FlowTable) Apply(cfg GWLBConfig) {
	targets := make([]flowTarget, 0, len(cfg.Targets))
	byAddr := make(map[netip.Addr]flowTarget, len(cfg.Targets))
	for _, t := range cfg.Targets {
		addr, err := netip.ParseAddr(t.Address)
		if err != nil {
			continue
		}
		ft := flowTarget{addr: addr, health: t.Health}
		targets = append(targets, ft)
		byAddr[addr] = ft
	}
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.cfg, ft.targets, ft.byAddr = cfg, targets, byAddr
}

// FromEndpoint returns the target and cookie for a packet that arrived from
// an endpoint, or false when the packet is dropped.
func (ft *FlowTable) FromEndpoint(endpoint uint64, t innerTuple) (netip.Addr, uint32, bool) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	now := ft.now()
	key := keyOf(endpoint, t)
	f := ft.flows[key]
	if f != nil && ft.expired(f, now) {
		ft.remove(f)
		f = nil
	}
	if f == nil {
		// After expiry, or for a flow never seen, only a TCP SYN starts one.
		if t.Proto == ipProtoTCP && t.TCPFlags&(tcpFlagSYN|tcpFlagACK) != tcpFlagSYN {
			return netip.Addr{}, 0, false
		}
		target, ok := ft.pick(t)
		if !ok {
			return netip.Addr{}, 0, false
		}
		f = &flow{key: key, target: target, cookie: ft.newCookie(endpoint)}
		ft.flows[key] = f
		ft.byCookie[cookieKey{endpoint, f.cookie}] = f
	} else if !ft.keeps(f.target) {
		target, ok := ft.pick(t)
		if !ok {
			return netip.Addr{}, 0, false
		}
		f.target = target
	}
	f.last = now
	return f.target, f.cookie, true
}

// FromAppliance reports whether a packet the appliance at src returned
// belongs to a live flow that was sent to it.
func (ft *FlowTable) FromAppliance(src netip.Addr, h GENEVEHeader, t innerTuple) bool {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	now := ft.now()
	f := ft.byCookie[cookieKey{h.EndpointID, h.FlowCookie}]
	if f == nil || ft.expired(f, now) || f.key != keyOf(h.EndpointID, t) || f.target != src {
		return false
	}
	f.last = now
	return true
}

// Sweep removes expired flows.
func (ft *FlowTable) Sweep() {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	now := ft.now()
	for _, f := range ft.flows {
		if ft.expired(f, now) {
			ft.remove(f)
		}
	}
}

// Len is the number of flows in the table.
func (ft *FlowTable) Len() int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return len(ft.flows)
}

func (ft *FlowTable) expired(f *flow, now time.Time) bool {
	idle := ft.cfg.OtherIdleTimeoutSeconds
	if f.key.Proto == ipProtoTCP {
		idle = ft.cfg.TCPIdleTimeoutSeconds
	}
	return now.Sub(f.last) > time.Duration(idle)*time.Second
}

func (ft *FlowTable) remove(f *flow) {
	delete(ft.flows, f.key)
	delete(ft.byCookie, cookieKey{f.key.Endpoint, f.cookie})
}

// keeps reports whether an existing flow stays on its target. A draining
// target keeps its flows through the delay; once it is gone, only rebalance
// moves them.
func (ft *FlowTable) keeps(addr netip.Addr) bool {
	t, ok := ft.byAddr[addr]
	switch {
	case !ok:
		return ft.cfg.FailoverOnDeregistration != FailoverRebalance
	case t.health == HealthUnhealthy:
		return ft.cfg.FailoverOnUnhealthy != FailoverRebalance
	}
	return true
}

// pick chooses a healthy target by the stickiness hash, or any target that is
// not draining at random when none is healthy.
func (ft *FlowTable) pick(t innerTuple) (netip.Addr, bool) {
	var healthy []netip.Addr
	for _, c := range ft.targets {
		if c.health == HealthHealthy {
			healthy = append(healthy, c.addr)
		}
	}
	if len(healthy) > 0 {
		return healthy[ft.stickyHash(t)%uint64(len(healthy))], true
	}
	var open []netip.Addr
	for _, c := range ft.targets {
		if c.health != HealthDraining {
			open = append(open, c.addr)
		}
	}
	if len(open) == 0 {
		return netip.Addr{}, false
	}
	return open[int(ft.rand())%len(open)], true
}

// stickyHash hashes the stickiness tuple in a direction-free form, so both
// directions of a flow take the same target.
func (ft *FlowTable) stickyHash(t innerTuple) uint64 {
	k := keyOf(0, t)
	h := fnv.New64a()
	switch ft.cfg.Stickiness {
	case StickinessTwoTuple:
		writeAddr(h, k.A)
		writeAddr(h, k.B)
	case StickinessThreeTuple:
		a, b := t.Src, t.Dst
		if a.Compare(b) > 0 {
			a, b = b, a
		}
		_, _ = h.Write([]byte{t.Proto})
		writeAddr(h, a)
		writeAddr(h, b)
	default:
		var ports [4]byte
		binary.BigEndian.PutUint16(ports[0:], k.AP)
		binary.BigEndian.PutUint16(ports[2:], k.BP)
		_, _ = h.Write([]byte{k.Proto})
		_, _ = h.Write(ports[:])
		writeAddr(h, k.A)
		writeAddr(h, k.B)
	}
	return h.Sum64()
}

func writeAddr(h interface{ Write([]byte) (int, error) }, a netip.Addr) {
	b := a.As16()
	_, _ = h.Write(b[:])
}

// newCookie returns a cookie no live flow of the endpoint uses.
func (ft *FlowTable) newCookie(endpoint uint64) uint32 {
	for {
		c := ft.rand()
		if _, used := ft.byCookie[cookieKey{endpoint, c}]; !used {
			return c
		}
	}
}
