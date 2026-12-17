package elbv2

import (
	"encoding/binary"
	"errors"
)

// GENEVE as a gateway load balancer sends it: version 0, an inner IPv4 or IPv6
// packet with no Ethernet header, and three options of class 0x0108.
const (
	GENEVEPort            = 6081
	geneveOptionClassGWLB = 0x0108
	geneveOptEndpointID   = 1
	geneveOptAttachmentID = 2
	geneveOptFlowCookie   = 3
	etherTypeIPv4         = 0x0800
	etherTypeIPv6         = 0x86DD
	// geneveGWLBHeaderLen is the base header and the three options.
	geneveGWLBHeaderLen = 8 + (4 + 8) + (4 + 8) + (4 + 4)
)

var (
	errGENEVEShort    = errors.New("geneve: packet too short")
	errGENEVEVersion  = errors.New("geneve: bad version")
	errGENEVEOptLen   = errors.New("geneve: options overrun packet")
	errGENEVEProtocol = errors.New("geneve: inner protocol is not IPv4 or IPv6")
	errGENEVEOptions  = errors.New("geneve: missing gateway load balancer options")
)

// GENEVEHeader is the gateway load balancer metadata of one packet.
type GENEVEHeader struct {
	Protocol     uint16
	EndpointID   uint64
	AttachmentID uint64
	FlowCookie   uint32
}

// AppendGENEVE appends the header and inner packet to dst.
func AppendGENEVE(dst []byte, h GENEVEHeader, inner []byte) []byte {
	var hdr [geneveGWLBHeaderLen]byte
	hdr[0] = (geneveGWLBHeaderLen - 8) / 4
	binary.BigEndian.PutUint16(hdr[2:], h.Protocol)
	off := 8
	putOpt := func(typ byte, n int) []byte {
		binary.BigEndian.PutUint16(hdr[off:], geneveOptionClassGWLB)
		hdr[off+2] = typ
		hdr[off+3] = byte(n / 4) //nolint:gosec // n is a fixed option size
		data := hdr[off+4 : off+4+n]
		off += 4 + n
		return data
	}
	binary.BigEndian.PutUint64(putOpt(geneveOptEndpointID, 8), h.EndpointID)
	binary.BigEndian.PutUint64(putOpt(geneveOptAttachmentID, 8), h.AttachmentID)
	binary.BigEndian.PutUint32(putOpt(geneveOptFlowCookie, 4), h.FlowCookie)
	dst = append(dst, hdr[:]...)
	return append(dst, inner...)
}

// ParseGENEVE reads a GENEVE packet by the rules an appliance applies, and
// returns the header and the inner packet.
func ParseGENEVE(pkt []byte) (GENEVEHeader, []byte, error) {
	var h GENEVEHeader
	if len(pkt) < 8 {
		return h, nil, errGENEVEShort
	}
	if pkt[0]&0xc0 != 0 {
		return h, nil, errGENEVEVersion
	}
	optLen := int(pkt[0]&0x3f) * 4
	if optLen > len(pkt)-8 {
		return h, nil, errGENEVEOptLen
	}
	h.Protocol = binary.BigEndian.Uint16(pkt[2:])
	if h.Protocol != etherTypeIPv4 && h.Protocol != etherTypeIPv6 {
		return h, nil, errGENEVEProtocol
	}
	end := 8 + optLen
	var haveID, haveAttach, haveCookie bool
	for off := 8; end-off >= 4; {
		class := binary.BigEndian.Uint16(pkt[off:])
		typ := pkt[off+2]
		n := int(pkt[off+3]&0x1f) * 4
		if end-off-4 < n {
			break
		}
		data := pkt[off+4 : off+4+n]
		if class == geneveOptionClassGWLB {
			switch {
			case typ == geneveOptEndpointID && n == 8:
				h.EndpointID, haveID = binary.BigEndian.Uint64(data), true
			case typ == geneveOptAttachmentID && n == 8:
				h.AttachmentID, haveAttach = binary.BigEndian.Uint64(data), true
			case typ == geneveOptFlowCookie && n == 4:
				h.FlowCookie, haveCookie = binary.BigEndian.Uint32(data), true
			}
		}
		off += 4 + n
	}
	if !haveID || !haveAttach || !haveCookie {
		return h, nil, errGENEVEOptions
	}
	return h, pkt[end:], nil
}
