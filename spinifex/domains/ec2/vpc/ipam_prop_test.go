//test:in-package — the model drives the package's setupTestIPAM fixture and its shared JetStream.
package vpc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"

	"pgregory.net/rapid"
)

// propPrefixBits is the smallest subnet AWS accepts: 11 usable addresses, so a
// short random sequence fills the pool and then releases and reclaims from it.
const propPrefixBits = 28

var propLegacyPurposes = []string{PurposeENIPrimary, PurposeENIPublic, PurposeEIP, PurposeIGWLRP}

// ipamModel is the expected address ledger of one subnet. It derives the usable
// range with integer arithmetic so it does not reuse the allocator's own checks.
type ipamModel struct {
	ctx     context.Context
	ipam    *IPAM
	subnet  string
	cidr    string
	network uint32
	entries map[string]IPEntry
}

func u32Addr(v uint32) string {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return netip.AddrFrom4(b).String()
}

func (m *ipamModel) size() uint32 { return 1 << (32 - propPrefixBits) }

// usable lists the host addresses AWS hands out: network + 4 up to broadcast - 1.
func (m *ipamModel) usable() []string {
	var out []string
	for v := m.network + 4; v < m.network+m.size()-1; v++ {
		out = append(out, u32Addr(v))
	}
	return out
}

func (m *ipamModel) free() []string {
	return slices.DeleteFunc(m.usable(), func(ip string) bool { _, ok := m.entries[ip]; return ok })
}

func (m *ipamModel) allocated() []string {
	out := make([]string, 0, len(m.entries))
	for ip := range m.entries {
		out = append(out, ip)
	}
	slices.Sort(out)
	return out
}

func (m *ipamModel) drawOwner(t *rapid.T) (string, string) {
	purpose := rapid.SampledFrom(propLegacyPurposes).Draw(t, "purpose")
	owner := rapid.StringMatching(`(eni|eipalloc|igw)-[0-9a-f]{4}`).Draw(t, "owner")
	return purpose, owner
}

func (m *ipamModel) allocate(t *rapid.T) {
	purpose, owner := m.drawOwner(t)
	wantFree := len(m.free()) > 0
	ip, err := m.ipam.AllocateIP(m.ctx, m.subnet, m.cidr, purpose, owner)
	if !wantFree {
		if err == nil {
			t.Fatalf("AllocateIP on a full %s returned %s, want an exhaustion error", m.cidr, ip)
		}
		return
	}
	if err != nil {
		t.Logf("AllocateIP error: %v", err)
		t.Fatalf("AllocateIP with %d free addresses returned an error", len(m.free()))
	}
	if !slices.Contains(m.free(), ip) {
		t.Fatalf("AllocateIP returned %s, which is not a free usable address of %s", ip, m.cidr)
	}
	m.entries[ip] = IPEntry{IP: ip, Purpose: purpose, OwnerID: owner}
}

func (m *ipamModel) Allocate(t *rapid.T) { m.allocate(t) }

// AllocateMany models a multi-instance launch, and makes a full pool a common state.
func (m *ipamModel) AllocateMany(t *rapid.T) {
	for range rapid.IntRange(1, len(m.usable())).Draw(t, "count") {
		m.allocate(t)
	}
}

func (m *ipamModel) Claim(t *rapid.T) {
	purpose, owner := m.drawOwner(t)
	kinds := []string{"reserved", "broadcast", "outside"}
	if len(m.free()) > 0 {
		kinds = append(kinds, "free")
	}
	if len(m.entries) > 0 {
		kinds = append(kinds, "allocated")
	}
	var ip string
	var wantErr error
	switch kind := rapid.SampledFrom(kinds).Draw(t, "kind"); kind {
	case "free":
		ip = rapid.SampledFrom(m.free()).Draw(t, "ip")
	case "allocated":
		ip, wantErr = rapid.SampledFrom(m.allocated()).Draw(t, "ip"), ErrIPInUse
	case "reserved":
		ip, wantErr = u32Addr(m.network+rapid.Uint32Range(0, 3).Draw(t, "offset")), ErrIPOutOfRange
	case "broadcast":
		ip, wantErr = u32Addr(m.network+m.size()-1), ErrIPOutOfRange
	case "outside":
		bit := rapid.IntRange(32-propPrefixBits, 31).Draw(t, "bit")
		host := rapid.Uint32Range(4, m.size()-2).Draw(t, "host")
		ip, wantErr = u32Addr(m.network^(1<<bit)+host), ErrIPOutOfRange
	}

	got, err := m.ipam.ClaimIP(m.ctx, m.subnet, m.cidr, purpose, owner, ip)
	t.Logf("ClaimIP(%s) = %q, %v", ip, got, err)
	if wantErr != nil {
		if !errors.Is(err, wantErr) {
			t.Fatalf("ClaimIP(%s) did not return %v", ip, wantErr)
		}
		return
	}
	if err != nil || got != ip {
		t.Fatalf("ClaimIP(%s) of a free address did not return it with a nil error", ip)
	}
	m.entries[ip] = IPEntry{IP: ip, Purpose: purpose, OwnerID: owner}
}

func (m *ipamModel) Release(t *rapid.T) {
	var ip string
	if len(m.entries) > 0 && rapid.Bool().Draw(t, "releaseAllocated") {
		ip = rapid.SampledFrom(m.allocated()).Draw(t, "ip")
	} else {
		ip = u32Addr(m.network + rapid.Uint32Range(0, m.size()-1).Draw(t, "offset"))
	}

	_, held := m.entries[ip]
	err := m.ipam.ReleaseIP(m.ctx, m.subnet, ip)
	t.Logf("ReleaseIP(%s) = %v", ip, err)
	if held && err != nil {
		t.Fatalf("ReleaseIP(%s) of an allocated address returned an error", ip)
	}
	if !held && err == nil {
		t.Fatalf("ReleaseIP(%s) of an address that is not allocated returned nil", ip)
	}
	delete(m.entries, ip)
}

func (m *ipamModel) RefuseLBVIP(t *rapid.T) {
	owner := rapid.StringMatching(`lb-[0-9a-f]{4}`).Draw(t, "owner")
	if rapid.Bool().Draw(t, "claim") {
		ip := rapid.SampledFrom(m.usable()).Draw(t, "ip")
		if _, err := m.ipam.ClaimIP(m.ctx, m.subnet, m.cidr, PurposeLBVIP, owner, ip); !errors.Is(err, ErrPurposeReserved) {
			t.Logf("ClaimIP error: %v", err)
			t.Fatalf("ClaimIP with purpose %s did not return %v", PurposeLBVIP, ErrPurposeReserved)
		}
		return
	}
	if _, err := m.ipam.AllocateIP(m.ctx, m.subnet, m.cidr, PurposeLBVIP, owner); !errors.Is(err, ErrPurposeReserved) {
		t.Logf("AllocateIP error: %v", err)
		t.Fatalf("AllocateIP with purpose %s did not return %v", PurposeLBVIP, ErrPurposeReserved)
	}
}

func (m *ipamModel) Check(t *rapid.T) {
	got, err := m.ipam.AllocatedIPs(m.ctx, m.subnet)
	if err != nil {
		t.Logf("AllocatedIPs error: %v", err)
		t.Fatalf("AllocatedIPs returned an error")
	}
	usable := m.usable()
	seen := make(map[string]bool, len(got))
	for _, e := range got {
		if seen[e.IP] {
			t.Fatalf("address %s is allocated twice in %s: %+v", e.IP, m.cidr, got)
		}
		seen[e.IP] = true
		if !slices.Contains(usable, e.IP) {
			t.Fatalf("ledger entry %+v is not a usable address of %s", e, m.cidr)
		}
		if want, ok := m.entries[e.IP]; !ok || want != e {
			t.Fatalf("ledger entry %+v, model entry %+v (present %v)", e, want, ok)
		}
	}
	if len(got) != len(m.entries) {
		t.Fatalf("ledger has %d entries, model has %d: ledger %+v, model %v", len(got), len(m.entries), got, m.allocated())
	}
}

// Verifies: Q-62
// Random allocate, claim and release sequences on one subnet keep the ledger
// unique, inside the usable range and bound to the owner that took each address.
func TestIPAM_PropAddressLedger(t *testing.T) {
	ipam := setupTestIPAM(t)
	var run atomic.Uint64
	rapid.Check(t, func(rt *rapid.T) {
		block := rapid.Uint32Range(0, 1<<(32-8-(32-propPrefixBits))-1).Draw(rt, "block")
		network := uint32(10)<<24 | block<<(32-propPrefixBits)
		m := &ipamModel{
			ctx:     t.Context(),
			ipam:    ipam,
			subnet:  fmt.Sprintf("subnet-prop-%d", run.Add(1)),
			cidr:    fmt.Sprintf("%s/%d", u32Addr(network), propPrefixBits),
			network: network,
			entries: map[string]IPEntry{},
		}
		rt.Repeat(rapid.StateMachineActions(m))
	})
}
