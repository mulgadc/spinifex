package elbv2

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
)

// frameIO carries Ethernet frames on the trunk NIC. The VLAN tag is outside
// the frame: the kernel strips it on receive and the writer inserts it.
type frameIO interface {
	ReadFrame(buf []byte) (n int, vlan uint16, err error)
	WriteFrame(vlan uint16, frame []byte) error
}

// geneveIO carries GENEVE over UDP between the GWLB interface and the appliances.
type geneveIO interface {
	ReadFrom(buf []byte) (int, netip.AddrPort, error)
	WriteTo(b []byte, dst netip.AddrPort) error
}

type gwlbEndpoint struct {
	id        uint64
	vlan      uint16
	mac       net.HardwareAddr
	routerMAC net.HardwareAddr
}

type endpointSet struct {
	byVLAN map[uint16]*gwlbEndpoint
	byID   map[uint64]*gwlbEndpoint
}

// ForwarderStats counts packet outcomes for the node log.
type ForwarderStats struct {
	ToAppliance, ToEndpoint, Dropped atomic.Uint64
}

// Forwarder moves packets between GWLB endpoints and appliances under one
// flow table.
type Forwarder struct {
	flows     *FlowTable
	endpoints atomic.Pointer[endpointSet]
	frames    frameIO
	geneve    geneveIO
	bufPool   sync.Pool
	Stats     ForwarderStats
}

// NewForwarder returns a forwarder over the given table and I/O.
func NewForwarder(flows *FlowTable, frames frameIO, gnv geneveIO) *Forwarder {
	f := &Forwarder{flows: flows, frames: frames, geneve: gnv}
	f.bufPool.New = func() any { b := make([]byte, 0, 9216); return &b }
	f.endpoints.Store(&endpointSet{byVLAN: map[uint16]*gwlbEndpoint{}, byID: map[uint64]*gwlbEndpoint{}})
	return f
}

// Apply replaces the endpoints and the flow table configuration.
func (f *Forwarder) Apply(cfg GWLBConfig) {
	set := &endpointSet{byVLAN: map[uint16]*gwlbEndpoint{}, byID: map[uint64]*gwlbEndpoint{}}
	for _, e := range cfg.Endpoints {
		mac, err1 := net.ParseMAC(e.MAC)
		router, err2 := net.ParseMAC(e.RouterMAC)
		if err1 != nil || err2 != nil || e.VLAN <= 0 || e.VLAN > 4094 {
			slog.Warn("GWLB endpoint skipped: bad MAC or VLAN", "endpoint", e.ID, "vlan", e.VLAN)
			continue
		}
		ep := &gwlbEndpoint{id: e.ID, vlan: uint16(e.VLAN), mac: mac, routerMAC: router}
		set.byVLAN[ep.vlan] = ep
		set.byID[ep.id] = ep
	}
	f.endpoints.Store(set)
	f.flows.Apply(cfg)
}

// gwlbMaxInner is the largest inner IP packet a GWLB carries, as AWS sets it.
const gwlbMaxInner = 8500

// handleFrame forwards one frame from an endpoint VLAN to its appliance.
func (f *Forwarder) handleFrame(vlan uint16, frame []byte) {
	ep := f.endpoints.Load().byVLAN[vlan]
	if ep == nil || len(frame) < 14 || !bytes.Equal(frame[0:6], ep.mac) {
		f.Stats.Dropped.Add(1)
		return
	}
	etherType := binary.BigEndian.Uint16(frame[12:14])
	if etherType != etherTypeIPv4 && etherType != etherTypeIPv6 {
		f.Stats.Dropped.Add(1)
		return
	}
	inner := frame[14:]
	if len(inner) > gwlbMaxInner {
		f.Stats.Dropped.Add(1)
		return
	}
	t, err := parseInner(inner)
	if err != nil {
		f.Stats.Dropped.Add(1)
		return
	}
	target, cookie, ok := f.flows.FromEndpoint(ep.id, t)
	if !ok {
		f.Stats.Dropped.Add(1)
		return
	}
	bp, _ := f.bufPool.Get().(*[]byte)
	defer f.bufPool.Put(bp)
	*bp = AppendGENEVE((*bp)[:0], GENEVEHeader{Protocol: etherType, EndpointID: ep.id, FlowCookie: cookie}, inner)
	if err := f.geneve.WriteTo(*bp, netip.AddrPortFrom(target, GENEVEPort)); err != nil {
		f.Stats.Dropped.Add(1)
		return
	}
	f.Stats.ToAppliance.Add(1)
}

// handleGENEVE forwards one packet an appliance returned to its endpoint.
func (f *Forwarder) handleGENEVE(src netip.AddrPort, pkt []byte) {
	h, inner, err := ParseGENEVE(pkt)
	if err != nil {
		f.Stats.Dropped.Add(1)
		return
	}
	ep := f.endpoints.Load().byID[h.EndpointID]
	if ep == nil {
		f.Stats.Dropped.Add(1)
		return
	}
	t, err := parseInner(inner)
	if err != nil || !f.flows.FromAppliance(src.Addr().Unmap(), h, t) {
		f.Stats.Dropped.Add(1)
		return
	}
	bp, _ := f.bufPool.Get().(*[]byte)
	defer f.bufPool.Put(bp)
	b := append((*bp)[:0], ep.routerMAC...)
	b = append(b, ep.mac...)
	b = binary.BigEndian.AppendUint16(b, h.Protocol)
	b = append(b, inner...)
	*bp = b
	if err := f.frames.WriteFrame(ep.vlan, b); err != nil {
		f.Stats.Dropped.Add(1)
		return
	}
	f.Stats.ToEndpoint.Add(1)
}

// serveFrames reads trunk frames until the reader fails.
func (f *Forwarder) serveFrames() error {
	buf := make([]byte, 65536)
	for {
		n, vlan, err := f.frames.ReadFrame(buf)
		if err != nil {
			return err
		}
		f.handleFrame(vlan, buf[:n])
	}
}

// serveGENEVE reads appliance packets until the reader fails.
func (f *Forwarder) serveGENEVE() error {
	buf := make([]byte, 65536)
	for {
		n, src, err := f.geneve.ReadFrom(buf)
		if err != nil {
			return err
		}
		f.handleGENEVE(src, buf[:n])
	}
}
