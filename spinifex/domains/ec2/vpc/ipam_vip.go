package vpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
)

// ErrInvalidVIPRequest means a load balancer address request named a subnet
// key, CIDR or mapping token that cannot identify one reservation.
var ErrInvalidVIPRequest = errors.New("invalid load balancer address request")

// ErrIPAMInconsistent means the stored subnet row contradicts the request or
// itself, so no single reservation can be chosen from it.
var ErrIPAMInconsistent = errors.New("IPAM row inconsistent")

// ErrVIPInUse means the requested load balancer address is already allocated
// to another owner in the subnet.
var ErrVIPInUse = errors.New("load balancer address already in use")

// ErrVIPTokenHoldsOther means the mapping token already holds a different
// address than the one requested.
var ErrVIPTokenHoldsOther = errors.New("mapping already holds a different address")

// ErrVIPNotUsable means the requested address is not a valid, usable address
// of the subnet.
var ErrVIPNotUsable = errors.New("requested load balancer address is not usable")

// ReserveVIP returns the private load balancer address held by token in the
// subnet, reserving the next free one if it holds none. The leader's row
// decides; an unknown write result is an error the next call recovers from.
func (m *IPAM) ReserveVIP(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return m.reserveVIP(ctx, PurposeLBVIP, subnetId, cidrBlock, token, "")
}

// ReserveVIPAt reserves the named address for token. It returns the address
// when token already holds it, and ErrVIPTokenHoldsOther when token holds
// another. An address that is not usable in the subnet is ErrVIPNotUsable and
// one held by another owner is ErrVIPInUse.
func (m *IPAM) ReserveVIPAt(ctx context.Context, subnetId, cidrBlock, token, requested string) (string, error) {
	if requested == "" {
		return "", fmt.Errorf("%w: empty address", ErrVIPNotUsable)
	}
	return m.reserveVIP(ctx, PurposeLBVIP, subnetId, cidrBlock, token, requested)
}

func (m *IPAM) reserveVIP(ctx context.Context, purpose, subnetId, cidrBlock, token, requested string) (string, error) {
	prefix, err := vipRequestPrefix(subnetId, cidrBlock, token)
	if err != nil {
		return "", err
	}
	if requested != "" {
		addr, perr := netip.ParseAddr(requested)
		if perr != nil || !addr.Is4() || addr.String() != requested || !isClaimableAddr(prefix, addr) {
			return "", fmt.Errorf("%w: %q in subnet %s", ErrVIPNotUsable, requested, prefix)
		}
	}
	for range ipamCASAttempts {
		record, rev, err := m.leaderGet(ctx, subnetId)
		switch {
		case errors.Is(err, kvstore.ErrNotFound):
			record, rev = &IPAMRecord{SubnetId: subnetId, CidrBlock: prefix.String()}, 0
		case err != nil:
			return "", err
		}
		if err := checkVIPRow(record, subnetId, prefix); err != nil {
			return "", err
		}
		held, err := vipHeldBy(record, prefix, purpose, token)
		if err != nil {
			return "", err
		}
		if held != "" && (requested == "" || held == requested) {
			return held, nil
		}
		if held != "" {
			return "", fmt.Errorf("%w: mapping %s holds %s, not %s", ErrVIPTokenHoldsOther, token, held, requested)
		}

		next := requested
		if requested == "" {
			if next, err = m.nextAvailableIP(record); err != nil {
				return "", err
			}
		} else if slices.ContainsFunc(record.Allocated, func(e IPEntry) bool { return e.IP == requested }) {
			return "", fmt.Errorf("%w: %s in subnet %s", ErrVIPInUse, requested, record.SubnetId)
		}
		record.Allocated = append(record.Allocated, IPEntry{IP: next, Purpose: purpose, OwnerID: token})
		if rev == 0 {
			_, err = m.store.Create(ctx, subnetId, record)
		} else {
			_, err = m.store.CompareAndSet(ctx, subnetId, record, rev)
		}
		switch {
		case err == nil:
			slog.InfoContext(ctx, "IPAM reserved load balancer address", "subnet", subnetId, "ip", next, "owner", token)
			return next, nil
		// A create that loses after reading a delete marker can return the
		// bare replicated-stream conflict code, which the store does not map.
		case errors.Is(err, kvstore.ErrExists), errors.Is(err, kvstore.ErrConflict),
			rev == 0 && kvstore.IsRevisionConflict(err):
			continue
		default:
			return "", err
		}
	}
	return "", fmt.Errorf("IPAM CAS exhausted for subnet %s after %d attempts", subnetId, ipamCASAttempts)
}

// vipRequestPrefix validates a request before any read and returns its
// canonical IPv4 prefix.
func vipRequestPrefix(subnetId, cidrBlock, token string) (netip.Prefix, error) {
	if !validLiteralKVKey(subnetId) {
		return netip.Prefix{}, fmt.Errorf("%w: subnet key %q is not a literal key", ErrInvalidVIPRequest, subnetId)
	}
	if token == "" {
		return netip.Prefix{}, fmt.Errorf("%w: empty mapping token", ErrInvalidVIPRequest)
	}
	prefix, err := netip.ParsePrefix(cidrBlock)
	if err != nil || !prefix.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("%w: %q is not an IPv4 CIDR", ErrInvalidVIPRequest, cidrBlock)
	}
	return prefix.Masked(), nil
}

// checkVIPRow refuses a stored row for another subnet or another prefix. A
// stored pool is never rebased onto the requested CIDR.
func checkVIPRow(record *IPAMRecord, subnetId string, prefix netip.Prefix) error {
	if record.SubnetId != subnetId {
		return fmt.Errorf("%w: row for subnet %s names subnet %q", ErrIPAMInconsistent, subnetId, record.SubnetId)
	}
	stored, err := netip.ParsePrefix(record.CidrBlock)
	if err != nil || stored.Masked() != prefix {
		return fmt.Errorf("%w: subnet %s holds CIDR %q, not %s", ErrIPAMInconsistent, subnetId, record.CidrBlock, prefix)
	}
	return nil
}

// vipHeldBy returns the address token already holds, or "" if it holds none.
// Two entries for the token, or one at an unusable or shared address, leave
// no single answer, so they are refused rather than one of them chosen.
func vipHeldBy(record *IPAMRecord, prefix netip.Prefix, purpose, token string) (string, error) {
	held, matches := "", 0
	for _, entry := range record.Allocated {
		if entry.Purpose != purpose || entry.OwnerID != token {
			continue
		}
		matches++
		held = entry.IP
	}
	switch {
	case matches == 0:
		return "", nil
	case matches > 1:
		return "", fmt.Errorf("%w: mapping %s holds more than one address in subnet %s", ErrIPAMInconsistent, token, record.SubnetId)
	}
	addr, err := netip.ParseAddr(held)
	if err != nil || !isClaimableAddr(prefix, addr) || addr.String() != held {
		return "", fmt.Errorf("%w: mapping %s holds unusable address %q in subnet %s", ErrIPAMInconsistent, token, held, record.SubnetId)
	}
	shared := 0
	for _, entry := range record.Allocated {
		if entry.IP == held {
			shared++
		}
	}
	if shared > 1 {
		return "", fmt.Errorf("%w: address %s of mapping %s is also allocated elsewhere in subnet %s", ErrIPAMInconsistent, held, token, record.SubnetId)
	}
	return held, nil
}

// ReleaseVIP frees the load balancer address ip only while token holds it in
// the subnet, by CAS at the leader's revision. Anything else at that address
// is left alone, so a replayed or stale release cannot free a replacement.
func (m *IPAM) ReleaseVIP(ctx context.Context, subnetId, ip, token string) error {
	return m.releaseOwned(ctx, PurposeLBVIP, subnetId, ip, token)
}

func (m *IPAM) releaseOwned(ctx context.Context, purpose, subnetId, ip, token string) error {
	if !validLiteralKVKey(subnetId) {
		return fmt.Errorf("%w: subnet key %q is not a literal key", ErrInvalidVIPRequest, subnetId)
	}
	if token == "" {
		return fmt.Errorf("%w: empty mapping token", ErrInvalidVIPRequest)
	}
	if addr, err := netip.ParseAddr(ip); err != nil || !addr.Is4() || addr.String() != ip {
		return fmt.Errorf("%w: %q is not an IPv4 address", ErrInvalidVIPRequest, ip)
	}
	for range ipamCASAttempts {
		record, rev, err := m.leaderGet(ctx, subnetId)
		if errors.Is(err, kvstore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		i, err := vipEntryAt(record, subnetId, ip, purpose, token)
		if err != nil || i < 0 {
			return err
		}
		record.Allocated = slices.Delete(record.Allocated, i, i+1)
		_, err = m.store.CompareAndSet(ctx, subnetId, record, rev)
		switch {
		case err == nil:
			slog.InfoContext(ctx, "IPAM released load balancer address", "subnet", subnetId, "ip", ip, "owner", token)
			return nil
		case !errors.Is(err, kvstore.ErrConflict):
			return err
		}
	}
	return fmt.Errorf("IPAM CAS exhausted for subnet %s after %d attempts", subnetId, ipamCASAttempts)
}

// vipEntryAt returns the index of token's entry of the purpose at ip, or -1 if token
// does not hold ip. A row naming another subnet, or a second entry at ip, is
// ambiguous ownership and refused rather than released.
func vipEntryAt(record *IPAMRecord, subnetId, ip, purpose, token string) (int, error) {
	if record.SubnetId != subnetId {
		return -1, fmt.Errorf("%w: row for subnet %s names subnet %q", ErrIPAMInconsistent, subnetId, record.SubnetId)
	}
	found, atIP := -1, 0
	for i, entry := range record.Allocated {
		if entry.IP != ip {
			continue
		}
		atIP++
		if entry.Purpose == purpose && entry.OwnerID == token {
			found = i
		}
	}
	if found >= 0 && atIP > 1 {
		return -1, fmt.Errorf("%w: address %s of mapping %s has more than one entry in subnet %s", ErrIPAMInconsistent, ip, token, subnetId)
	}
	return found, nil
}

// LookupVIP returns the private load balancer address token holds in the
// subnet at the leader, or "" when it holds none. It never writes; a row that
// contradicts the request or itself is ErrIPAMInconsistent.
func (m *IPAM) LookupVIP(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return m.lookupOwned(ctx, PurposeLBVIP, subnetId, cidrBlock, token)
}

func (m *IPAM) lookupOwned(ctx context.Context, purpose, subnetId, cidrBlock, token string) (string, error) {
	prefix, err := vipRequestPrefix(subnetId, cidrBlock, token)
	if err != nil {
		return "", err
	}
	record, _, err := m.leaderGet(ctx, subnetId)
	if errors.Is(err, kvstore.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err := checkVIPRow(record, subnetId, prefix); err != nil {
		return "", err
	}
	return vipHeldBy(record, prefix, purpose, token)
}

// ReserveHealthSource returns the health check source address held by token in
// the subnet, reserving the next free one if it holds none.
func (m *IPAM) ReserveHealthSource(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return m.reserveVIP(ctx, PurposeNLBHealth, subnetId, cidrBlock, token, "")
}

// LookupHealthSource returns the health check source address token holds in
// the subnet, or "" when it holds none. It never writes.
func (m *IPAM) LookupHealthSource(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return m.lookupOwned(ctx, PurposeNLBHealth, subnetId, cidrBlock, token)
}

// ReleaseHealthSource frees the health check source address ip only while
// token holds it in the subnet.
func (m *IPAM) ReleaseHealthSource(ctx context.Context, subnetId, ip, token string) error {
	return m.releaseOwned(ctx, PurposeNLBHealth, subnetId, ip, token)
}

// ReserveProbeSource returns the probe port address held by token in the
// subnet, reserving the next free one if it holds none.
func (m *IPAM) ReserveProbeSource(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return m.reserveVIP(ctx, PurposeNLBProbe, subnetId, cidrBlock, token, "")
}

// LookupProbeSource returns the probe port address token holds in the subnet,
// or "" when it holds none. It never writes.
func (m *IPAM) LookupProbeSource(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return m.lookupOwned(ctx, PurposeNLBProbe, subnetId, cidrBlock, token)
}

// ReleaseProbeSource frees the probe port address ip only while token holds it
// in the subnet.
func (m *IPAM) ReleaseProbeSource(ctx context.Context, subnetId, ip, token string) error {
	return m.releaseOwned(ctx, PurposeNLBProbe, subnetId, ip, token)
}

// ReserveVIP reserves, or recovers, the private load balancer address of token
// in the subnet.
func (s *VPCServiceImpl) ReserveVIP(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return s.ipam.ReserveVIP(ctx, subnetId, cidrBlock, token)
}

// ReserveVIPAt reserves the named private load balancer address for token in
// the subnet.
func (s *VPCServiceImpl) ReserveVIPAt(ctx context.Context, subnetId, cidrBlock, token, requested string) (string, error) {
	return s.ipam.ReserveVIPAt(ctx, subnetId, cidrBlock, token, requested)
}

// LookupVIP returns the private load balancer address token holds in the
// subnet, or "" when it holds none. It never writes.
func (s *VPCServiceImpl) LookupVIP(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return s.ipam.LookupVIP(ctx, subnetId, cidrBlock, token)
}

// ReleaseVIP frees the load balancer address ip in the subnet only while token
// holds it.
func (s *VPCServiceImpl) ReleaseVIP(ctx context.Context, subnetId, ip, token string) error {
	return s.ipam.ReleaseVIP(ctx, subnetId, ip, token)
}

// ReserveHealthSource reserves, or recovers, the health check source address of
// token in the subnet.
func (s *VPCServiceImpl) ReserveHealthSource(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return s.ipam.ReserveHealthSource(ctx, subnetId, cidrBlock, token)
}

// LookupHealthSource returns the health check source address token holds in the
// subnet, or "" when it holds none. It never writes.
func (s *VPCServiceImpl) LookupHealthSource(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return s.ipam.LookupHealthSource(ctx, subnetId, cidrBlock, token)
}

// ReleaseHealthSource frees the health check source address ip in the subnet
// only while token holds it.
func (s *VPCServiceImpl) ReleaseHealthSource(ctx context.Context, subnetId, ip, token string) error {
	return s.ipam.ReleaseHealthSource(ctx, subnetId, ip, token)
}

// ReserveProbeSource reserves, or recovers, the probe port address of token in
// the subnet.
func (s *VPCServiceImpl) ReserveProbeSource(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return s.ipam.ReserveProbeSource(ctx, subnetId, cidrBlock, token)
}

// LookupProbeSource returns the probe port address token holds in the subnet,
// or "" when it holds none. It never writes.
func (s *VPCServiceImpl) LookupProbeSource(ctx context.Context, subnetId, cidrBlock, token string) (string, error) {
	return s.ipam.LookupProbeSource(ctx, subnetId, cidrBlock, token)
}

// ReleaseProbeSource frees the probe port address ip in the subnet only while
// token holds it.
func (s *VPCServiceImpl) ReleaseProbeSource(ctx context.Context, subnetId, ip, token string) error {
	return s.ipam.ReleaseProbeSource(ctx, subnetId, ip, token)
}
