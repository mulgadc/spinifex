package vpcd

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/host"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
)

// fakeProbeHost keeps the probe devices of one node in memory.
type fakeProbeHost struct {
	devs      map[string]host.NLBProbeDevice // by VRF name
	ensured   []host.NLBProbePort
	removed   []string // VRF names
	ensureErr error
	removeErr error
}

func newFakeProbeHost() *fakeProbeHost {
	return &fakeProbeHost{devs: map[string]host.NLBProbeDevice{}}
}

func (f *fakeProbeHost) List(context.Context) ([]host.NLBProbeDevice, error) {
	var out []host.NLBProbeDevice
	for _, d := range f.devs {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b host.NLBProbeDevice) int { return strings.Compare(a.VRF, b.VRF) })
	return out, nil
}

func (f *fakeProbeHost) Ensure(_ context.Context, p host.NLBProbePort) (host.NLBProbeDevice, error) {
	if f.ensureErr != nil {
		return host.NLBProbeDevice{}, f.ensureErr
	}
	f.ensured = append(f.ensured, p)
	d := host.NLBProbeDevice{Port: p.Port, LoadBalancerID: p.LoadBalancerID, Iface: host.NLBProbeIface(p.Port), VRF: host.NLBProbeVRF(p.Port), Table: 7}
	f.devs[d.VRF] = d
	return d, nil
}

func (f *fakeProbeHost) Remove(_ context.Context, d host.NLBProbeDevice) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	f.removed = append(f.removed, d.VRF)
	delete(f.devs, d.VRF)
	return nil
}

func (f *fakeProbeHost) ports() []string {
	var out []string
	for _, d := range f.devs {
		out = append(out, d.Port)
	}
	slices.Sort(out)
	return out
}

const probeSrc = "10.0.0.200"

// newProbeEnv is an NLB holder on chassis-1 whose subnet-a has the gateway 10.0.0.1/24.
func newProbeEnv(t *testing.T) (*nlbEnv, *fakeProbeHost) {
	t.Helper()
	e := newNLBEnv(t)
	_, _, err := e.cli.EnsureLogicalRouter(t.Context(), &nbdb.LogicalRouter{Name: "vpc-a"})
	require.NoError(t, err)
	require.NoError(t, e.cli.CreateLogicalRouterPort(t.Context(), "vpc-a", &nbdb.LogicalRouterPort{
		Name: "rtr-subnet-a", MAC: "02:00:00:00:00:01", Networks: []string{"10.0.0.1/24"},
	}))
	e.cli.SetNLBProbeChassis("chassis-1")
	h := newFakeProbeHost()
	e.runner.probes = newNLBProbes(h)
	return e, h
}

func probedIntentFor(id string, gen uint64) networkv1.NLBIntent {
	in := nlbIntentFor(id, "vpc-a", "subnet-a", "10.0.0.10", gen)
	in.ProbeSources = []networkv1.NLBHealthSource{{SubnetID: "subnet-a", IP: probeSrc}}
	return in
}

// Verifies: ADR-0020:S9
// The holder plugs in its probe port with the subnet prefix and gateway, once.
func TestADR0020S9_HolderPlugsItsProbePort(t *testing.T) {
	e, h := newProbeEnv(t)
	kv := e.createIntentBucket(t)
	putIntent(t, kv, probedIntentFor("nlb-a1", 1))
	e.passUntilApplied(t, "nlb-a1", 1)

	port := ovn.NLBProbePortName("nlb-a1", "subnet-a")
	assert.Equal(t, []string{port}, h.ports())
	require.NotEmpty(t, h.ensured)
	assert.Equal(t, host.NLBProbePort{
		Port: port, LoadBalancerID: "nlb-a1", MAC: ovn.NLBProbeMAC("nlb-a1", "subnet-a"),
		Addr: netip.MustParsePrefix(probeSrc + "/24"), Gateway: netip.MustParseAddr("10.0.0.1"),
	}, h.ensured[len(h.ensured)-1])

	n := len(h.ensured)
	e.runner.pass(t.Context())
	assert.Len(t, h.ensured, n, "a plugged port is not plugged again")
	assert.Empty(t, h.removed)
}

// Verifies: ADR-0020:S9
// A node that loses the lease removes all its probe ports.
func TestADR0020S9_LostLeaseRemovesTheProbePorts(t *testing.T) {
	e, h := newProbeEnv(t)
	kv := e.createIntentBucket(t)
	putIntent(t, kv, probedIntentFor("nlb-a1", 1))
	e.passUntilApplied(t, "nlb-a1", 1)
	require.NotEmpty(t, h.ports())

	e.lease = errors.New("lease lost")
	e.runner.pass(t.Context())
	assert.Empty(t, h.ports())
}

// Verifies: ADR-0020:S9
// A probe source that leaves the intent is unplugged at the next pass.
func TestADR0020S9_RemovedProbeSourceIsUnplugged(t *testing.T) {
	e, h := newProbeEnv(t)
	kv := e.createIntentBucket(t)
	putIntent(t, kv, probedIntentFor("nlb-a1", 1))
	e.passUntilApplied(t, "nlb-a1", 1)

	putIntent(t, kv, nlbIntentFor("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 2))
	e.passUntilApplied(t, "nlb-a1", 2)
	assert.Empty(t, h.ports())
}

// Verifies: ADR-0020:S10
// The probe ports of a deleted NLB leave the node before its absence is recorded.
func TestADR0020S10_DeletedNLBAbsentOnlyAfterItsProbePortsGo(t *testing.T) {
	e, h := newProbeEnv(t)
	kv := e.createIntentBucket(t)
	putIntent(t, kv, probedIntentFor("nlb-a1", 1))
	e.passUntilApplied(t, "nlb-a1", 1)

	h.removeErr = errors.New("busy")
	putIntent(t, kv, deletingIntent("nlb-a1", "vpc-a", "subnet-a", "10.0.0.10", 2))
	e.runner.pass(t.Context())
	_, absent, _ := e.appliedAbsent(t, "nlb-a1")
	assert.False(t, absent, "no absence while a probe port is still plugged")

	h.removeErr = nil
	e.runner.pass(t.Context())
	gen, absent, ok := e.appliedAbsent(t, "nlb-a1")
	require.True(t, ok)
	assert.True(t, absent)
	assert.Equal(t, uint64(2), gen)
	assert.Empty(t, h.ports())
}

func TestNLBProbesSync_KeepsHeldPortsAndRemovesStrays(t *testing.T) {
	h := newFakeProbeHost()
	n := newNLBProbes(h)
	held := host.NLBProbeDevice{Port: "nlb-b1-probe-s", LoadBalancerID: "nlb-b1", Iface: "nlbp-1", VRF: "nlbv-1", Table: 3}
	stray := host.NLBProbeDevice{Port: "nlb-c1-probe-s", LoadBalancerID: "nlb-c1", Iface: "nlbp-2", VRF: "nlbv-2", Table: 4}
	orphan := host.NLBProbeDevice{VRF: "nlbv-3", Table: 5}
	for _, d := range []host.NLBProbeDevice{held, stray, orphan} {
		h.devs[d.VRF] = d
	}
	n.sync(t.Context(), nil, map[string]bool{"nlb-b1": true})
	assert.ElementsMatch(t, []string{"nlbv-2", "nlbv-3"}, h.removed)
	assert.Contains(t, h.devs, "nlbv-1")
}

func TestNLBProbesSync_ChangedPortIsReplugged(t *testing.T) {
	h := newFakeProbeHost()
	n := newNLBProbes(h)
	p := ovn.NLBProbePort{Name: "nlb-a1-probe-s", LoadBalancerID: "nlb-a1", MAC: "0a:00:00:00:00:01",
		Addr: netip.MustParsePrefix("10.0.0.200/24"), Gateway: netip.MustParseAddr("10.0.0.1")}
	n.sync(t.Context(), []ovn.NLBProbePort{p}, nil)
	p.Addr = netip.MustParsePrefix("10.0.0.201/24")
	n.sync(t.Context(), []ovn.NLBProbePort{p}, nil)
	assert.Len(t, h.removed, 1)
	require.Len(t, h.ensured, 2)
	assert.Equal(t, p.Addr, h.ensured[1].Addr)
}

func TestNLBProbesSync_MissingVRFLeavesThePortUnplugged(t *testing.T) {
	h := newFakeProbeHost()
	h.ensureErr = errors.New(`add VRF nlbv-1: Error: Unknown device type. ip link add nlbv-1 type vrf table 7`)
	n := newNLBProbes(h)
	p := ovn.NLBProbePort{Name: "nlb-a1-probe-s", LoadBalancerID: "nlb-a1", MAC: "0a:00:00:00:00:01",
		Addr: netip.MustParsePrefix("10.0.0.200/24"), Gateway: netip.MustParseAddr("10.0.0.1")}
	n.sync(t.Context(), []ovn.NLBProbePort{p}, nil)
	n.sync(t.Context(), []ovn.NLBProbePort{p}, nil)
	assert.True(t, n.vrfWarned)
	assert.False(t, n.active())
	assert.Empty(t, h.ports())
}

func TestNLBProbes_NilDoesNothing(t *testing.T) {
	var n *nlbProbes
	n.sync(t.Context(), []ovn.NLBProbePort{{Name: "x"}}, nil)
	require.NoError(t, n.clear(t.Context()))
	require.NoError(t, n.removeLB(t.Context(), "nlb-a1"))
	assert.False(t, n.active())
}
