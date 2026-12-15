//test:in-package — each rapid run seeds its pool with the unexported initPools.
package external

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/mulgadc/spinifex/internal/testkit"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// propPoolBase is 198.51.100.0, a documentation range, so no pool draws a real address.
const propPoolBase uint32 = 198<<24 | 51<<16 | 100<<8

func propAddr(v uint32) string {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return netip.AddrFrom4(b).String()
}

// poolModel is the expected ledger of one pool: each held address and its four
// ownership fields. It derives the usable range with its own integer arithmetic.
type poolModel struct {
	ctx          context.Context
	alloc        *StaticPoolAllocator
	pool         string
	start, end   uint32
	lrp          bool
	lrpLo, lrpHi uint32
	gateway      string
	held         map[string]ExternalIPAllocation
	// pastOwners lists the ENIs that held each address and released it, in order.
	pastOwners map[string][]string
}

func (m *poolModel) inLrp(v uint32) bool { return m.lrp && v >= m.lrpLo && v <= m.lrpHi }

// sorted returns the range addresses that match keep, in address order, so a
// replay draws the same address.
func (m *poolModel) sorted(keep func(ip string, held bool) bool) []string {
	var out []string
	for v := m.start; v <= m.end; v++ {
		ip := propAddr(v)
		if _, held := m.held[ip]; keep(ip, held) && (held || !m.inLrp(v)) {
			out = append(out, ip)
		}
	}
	if _, inRange := m.indexOf(m.gateway); !inRange && keep(m.gateway, true) {
		out = append(out, m.gateway)
	}
	return out
}

func (m *poolModel) indexOf(ip string) (uint32, bool) {
	a, err := netip.ParseAddr(ip)
	if err != nil || !a.Is4() {
		return 0, false
	}
	b := a.As4()
	v := binary.BigEndian.Uint32(b[:])
	return v, v >= m.start && v <= m.end
}

func (m *poolModel) free() []string {
	return m.sorted(func(_ string, held bool) bool { return !held })
}

func (m *poolModel) heldWhere(keep func(ExternalIPAllocation) bool) []string {
	return m.sorted(func(ip string, held bool) bool { return held && keep(m.held[ip]) })
}

func drawENI(t *rapid.T, label string) string {
	return rapid.StringMatching(`eni-[0-9a-f]{2}`).Draw(t, label)
}

func (m *poolModel) allocate(t *rapid.T, req AllocateRequest) {
	free := m.free()
	req.PoolName = m.pool
	addr, err := m.alloc.Allocate(m.ctx, req)
	t.Logf("Allocate(%s) = %v, %v", req.Purpose, addr, err)
	if len(free) == 0 {
		if code, ok := awserrors.ResolveErrorCode(err); !ok || code != awserrors.ErrorInsufficientAddressCapacity {
			t.Fatalf("Allocate(%s) on a full pool did not return %s", req.Purpose, awserrors.ErrorInsufficientAddressCapacity)
		}
		return
	}
	if err != nil {
		t.Fatalf("Allocate(%s) with %d free addresses returned an error", req.Purpose, len(free))
	}
	ip := addr.String()
	if !slices.Contains(free, ip) {
		t.Fatalf("Allocate(%s) returned %s, which is not free; free %v", req.Purpose, ip, free)
	}
	m.held[ip] = ExternalIPAllocation{Purpose: req.Purpose, AllocationID: req.AllocationID, ENIId: req.ENIID, InstanceId: req.InstanceID}
}

func eniRequest(t *rapid.T) AllocateRequest {
	return AllocateRequest{Purpose: "eni-public", ENIID: drawENI(t, "eni"), InstanceID: rapid.StringMatching(`i-[0-9a-f]{4}`).Draw(t, "instance")}
}

func eipRequest(t *rapid.T) AllocateRequest {
	return AllocateRequest{Purpose: purposeEIP, AllocationID: rapid.StringMatching(`eipalloc-[0-9a-f]{4}`).Draw(t, "allocationID")}
}

func (m *poolModel) AllocateENI(t *rapid.T) { m.allocate(t, eniRequest(t)) }

func (m *poolModel) AllocateEIP(t *rapid.T) { m.allocate(t, eipRequest(t)) }

// AllocateMany models a multi-address launch, and makes a full pool a common state.
func (m *poolModel) AllocateMany(t *rapid.T) {
	for range rapid.IntRange(1, 16).Draw(t, "count") {
		if rapid.Bool().Draw(t, "eip") {
			m.allocate(t, eipRequest(t))
		} else {
			m.allocate(t, eniRequest(t))
		}
		m.Check(t)
	}
}

func (m *poolModel) release(t *rapid.T, ip, owner string) error {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		t.Fatalf("model address %q does not parse", ip)
	}
	err = m.alloc.Release(m.ctx, m.pool, addr, owner)
	t.Logf("Release(%s, owner %q) = %v", ip, owner, err)
	return err
}

func (m *poolModel) ReleaseUnscoped(t *rapid.T) {
	eips := m.heldWhere(func(e ExternalIPAllocation) bool { return e.Purpose == purposeEIP })
	absent := m.free()
	kinds := []string{"gateway"}
	if len(eips) > 0 {
		kinds = append(kinds, "eip")
	}
	if len(absent) > 0 {
		kinds = append(kinds, "absent")
	}
	switch kind := rapid.SampledFrom(kinds).Draw(t, "kind"); kind {
	case "eip":
		ip := rapid.SampledFrom(eips).Draw(t, "ip")
		if m.release(t, ip, "") != nil {
			t.Fatalf("unscoped Release of Elastic IP %s returned an error", ip)
		}
		delete(m.held, ip)
	case "gateway":
		if m.release(t, m.gateway, "") == nil {
			t.Fatalf("unscoped Release of gateway %s returned nil", m.gateway)
		}
	case "absent":
		ip := rapid.SampledFrom(absent).Draw(t, "ip")
		if m.release(t, ip, "") == nil {
			t.Fatalf("unscoped Release of %s, which is not held, returned nil", ip)
		}
	}
}

func (m *poolModel) ReleaseScoped(t *rapid.T) {
	held := m.heldWhere(func(ExternalIPAllocation) bool { return true })
	absent := m.free()
	if len(absent) > 0 && rapid.Bool().Draw(t, "absent") {
		ip := rapid.SampledFrom(absent).Draw(t, "ip")
		if m.release(t, ip, drawENI(t, "owner")) != nil {
			t.Fatalf("scoped Release of %s, which is not held, returned an error", ip)
		}
		return
	}
	ip := rapid.SampledFrom(held).Draw(t, "ip")
	e := m.held[ip]
	owners := []string{"random"}
	if e.ENIId != "" {
		owners = append(owners, "holder")
	}
	if len(m.pastOwners[ip]) > 0 {
		owners = append(owners, "past")
	}
	var owner string
	switch rapid.SampledFrom(owners).Draw(t, "ownerKind") {
	case "holder":
		owner = e.ENIId
	case "past":
		owner = rapid.SampledFrom(m.pastOwners[ip]).Draw(t, "pastOwner")
	default:
		owner = drawENI(t, "owner")
	}
	err := m.release(t, ip, owner)
	switch {
	case e.Purpose == purposeIGWLRP:
		if err == nil {
			t.Fatalf("scoped Release of gateway %s returned nil", ip)
		}
	case e.Purpose == "eni-public" && e.ENIId == owner:
		if err != nil {
			t.Fatalf("scoped Release of %s by its holder %s returned an error", ip, owner)
		}
		delete(m.held, ip)
		m.pastOwners[ip] = append(m.pastOwners[ip], owner)
	default:
		if err != nil {
			t.Fatalf("scoped Release of %s (%s held by %q) by %s returned an error", ip, e.Purpose, e.ENIId, owner)
		}
	}
}

func (m *poolModel) Check(t *rapid.T) {
	rec, err := m.alloc.GetPoolRecord(m.ctx, m.pool)
	if err != nil {
		t.Logf("GetPoolRecord error: %v", err)
		t.Fatalf("GetPoolRecord returned an error")
	}
	got := make([]string, 0, len(rec.Allocated))
	for ip := range rec.Allocated {
		got = append(got, ip)
	}
	slices.Sort(got)
	for _, ip := range got {
		e := rec.Allocated[ip]
		e.Note = ""
		want, ok := m.held[ip]
		if !ok || want != e {
			t.Fatalf("ledger entry %s = %+v, model entry %+v (present %v)", ip, e, want, ok)
		}
		if v, inRange := m.indexOf(ip); ip != m.gateway && (!inRange || m.inLrp(v)) {
			t.Fatalf("ledger address %s is outside the range or inside the gateway router range", ip)
		}
	}
	if len(got) != len(m.held) {
		t.Fatalf("ledger has %d entries %v, model has %d", len(got), got, len(m.held))
	}
}

func drawPoolConfig(t *rapid.T, name string) ExternalPoolConfig {
	start := propPoolBase + rapid.Uint32Range(0, 256-16).Draw(t, "start")
	size := rapid.Uint32Range(3, 16).Draw(t, "size")
	cfg := ExternalPoolConfig{
		Name:       name,
		RangeStart: propAddr(start),
		RangeEnd:   propAddr(start + size - 1),
		Gateway:    propAddr(propPoolBase + 1),
		PrefixLen:  24,
	}
	if rapid.Bool().Draw(t, "explicitGateway") {
		cfg.GatewayIP = propAddr(start + rapid.Uint32Range(0, size-1).Draw(t, "gatewayOffset"))
	}
	if rapid.Bool().Draw(t, "gwLrp") {
		lo := rapid.Uint32Range(0, size-1).Draw(t, "lrpLo")
		hi := rapid.Uint32Range(lo, size-1).Draw(t, "lrpHi")
		cfg.GwLrpRangeStart, cfg.GwLrpRangeEnd = propAddr(start+lo), propAddr(start+hi)
	}
	return cfg
}

// Verifies: Q-97
// Random allocate and release sequences keep each address with one owner, never
// free the gateway, and free an Elastic IP only on an unscoped release.
func TestStaticPool_PropLedger(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	shared, err := NewStaticPoolAllocator(t.Context(), testutil.NewJetStream(t, nc), nil)
	require.NoError(t, err)
	kv, err := shared.KV(t.Context())
	require.NoError(t, err)

	var run atomic.Uint64
	rapid.Check(t, func(rt *rapid.T) {
		cfg := drawPoolConfig(rt, fmt.Sprintf("pool-prop-%d", run.Add(1)))
		a := NewStaticPoolAllocatorWithKV(kv, []ExternalPoolConfig{cfg})
		if err := a.initPools(t.Context()); err != nil {
			rt.Logf("initPools error: %v", err)
			rt.Fatalf("initPools returned an error")
		}
		gateway := cfg.GatewayIP
		if gateway == "" {
			gateway = cfg.RangeStart
		}
		m := &poolModel{ctx: t.Context(), alloc: a, pool: cfg.Name, gateway: gateway,
			held: map[string]ExternalIPAllocation{gateway: {Purpose: purposeIGWLRP}}, pastOwners: map[string][]string{}}
		m.start, _ = m.indexOf(cfg.RangeStart)
		m.end, _ = m.indexOf(cfg.RangeEnd)
		if cfg.GwLrpRangeStart != "" {
			m.lrp = true
			m.lrpLo, _ = m.indexOf(cfg.GwLrpRangeStart)
			m.lrpHi, _ = m.indexOf(cfg.GwLrpRangeEnd)
		}
		rt.Repeat(rapid.StateMachineActions(m))
	})
}
