package dhcp

import (
	"errors"
	"fmt"
	"net"
	"time"
)

// NATS subjects for daemon ↔ vpcd DHCP RPCs. Non-AZ-prefixed: the
// bridge-owning vpcd is exactly one process per AZ.
const (
	TopicAcquire = "vpc.dhcp.acquire"
	TopicRelease = "vpc.dhcp.release"
	// TopicDrain asks the bridge-owning vpcd to DHCPRELEASE every lease it
	// currently holds. Invoked on cluster teardown so an env reset returns
	// its leases to the upstream pool instead of stranding them until TTL.
	TopicDrain = "vpc.dhcp.drain"
	// TopicLeaseChanged announces that a lease came back on a different
	// address. Flows the opposite way to the others — vpcd asks the daemon to
	// reconcile, because the records naming these addresses (an EIP's
	// PublicIp, an ENI's PublicIpAddress) live daemon-side.
	TopicLeaseChanged = "vpc.dhcp.lease-changed"
	// TopicOwnerCheck asks whether the resource a lease was taken for still
	// exists. Daemon-ward for the same reason as TopicLeaseChanged: vpcd holds
	// the leases, the daemon holds the records.
	TopicOwnerCheck = "vpc.dhcp.owner-check"
)

// LeaseChangedRequest asks the owner of a lease's resource record to move it
// onto NewIP. Purpose selects the owning record; ClientID is that record's id
// (an allocation id for EIPs, an ENI id for auto-assigned public IPs).
type LeaseChangedRequest struct {
	ClientID string `json:"client_id"`
	Purpose  string `json:"purpose"`
	PoolName string `json:"pool_name,omitempty"`
	VPCID    string `json:"vpc_id,omitempty"`
	OldIP    string `json:"old_ip"`
	NewIP    string `json:"new_ip"`
}

// LeaseChangedReply carries an empty Error on success. A failure means the
// record still names an address vpcd no longer holds, so callers surface it.
type LeaseChangedReply struct {
	Error string `json:"error,omitempty"`
}

// OwnerCheckRequest asks whether the resource behind a lease still exists.
// ClientID is the resource's own id for EIP and ENI-public leases; VPCID
// identifies a gateway LRP lease.
type OwnerCheckRequest struct {
	ClientID string `json:"client_id"`
	Purpose  string `json:"purpose"`
	VPCID    string `json:"vpc_id,omitempty"`
}

// OwnerCheckReply reports "alive", "gone" or "unknown". Anything the responder
// cannot answer stays unknown, which the reaper treats as keep — a lookup
// failure must never be read as a deletion.
type OwnerCheckReply struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// Wire values for OwnerCheckReply.Status.
const (
	OwnerStatusAlive   = "alive"
	OwnerStatusGone    = "gone"
	OwnerStatusUnknown = "unknown"
)

// ParseOwnerStatus maps a wire status onto OwnerStatus. Anything unrecognised
// is unknown, so a newer responder's verdict is never mistaken for "gone".
func ParseOwnerStatus(s string) OwnerStatus {
	switch s {
	case OwnerStatusAlive:
		return OwnerAlive
	case OwnerStatusGone:
		return OwnerGone
	default:
		return OwnerUnknown
	}
}

// acquireWireRequest is the JSON payload sent by daemon-side
// NATSClient.RequestAcquire and consumed by Manager.handleAcquireMsg.
type acquireWireRequest struct {
	Bridge      string `json:"bridge,omitempty"`
	ClientID    string `json:"client_id"`
	Hostname    string `json:"hostname,omitempty"`
	VendorClass string `json:"vendor_class,omitempty"`
	HWAddr      string `json:"hwaddr,omitempty"`
	UseIfaceMAC bool   `json:"use_iface_mac,omitempty"`
	Purpose     string `json:"purpose,omitempty"`
	PoolName    string `json:"pool_name,omitempty"`
	VPCID       string `json:"vpc_id,omitempty"`
}

// acquireWireReply carries either an error string or the resulting
// Lease. Empty Error means success; Lease may still be nil if the
// caller is the vpcd's own internal short-circuit (it isn't, currently).
type acquireWireReply struct {
	Error string     `json:"error,omitempty"`
	Lease *wireLease `json:"lease,omitempty"`
}

// releaseWireRequest carries either a ClientID or (PoolName, IP) for reverse-
// lookup. Daemon-side callers use IP (that's all Allocator.Release provides);
// in-process callers use ClientID.
type releaseWireRequest struct {
	ClientID string `json:"client_id,omitempty"`
	PoolName string `json:"pool_name,omitempty"`
	IP       string `json:"ip,omitempty"`
	// OwnerScoped marks a release made on behalf of an interface that is going
	// away, rather than one made by the address's own owner. Such a release must
	// never free an EIP: the lease is the only thing holding the address, and a
	// DHCP server gives no guarantee of handing it back. Absent on an older
	// caller, which reads as false and keeps the previous behaviour.
	OwnerScoped bool `json:"owner_scoped,omitempty"`
	// OwnerENIID names the interface the release is made for. Its lease is read
	// by key and freed only while it holds IP, so a replayed teardown cannot free
	// an address the server has since given to another interface.
	OwnerENIID string `json:"owner_eni_id,omitempty"`
}

// Code is machine-readable and lets callers branch on a condition without
// matching the human-readable Error text. A responder that predates Code omits
// it, which degrades to a plain error rather than misreporting one.
type releaseWireReply struct {
	Error string `json:"error,omitempty"`
	Code  string `json:"code,omitempty"`
}

// drainWireReply reports how many leases the responding vpcd released. The
// drain request itself carries no body — the manager drains its entire
// per-AZ lease store, so there are no parameters.
type drainWireReply struct {
	Released int    `json:"released"`
	Error    string `json:"error,omitempty"`
}

// wireLease is Lease in JSON-friendly form: dotted-quad IPs, MAC string,
// durations as nanoseconds.
type wireLease struct {
	Bridge        string        `json:"bridge,omitempty"`
	ClientID      string        `json:"client_id"`
	Hostname      string        `json:"hostname,omitempty"`
	VendorClass   string        `json:"vendor_class,omitempty"`
	HWAddr        string        `json:"hwaddr,omitempty"`
	UseIfaceMAC   bool          `json:"use_iface_mac,omitempty"`
	IP            string        `json:"ip,omitempty"`
	SubnetMask    string        `json:"subnet_mask,omitempty"`
	Routers       []string      `json:"routers,omitempty"`
	DNS           []string      `json:"dns,omitempty"`
	ServerID      string        `json:"server_id,omitempty"`
	AcquiredAt    time.Time     `json:"acquired"`
	LeaseDuration time.Duration `json:"lease_duration"`
	T1            time.Duration `json:"t1"`
	T2            time.Duration `json:"t2"`
	RawOffer      []byte        `json:"raw_offer,omitempty"`
	RawACK        []byte        `json:"raw_ack,omitempty"`
}

func toWireLease(l *Lease) *wireLease {
	if l == nil {
		return nil
	}
	return &wireLease{
		Bridge:        l.Bridge,
		ClientID:      l.ClientID,
		Hostname:      l.Hostname,
		VendorClass:   l.VendorClass,
		HWAddr:        l.HWAddr.String(),
		UseIfaceMAC:   l.UseIfaceMAC,
		IP:            ipToString(l.IP),
		SubnetMask:    maskToString(l.SubnetMask),
		Routers:       ipsToStrings(l.Routers),
		DNS:           ipsToStrings(l.DNS),
		ServerID:      ipToString(l.ServerID),
		AcquiredAt:    l.AcquiredAt,
		LeaseDuration: l.LeaseDuration,
		T1:            l.T1,
		T2:            l.T2,
		RawOffer:      l.RawOffer,
		RawACK:        l.RawACK,
	}
}

func fromWireLease(w *wireLease) (*Lease, error) {
	if w == nil {
		return nil, errors.New("nil wire lease")
	}
	l := &Lease{
		Bridge:        w.Bridge,
		ClientID:      w.ClientID,
		Hostname:      w.Hostname,
		VendorClass:   w.VendorClass,
		UseIfaceMAC:   w.UseIfaceMAC,
		AcquiredAt:    w.AcquiredAt,
		LeaseDuration: w.LeaseDuration,
		T1:            w.T1,
		T2:            w.T2,
		RawOffer:      w.RawOffer,
		RawACK:        w.RawACK,
	}
	if err := decodeLeaseAddrs(l, w.IP, w.SubnetMask, w.Routers, w.DNS, w.ServerID, w.HWAddr); err != nil {
		return nil, err
	}
	return l, nil
}

// decodeLeaseAddrs parses the address fields shared by the wire and KV lease
// formats into l. Unparseable routers and DNS servers are dropped.
func decodeLeaseAddrs(l *Lease, ip, mask string, routers, dns []string, serverID, hw string) error {
	if ip != "" {
		l.IP = net.ParseIP(ip)
	}
	if mask != "" {
		m, err := parseMask(mask)
		if err != nil {
			return fmt.Errorf("parse subnet_mask %q: %w", mask, err)
		}
		l.SubnetMask = m
	}
	for _, s := range routers {
		if r := net.ParseIP(s); r != nil {
			l.Routers = append(l.Routers, r)
		}
	}
	for _, s := range dns {
		if d := net.ParseIP(s); d != nil {
			l.DNS = append(l.DNS, d)
		}
	}
	if serverID != "" {
		l.ServerID = net.ParseIP(serverID)
	}
	if hw != "" {
		mac, err := net.ParseMAC(hw)
		if err != nil {
			return fmt.Errorf("parse hwaddr %q: %w", hw, err)
		}
		l.HWAddr = mac
	}
	return nil
}
