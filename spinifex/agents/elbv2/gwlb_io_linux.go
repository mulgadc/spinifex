//go:build linux

package elbv2

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// packetTrunk reads and writes frames on the trunk NIC with an AF_PACKET
// socket; the VLAN tag comes from the packet auxdata.
type packetTrunk struct {
	fd      int
	ifindex int
}

func openTrunk(mac string) (*packetTrunk, error) {
	hw, err := net.ParseMAC(mac)
	if err != nil {
		return nil, fmt.Errorf("trunk MAC: %w", err)
	}
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list interfaces: %w", err)
	}
	var ifi *net.Interface
	for i := range ifs {
		if ifs[i].HardwareAddr.String() == hw.String() {
			ifi = &ifs[i]
			break
		}
	}
	if ifi == nil {
		return nil, fmt.Errorf("no interface has MAC %s", mac)
	}
	if err := linkUp(ifi.Name); err != nil {
		return nil, err
	}
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW, int(htons(unix.ETH_P_ALL)))
	if err != nil {
		return nil, fmt.Errorf("packet socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ALL), Ifindex: ifi.Index}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("bind %s: %w", ifi.Name, err)
	}
	// Endpoint frames carry the endpoint's MAC, not the trunk's.
	if err := unix.SetsockoptPacketMreq(fd, unix.SOL_PACKET, unix.PACKET_ADD_MEMBERSHIP,
		&unix.PacketMreq{Ifindex: int32(ifi.Index), Type: unix.PACKET_MR_PROMISC}); err != nil { //nolint:gosec // kernel ifindex is an int32
		unix.Close(fd)
		return nil, fmt.Errorf("promiscuous %s: %w", ifi.Name, err)
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_AUXDATA, 1); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("packet auxdata: %w", err)
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, 4<<20); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("receive buffer: %w", err)
	}
	return &packetTrunk{fd: fd, ifindex: ifi.Index}, nil
}

// linkUp sets the trunk up: it has no address, so the guest init leaves it down.
func linkUp(name string) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("control socket: %w", err)
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return fmt.Errorf("trunk %s: %w", name, err)
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return fmt.Errorf("read %s flags: %w", name, err)
	}
	flags := ifr.Uint16()
	if flags&unix.IFF_UP != 0 {
		return nil
	}
	ifr.SetUint16(flags | unix.IFF_UP)
	if err := unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr); err != nil {
		return fmt.Errorf("set %s up: %w", name, err)
	}
	return nil
}

func (p *packetTrunk) ReadFrame(buf []byte) (int, uint16, error) {
	oob := make([]byte, unix.CmsgSpace(int(unsafe.Sizeof(unix.TpacketAuxdata{}))))
	for {
		n, oobn, _, from, err := unix.Recvmsg(p.fd, buf, oob, 0)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return 0, 0, err
		}
		if ll, ok := from.(*unix.SockaddrLinklayer); ok && ll.Pkttype == unix.PACKET_OUTGOING {
			continue
		}
		vlan := uint16(0)
		msgs, _ := unix.ParseSocketControlMessage(oob[:oobn])
		for _, m := range msgs {
			if m.Header.Level == unix.SOL_PACKET && m.Header.Type == unix.PACKET_AUXDATA && len(m.Data) >= int(unsafe.Sizeof(unix.TpacketAuxdata{})) {
				aux := (*unix.TpacketAuxdata)(unsafe.Pointer(&m.Data[0]))
				if aux.Status&unix.TP_STATUS_VLAN_VALID != 0 {
					vlan = aux.Vlan_tci & 0x0fff
				}
			}
		}
		// A tag the kernel left in the frame is taken out here.
		if vlan == 0 && n >= 18 && binary.BigEndian.Uint16(buf[12:14]) == 0x8100 {
			vlan = binary.BigEndian.Uint16(buf[14:16]) & 0x0fff
			copy(buf[12:], buf[16:n])
			n -= 4
		}
		return n, vlan, nil
	}
}

func (p *packetTrunk) WriteFrame(vlan uint16, frame []byte) error {
	if len(frame) < 14 {
		return fmt.Errorf("frame too short")
	}
	tagged := make([]byte, 0, len(frame)+4)
	tagged = append(tagged, frame[:12]...)
	tagged = binary.BigEndian.AppendUint16(tagged, 0x8100)
	tagged = binary.BigEndian.AppendUint16(tagged, vlan&0x0fff)
	tagged = append(tagged, frame[12:]...)
	return unix.Sendto(p.fd, tagged, 0, &unix.SockaddrLinklayer{Ifindex: p.ifindex})
}

func (p *packetTrunk) Close() error { return unix.Close(p.fd) }

// trunkARPProbe opens its own socket on the trunk, so the forwarder's reads
// are not disturbed, and waits for every endpoint's router to reply.
func trunkARPProbe(trunkMAC string, eps []GWLBEndpoint, wait time.Duration) map[int]bool {
	reached := map[int]bool{}
	t, err := openTrunk(trunkMAC)
	if err != nil {
		return reached
	}
	defer t.Close()
	type probe struct {
		mac    net.HardwareAddr
		router netip.Addr
	}
	byVLAN := map[uint16]probe{}
	for _, e := range eps {
		mac, err1 := net.ParseMAC(e.MAC)
		src, err2 := netip.ParseAddr(e.IP)
		router, err3 := netip.ParseAddr(e.RouterIP)
		if err1 != nil || err2 != nil || err3 != nil || !src.Is4() || !router.Is4() || e.VLAN <= 0 || e.VLAN > 4094 {
			continue
		}
		if t.WriteFrame(uint16(e.VLAN), buildARPRequest(mac, src, router)) == nil {
			byVLAN[uint16(e.VLAN)] = probe{mac: mac, router: router}
		}
	}
	deadline := time.Now().Add(wait)
	buf := make([]byte, 2048)
	for len(reached) < len(byVLAN) {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		tv := unix.NsecToTimeval(int64(left))
		if err := unix.SetsockoptTimeval(t.fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
			break
		}
		n, vlan, err := t.ReadFrame(buf)
		if errors.Is(err, unix.EAGAIN) {
			continue
		}
		if err != nil {
			break
		}
		if p, ok := byVLAN[vlan]; ok && isARPReplyFrom(buf[:n], p.mac, p.router) {
			reached[int(vlan)] = true
		}
	}
	return reached
}
