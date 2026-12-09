//test:in-package — the stage takes the unexported pass authority and
//runDriftCycle, and the writer cases read the unexported stamp keys.

package reconcile

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeReceiver answers reads from fixed rows, and records every write.
type fakeReceiver struct {
	mu       sync.Mutex
	routers  []ovn.NLBRouter
	switches []ovn.NLBSwitch
	ports    []nbdb.LogicalSwitchPort
	rports   []nbdb.LogicalRouterPort
	groups   []nbdb.PortGroup
	routes   []nbdb.LogicalRouterStaticRoute
	lbs      []ovn.NLBLoadBalancer
	graph    ovn.NLBGraph
	applyErr error
	applied  []ovn.NLBWrite
	reads    int

	unpublishErr error
	unpublished  []ovn.NLBUnpublish
	retireErr    error
	retired      []ovn.NLBRetire
}

var _ NLBReceiver = (*fakeReceiver)(nil)

func (f *fakeReceiver) ReadRouters(_ context.Context, name string) ([]ovn.NLBRouter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	var out []ovn.NLBRouter
	for _, r := range f.routers {
		if r.Name == name {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeReceiver) ReadLoadBalancers(_ context.Context, key, value string) ([]ovn.NLBLoadBalancer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	var out []ovn.NLBLoadBalancer
	for _, lb := range f.lbs {
		if lb.ExternalIDs[key] == value {
			out = append(out, lb)
		}
	}
	return out, nil
}

func (f *fakeReceiver) ReadSwitches(_ context.Context, name string) ([]ovn.NLBSwitch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	var out []ovn.NLBSwitch
	for _, s := range f.switches {
		if s.Name == name {
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeReceiver) ReadSwitchPorts(_ context.Context, name string) ([]nbdb.LogicalSwitchPort, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return named(f.ports, func(r nbdb.LogicalSwitchPort) string { return r.Name }, name), nil
}

func (f *fakeReceiver) ReadRouterPorts(_ context.Context, name string) ([]nbdb.LogicalRouterPort, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return named(f.rports, func(r nbdb.LogicalRouterPort) string { return r.Name }, name), nil
}

func (f *fakeReceiver) ReadPortGroups(_ context.Context, name string) ([]nbdb.PortGroup, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return named(f.groups, func(r nbdb.PortGroup) string { return r.Name }, name), nil
}

func (f *fakeReceiver) ReadStaticRoutes(_ context.Context, prefix string) ([]nbdb.LogicalRouterStaticRoute, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return named(f.routes, func(r nbdb.LogicalRouterStaticRoute) string { return r.IPPrefix }, prefix), nil
}

func named[T any](rows []T, name func(T) string, want string) []T {
	var out []T
	for _, r := range rows {
		if name(r) == want {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeReceiver) ReadGraph(_ context.Context, key, value string) (ovn.NLBGraph, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	g := f.graph
	return ovn.NLBGraph{
		Switches:     tagged(g.Switches, func(r ovn.NLBSwitch) map[string]string { return r.ExternalIDs }, key, value),
		SwitchPorts:  tagged(g.SwitchPorts, func(r nbdb.LogicalSwitchPort) map[string]string { return r.ExternalIDs }, key, value),
		RouterPorts:  tagged(g.RouterPorts, func(r nbdb.LogicalRouterPort) map[string]string { return r.ExternalIDs }, key, value),
		Gateways:     tagged(g.Gateways, func(r nbdb.GatewayChassis) map[string]string { return r.ExternalIDs }, key, value),
		StaticRoutes: tagged(g.StaticRoutes, func(r nbdb.LogicalRouterStaticRoute) map[string]string { return r.ExternalIDs }, key, value),
		ACLs:         tagged(g.ACLs, func(r ovn.NLBACL) map[string]string { return r.ExternalIDs }, key, value),
		QoS:          tagged(g.QoS, func(r ovn.NLBQoS) map[string]string { return r.ExternalIDs }, key, value),
		Policies:     tagged(g.Policies, func(r nbdb.LogicalRouterPolicy) map[string]string { return r.ExternalIDs }, key, value),
	}, nil
}

func tagged[T any](rows []T, ids func(T) map[string]string, key, value string) []T {
	var out []T
	for _, r := range rows {
		if ids(r)[key] == value {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeReceiver) Apply(_ context.Context, wr ovn.NLBWrite) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = append(f.applied, wr)
	return "lb-uuid", f.applyErr
}

func (f *fakeReceiver) Unpublish(_ context.Context, u ovn.NLBUnpublish) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unpublished = append(f.unpublished, u)
	return f.unpublishErr
}

func (f *fakeReceiver) Retire(_ context.Context, r ovn.NLBRetire) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retired = append(f.retired, r)
	return f.retireErr
}

func (f *fakeReceiver) writes() []ovn.NLBWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ovn.NLBWrite(nil), f.applied...)
}

var testStream = kvsync.StreamStamp{Stream: "KV_spinifex-sync", Created: time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)}

const testBackend = "10.81.1.21"

const testTargetSubnet = "subnet-0f1e2d3c4b5a69788"

// testTopology is the closed-topology input of the test candidates.
var testTopology = NLBTopologyInput{
	TargetSubnetID: testTargetSubnet,
	TransitTenant:  netip.MustParsePrefix("169.254.250.1/30"),
	TransitService: netip.MustParsePrefix("169.254.250.2/30"),
	TargetLeg:      netip.MustParsePrefix("10.81.1.250/24"),
	GatewayChassis: "chassis-1",
	ReturnPrefixes: []netip.Prefix{netip.MustParsePrefix("10.81.0.0/16")},
}

const (
	testTargetENI   = "eni-0a1b2c3d4e5f60719"
	testTargetGroup = "sg-0a1b2c3d4e5f60720"
)

// testPolicy is the policy input of the test candidates: the target
// at testBackend port 8080 behind group testTargetGroup.
func testPolicy(c NLBCandidate) *NLBPolicyInput {
	return &NLBPolicyInput{
		AccountID: c.AccountID, VpcID: c.VpcID, SubnetID: c.SubnetID, VIP: c.VIP,
		AllocationToken: c.AllocationToken, ListenerArn: c.ListenerArn, OwnerRevision: c.OwnerRevision, Digest: c.Digest,
		ListenerSource: netip.MustParsePrefix("10.81.0.0/16"),
		NLBGroup:       c.SecurityGroups[0],
		TargetGroup:    testTargetGroup,
		TargetENI:      testTargetENI,
		Outbound:       netip.MustParsePrefix(testBackend + "/32"),
		OutboundPort:   8080,
		Label:          1,
	}
}

// withParents adds the tenant router of c with its target subnet port, the
// target switch with one port the mapping does not own, the target ENI's port
// in its group, and the mapped subnet's router attachment with no proxy value.
func withParents(rx *fakeReceiver, c NLBCandidate) *fakeReceiver {
	rx.routers = append(rx.routers, ovn.NLBRouter{UUID: "tenant-uuid", Name: topology.VPCRouter(c.VpcID),
		Ports: []string{"tenant-port"}, Policies: []string{"tenant-policy"}, ExternalIDs: map[string]string{keyVPCID: c.VpcID}})
	rx.switches = append(rx.switches, ovn.NLBSwitch{UUID: "target-uuid", Name: topology.SubnetSwitch(testTargetSubnet),
		Ports: []string{"target-port", "eni-port"}, QoSRules: []string{"target-qos"},
		ExternalIDs: map[string]string{keySubnetID: testTargetSubnet, keyVPCID: c.VpcID}})
	rx.ports = append(rx.ports, nbdb.LogicalSwitchPort{UUID: "eni-port", Name: topology.Port(testTargetENI),
		Addresses:   []string{"0a:00:00:00:51:21 " + testBackend},
		ExternalIDs: map[string]string{keyENIID: testTargetENI, keySubnetID: testTargetSubnet, keyVPCID: c.VpcID}})
	rx.rports = append(rx.rports, nbdb.LogicalRouterPort{UUID: "tenant-port", Name: topology.SubnetRouterPort(testTargetSubnet),
		Networks: []string{"10.81.1.1/24"}, ExternalIDs: map[string]string{keySubnetID: testTargetSubnet, keyVPCID: c.VpcID}})
	rx.groups = append(rx.groups, nbdb.PortGroup{UUID: "group-uuid", Name: topology.SecurityGroupPortGroup(testTargetGroup),
		Ports: []string{"eni-port"}, ACLs: []string{"group-acl"}})
	mapped := map[string]string{keySubnetID: c.SubnetID, keyVPCID: c.VpcID}
	rx.rports = append(rx.rports, nbdb.LogicalRouterPort{UUID: "mapped-rport", Name: topology.SubnetRouterPort(c.SubnetID),
		Networks: []string{"10.81.1.1/24"}, ExternalIDs: maps.Clone(mapped)})
	rx.routers[len(rx.routers)-1].Ports = append(rx.routers[len(rx.routers)-1].Ports, "mapped-rport")
	rx.switches = append(rx.switches, ovn.NLBSwitch{UUID: "mapped-switch", Name: topology.SubnetSwitch(c.SubnetID),
		Ports: []string{"mapped-port"}, ExternalIDs: maps.Clone(mapped)})
	rx.ports = append(rx.ports, nbdb.LogicalSwitchPort{UUID: "mapped-port", Name: topology.SubnetSwitchRouterPort(c.SubnetID),
		Type: "router", Addresses: []string{"router"}, Options: proxyOptions(c), ExternalIDs: maps.Clone(mapped)})
	return rx
}

// realize gives rx the closed topology and policy of c exactly as a committed
// write leaves them.
func realize(rx *fakeReceiver, c NLBCandidate) *fakeReceiver {
	return realizePolicy(realizeTopology(rx, c), c)
}

// realizePolicy adds the policy of c to a realized topology as a committed
// write leaves it.
func realizePolicy(rx *fakeReceiver, c NLBCandidate) *fakeReceiver {
	want := guardedWriter(rx).servicePolicy(nlbScope(c), c)
	for i, a := range want.TransitACLs {
		a.UUID = fmt.Sprintf("transit-acl-%d", i)
		rx.graph.ACLs = append(rx.graph.ACLs, a)
		rx.graph.Switches[0].ACLs = append(rx.graph.Switches[0].ACLs, a.UUID)
	}
	acl := want.TargetACL
	acl.UUID = "target-acl"
	rx.graph.ACLs = append(rx.graph.ACLs, acl)
	rx.groups[0].ACLs = append(slices.Clone(rx.groups[0].ACLs), acl.UUID)
	q := want.Mark
	q.UUID = "mark-qos"
	rx.graph.QoS = []ovn.NLBQoS{q}
	rx.switches[0].QoSRules = append(slices.Clone(rx.switches[0].QoSRules), q.UUID)
	r := want.Return
	r.UUID = "return-policy"
	rx.graph.Policies = []nbdb.LogicalRouterPolicy{r}
	rx.routers[1].Policies = append(slices.Clone(rx.routers[1].Policies), r.UUID)
	return rx
}

// realizeTopology gives rx the closed topology of c exactly as a committed write
// leaves it: rows 0 and 1 of rx.routers are the service and tenant routers.
func realizeTopology(rx *fakeReceiver, c NLBCandidate) *fakeReceiver {
	want := guardedWriter(rx).closedTopology(nlbScope(c), c)
	n := 0
	uuid := func() string {
		n++
		return fmt.Sprintf("topo-%d", n)
	}
	var g ovn.NLBGraph
	lsp := func(p nbdb.LogicalSwitchPort) string {
		p.UUID = uuid()
		g.SwitchPorts = append(g.SwitchPorts, p)
		return p.UUID
	}
	lrp := func(p ovn.NLBRouterPort) string {
		port := p.Port
		port.UUID = uuid()
		if p.Gateway != nil {
			gc := *p.Gateway
			gc.UUID = uuid()
			g.Gateways = append(g.Gateways, gc)
			port.GatewayChassis = []string{gc.UUID}
		}
		g.RouterPorts = append(g.RouterPorts, port)
		return port.UUID
	}
	transit := want.Transit
	for _, p := range want.TransitPorts {
		transit.Ports = append(transit.Ports, lsp(p))
	}
	transit.UUID = uuid()
	g.Switches = []ovn.NLBSwitch{transit}
	svc, ten := &rx.routers[0], &rx.routers[1]
	ten.Ports = append(slices.Clone(ten.Ports), lrp(want.TenantPort))
	svc.Ports = slices.Clone(svc.Ports)
	for _, p := range want.ServicePorts {
		svc.Ports = append(svc.Ports, lrp(p))
	}
	rx.switches[0].Ports = append(slices.Clone(rx.switches[0].Ports), lsp(want.TargetPort))
	svc.StaticRoutes = slices.Clone(svc.StaticRoutes)
	for _, r := range want.Routes {
		r.UUID = uuid()
		g.StaticRoutes = append(g.StaticRoutes, r)
		svc.StaticRoutes = append(svc.StaticRoutes, r.UUID)
	}
	rx.graph = g
	return rx
}

// seededReceiver holds the service router of c as the fixture seeds it, and
// the shared parents.
func seededReceiver(c NLBCandidate, stream kvsync.StreamStamp) *fakeReceiver {
	name, ids := NLBServiceRouterSeed(c, stream)
	return withParents(&fakeReceiver{routers: []ovn.NLBRouter{{UUID: "router-uuid", Name: name, ExternalIDs: ids}}}, c)
}

func guardedWriter(rx NLBReceiver) *GuardedNLBWriter {
	return &GuardedNLBWriter{Receiver: rx, Backends: map[string]string{"i-00000000000000001": testBackend}, Topology: testTopology,
		Policy: testPolicy(*nlbCandidate(3))}
}

// recordingWriter keeps what the stage hands it and answers with err after
// running before, when set.
type recordingWriter struct {
	mu      sync.Mutex
	got     []NLBCandidate
	grants  []NLBGrant
	before  func(recheck func(context.Context) error) error
	results []error
}

func (w *recordingWriter) WriteNLB(ctx context.Context, c NLBCandidate, grant NLBGrant, recheck func(context.Context) error) error {
	var err error
	if w.before != nil {
		err = w.before(recheck)
	} else {
		err = recheck(ctx)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.got, w.grants, w.results = append(w.got, c), append(w.grants, grant), append(w.results, err)
	return err
}

func writerReconciler(t *testing.T, src NLBSource, w NLBWriter) *reconciler {
	t.Helper()
	r, _ := newTestReconciler(t)
	r.nlb = &NLBStage{Source: src, Writer: w}
	return r
}

func TestNLBStage_WriterGetsTheConfirmedCandidateAndGrant(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	lease := vpcdLease(js, "node-1")
	var holder string
	var rev uint64
	w := &recordingWriter{before: func(recheck func(context.Context) error) error {
		holder, rev = holderAt(t, kvstore.OpenSyncBucket(js), KeyVPCDReconcile)
		return recheck(t.Context())
	}}

	_, err := runDriftCycle(t.Context(), writerReconciler(t, steady(nlbCandidate(3), nil), w), lease, js, "us-east-1a")
	require.NoError(t, err)
	require.Len(t, w.got, 1)
	assert.Equal(t, *nlbCandidate(3), w.got[0])
	require.NoError(t, w.results[0], "the recheck before the write passed")

	assert.Equal(t, kvsync.Token{Holder: holder, Generation: rev}, w.grants[0].Token)
	stamp, err := lease.StreamStamp(t.Context())
	require.NoError(t, err)
	assert.True(t, stamp.Matches(w.grants[0].Stream), "the grant carries the bound sync stream")
}

// Each refusal from the guarded writer, including both receiver guards,
// leaves the elected pass incomplete.
func TestNLBStage_WriterRefusalLeavesThePassIncomplete(t *testing.T) {
	t.Parallel()
	for _, refusal := range []error{ovn.ErrNLBStaleAuthority, ovn.ErrNLBEffectDrift, ovn.ErrNLBParentChanged, ovn.ErrNLBNameTaken, ovn.ErrNLBWriteUnknown} {
		t.Run(refusal.Error(), func(t *testing.T) {
			t.Parallel()
			_, js := nlbJetStream(t)
			warmSync(t, js)
			lease := vpcdLease(js, "node-1")
			stream, err := lease.StreamStamp(t.Context())
			require.NoError(t, err)
			rx := seededReceiver(*nlbCandidate(3), stream)
			rx.applyErr = refusal

			_, err = runDriftCycle(t.Context(), writerReconciler(t, steady(nlbCandidate(3), nil), guardedWriter(rx)), lease, js, "us-east-1a")
			require.ErrorIs(t, err, ErrPassIncomplete)
			require.Len(t, rx.writes(), 1, "the refusal came from the submitted write")
		})
	}
}

// A candidate that changes after preparation fails the recheck, so the
// prepared write is never submitted.
func TestNLBStage_RecheckRefusesACandidateChangedBeforeTheWrite(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	lease := vpcdLease(js, "node-1")
	stream, err := lease.StreamStamp(t.Context())
	require.NoError(t, err)
	rx := seededReceiver(*nlbCandidate(3), stream)
	src := &nlbSource{next: func(call int) (*NLBCandidate, error) {
		if call <= 2 {
			return nlbCandidate(3), nil
		}
		return nlbCandidate(4), nil
	}}

	_, err = runDriftCycle(t.Context(), writerReconciler(t, src, guardedWriter(rx)), lease, js, "us-east-1a")
	require.ErrorIs(t, err, ErrPassIncomplete)
	assert.Equal(t, 3, src.count(), "two samples and the recheck")
	assert.Empty(t, rx.writes())
}

// A newer acquisition by the same holder on another handle after the first
// confirmation fails the recheck.
func TestNLBStage_RecheckRefusesAnAdoptedGrant(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	lease := vpcdLease(js, "node-1")
	other := vpcdLease(js, "node-1")
	w := &recordingWriter{before: func(recheck func(context.Context) error) error {
		tok, err := other.TryLock(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { other.Unlock(context.Background(), tok) })
		return recheck(t.Context())
	}}

	_, err := runDriftCycle(t.Context(), writerReconciler(t, steady(nlbCandidate(3), nil), w), lease, js, "us-east-1a")
	require.ErrorIs(t, err, ErrPassIncomplete)
	require.Len(t, w.results, 1)
	require.ErrorIs(t, w.results[0], kvsync.ErrLost)
}

func TestNLBStage_ObserverAndWriterBothRun(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	obs, w := newNLBRecorder(), &recordingWriter{}
	r, _ := newTestReconciler(t)
	r.nlb = &NLBStage{Source: steady(nlbCandidate(3), nil), Observer: obs, Writer: w}

	_, err := runDriftCycle(t.Context(), r, vpcdLease(js, "node-1"), js, "us-east-1a")
	require.NoError(t, err)
	assert.Equal(t, []NLBCandidate{*nlbCandidate(3)}, obs.observed())
	assert.Equal(t, []NLBCandidate{*nlbCandidate(3)}, w.got)
}

// editingObserver changes the slices of each candidate it receives.
type editingObserver struct{}

func (editingObserver) ObserveNLB(_ context.Context, c NLBCandidate) {
	c.Targets[0].Port = 9999
	c.SecurityGroups[0] = "sg-edited"
}

func TestNLBStage_ObserverEditCannotChangeTheWrite(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	w := &recordingWriter{}
	r, _ := newTestReconciler(t)
	r.nlb = &NLBStage{Source: steady(nlbCandidate(3), nil), Observer: editingObserver{}, Writer: w}

	_, err := runDriftCycle(t.Context(), r, vpcdLease(js, "node-1"), js, "us-east-1a")
	require.NoError(t, err)
	require.Len(t, w.got, 1)
	assert.Equal(t, *nlbCandidate(3), w.got[0], "the writer gets the checked candidate")
	require.NoError(t, w.results[0], "the recheck compares the checked candidate")
}

// The guarded writer prepares from its reads and refuses evidence it cannot
// order after, before it rechecks or submits anything.
func TestGuardedNLBWriter_Decisions(t *testing.T) {
	c := *nlbCandidate(3)
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	name, _ := NLBServiceRouterSeed(c, testStream)
	effect := func(digest, backend string) ovn.NLBLoadBalancer {
		tcp := "tcp"
		return ovn.NLBLoadBalancer{
			UUID: "lb-1", Name: name, Vips: map[string]string{"10.81.1.4:80": backend + ":8080"}, Protocol: &tcp,
			ExternalIDs: map[string]string{nlbKeyScope: name, nlbKeyDigest: digest},
		}
	}
	// stamped is the receiver after a write of c at generation gen that did
	// not carry the topology.
	stamped := func(gen uint64, lb ovn.NLBLoadBalancer) *fakeReceiver {
		rev := c.OwnerRevision
		if lb.ExternalIDs[nlbKeyDigest] == nlbCandidate(2).Digest {
			rev = 2
		}
		ids := nlbStamp(name, c.AllocationToken, rev, kvsync.Token{Holder: "node-1", Generation: gen}, testStream)
		return withParents(&fakeReceiver{
			routers: []ovn.NLBRouter{{UUID: "router-uuid", Name: name, LoadBalancer: []string{lb.UUID}, ExternalIDs: ids}},
			lbs:     []ovn.NLBLoadBalancer{lb},
		}, c)
	}
	// written is the receiver after a write of c and its topology.
	written := func(gen uint64, lb ovn.NLBLoadBalancer) *fakeReceiver {
		return realize(stamped(gen, lb), c)
	}
	exact := func(edit func(rx *fakeReceiver)) *fakeReceiver {
		rx := written(30, effect(c.Digest, testBackend))
		edit(rx)
		return rx
	}
	// empty is c with no targets, sealed at the same revision with its own digest.
	empty := c.clone()
	empty.Targets, empty.Digest = nil, "digest-empty"
	emptyLB := effect(empty.Digest, testBackend)
	emptyLB.Vips = map[string]string{}
	noDigest := effect(c.Digest, testBackend)
	delete(noDigest.ExternalIDs, nlbKeyDigest)
	editStamp := func(rx *fakeReceiver, edit func(map[string]string)) *fakeReceiver {
		ids := maps.Clone(rx.routers[0].ExternalIDs)
		edit(ids)
		rx.routers[0].ExternalIDs = ids
		return rx
	}

	tests := []struct {
		name  string
		rx    *fakeReceiver
		cand  NLBCandidate
		grant NLBGrant
		want  error
		write bool
	}{
		{"create on the seeded router", seededReceiver(c, testStream), c, grant, nil, true},
		{"update drifted content at the same revision", written(30, effect(c.Digest, "10.81.1.99")), c, grant, nil, true},
		{"update to a newer revision", written(30, effect(nlbCandidate(2).Digest, testBackend)), c, grant, nil, true},
		{"exact effect present", written(30, effect(c.Digest, testBackend)), c, grant, nil, false},
		{"exact effect present under a newer grant", written(50, effect(c.Digest, testBackend)), c, grant, nil, false},
		{"missing router", &fakeReceiver{}, c, grant, ErrNLBEvidence, false},
		{"two routers with the name", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.routers = append(rx.routers, rx.routers[0])
			rx.routers[1].UUID = "router-2"
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"withdrawn router", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyState] = nlbStateWithdrawn }), c, grant, ErrNLBEvidence, false},
		{"foreign scope", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyScope] = "other" }), c, grant, ErrNLBEvidence, false},
		{"another allocation", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyAllocation] = "other" }), c, grant, ErrNLBEvidence, false},
		{"another sync stream", seededReceiver(c, kvsync.StreamStamp{Stream: testStream.Stream, Created: testStream.Created.Add(time.Second)}), c, grant, ErrNLBEvidence, false},
		{"malformed stamp", editStamp(seededReceiver(c, testStream), func(m map[string]string) { delete(m, nlbKeyGrantGeneration) }), c, grant, ErrNLBEvidence, false},
		{"older owner revision", written(30, effect(c.Digest, testBackend)), *nlbCandidate(2), grant, ErrNLBOlder, false},
		{"same revision with another digest", written(30, effect("other-digest", testBackend)), c, grant, ErrNLBEvidence, false},
		{"router occupied on create", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.routers[0].LoadBalancer = []string{"foreign-lb"}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"two scoped load balancers", func() *fakeReceiver {
			rx := written(30, effect(c.Digest, "10.81.1.99"))
			second := effect(c.Digest, "10.81.1.99")
			second.UUID = "lb-2"
			rx.lbs = append(rx.lbs, second)
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"scoped load balancer not exactly attached", func() *fakeReceiver {
			rx := written(30, effect(c.Digest, "10.81.1.99"))
			rx.routers[0].LoadBalancer = []string{"lb-1", "foreign-lb"}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"grant not newer than the stamp", written(40, effect(c.Digest, "10.81.1.99")), c, grant, ErrNLBOlder, false},
		{"realized stamp with its load balancer and attachment missing", func() *fakeReceiver {
			rx := written(30, effect(c.Digest, testBackend))
			rx.routers[0].LoadBalancer, rx.lbs = nil, nil
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"effect attached to a seeded router", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.routers[0].LoadBalancer = []string{"lb-1"}
			rx.lbs = []ovn.NLBLoadBalancer{effect(c.Digest, "10.81.1.99")}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"seed stamp with a grant holder", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyGrantHolder] = "node-1" }), c, grant, ErrNLBEvidence, false},
		{"owner revision without a grant", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyOwnerRevision] = "3" }), c, grant, ErrNLBEvidence, false},
		{"unrecognized router state", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyState] = "draining" }), c, grant, ErrNLBEvidence, false},
		{"update to an empty target set", written(30, effect(nlbCandidate(2).Digest, testBackend)), empty, grant, nil, true},
		{"create with an empty first snapshot", seededReceiver(c, testStream), empty, grant, nil, true},
		{"empty target set already present", written(30, emptyLB), empty, grant, nil, false},
		{"newer candidate over an attached load balancer with no digest", written(30, noDigest), *nlbCandidate(4), grant, ErrNLBEvidence, false},
		{"same revision over an attached load balancer with no digest", written(30, noDigest), c, grant, ErrNLBEvidence, false},
		{"exact effect present without the topology", stamped(30, effect(c.Digest, testBackend)), c, grant, nil, true},
		{"drifted content with the topology absent", stamped(30, effect(c.Digest, "10.81.1.99")), c, grant, nil, true},
		{"seeded router with the topology present", realize(seededReceiver(c, testStream), c), c, grant, ErrNLBEvidence, false},
		{"seeded router with one stray scoped row", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.graph.Switches = []ovn.NLBSwitch{{UUID: "stray", Name: topology.NLBTransitSwitch(name),
				ExternalIDs: map[string]string{nlbKeyScope: name, nlbKeyAllocation: c.AllocationToken}}}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"partial topology without its return route", exact(func(rx *fakeReceiver) { rx.graph.StaticRoutes = nil }), c, grant, ErrNLBEvidence, false},
		{"topology of another allocation", exact(func(rx *fakeReceiver) {
			rx.graph.Switches[0].ExternalIDs = map[string]string{nlbKeyScope: name, nlbKeyAllocation: "other"}
		}), c, grant, ErrNLBEvidence, false},
		{"redirect on another chassis", exact(func(rx *fakeReceiver) { rx.graph.Gateways[1].ChassisName = "chassis-2" }), c, grant, ErrNLBEvidence, false},
		{"tenant router without its transit port", exact(func(rx *fakeReceiver) { rx.routers[1].Ports = []string{"tenant-port"} }), c, grant, ErrNLBEvidence, false},
		{"target switch without the service port", exact(func(rx *fakeReceiver) { rx.switches[0].Ports = []string{"target-port"} }), c, grant, ErrNLBEvidence, false},
		{"foreign port on the service router", exact(func(rx *fakeReceiver) {
			rx.routers[0].Ports = append(rx.routers[0].Ports, "foreign-port")
		}), c, grant, ErrNLBEvidence, false},
		{"foreign route on the service router", exact(func(rx *fakeReceiver) {
			rx.routers[0].StaticRoutes = append(rx.routers[0].StaticRoutes, "foreign-route")
		}), c, grant, ErrNLBEvidence, false},
		{"no tenant router", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.routers = rx.routers[:1]
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"tenant router of another VPC", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.routers[1].ExternalIDs = map[string]string{keyVPCID: "vpc-other"}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"two target switches", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			second := rx.switches[0]
			second.UUID = "target-2"
			rx.switches = append(rx.switches, second)
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"target switch of another VPC", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.switches[0].ExternalIDs = map[string]string{keySubnetID: testTargetSubnet, keyVPCID: "vpc-other"}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"disabled service transit switch port", exact(func(rx *fakeReceiver) {
			off := false
			setLSP(rx, topology.NLBSwitchPort(topology.NLBServiceTransitPort(name)), func(p *nbdb.LogicalSwitchPort) { p.Enabled = &off })
		}), c, grant, ErrNLBEvidence, false},
		{"explicitly enabled switch port is exact", exact(func(rx *fakeReceiver) {
			on := true
			setLSP(rx, topology.NLBSwitchPort(topology.NLBServiceTransitPort(name)), func(p *nbdb.LogicalSwitchPort) { p.Enabled = &on })
		}), c, grant, nil, false},
		{"changed router port options", exact(func(rx *fakeReceiver) {
			for i := range rx.graph.RouterPorts {
				if rx.graph.RouterPorts[i].Name == topology.NLBServiceTransitPort(name) {
					rx.graph.RouterPorts[i].Options = map[string]string{"gateway_mtu": "1400"}
				}
			}
		}), c, grant, ErrNLBEvidence, false},
		{"source-policy return route", exact(func(rx *fakeReceiver) {
			src := "src-ip"
			rx.graph.StaticRoutes[0].Policy = &src
		}), c, grant, ErrNLBEvidence, false},
		{"explicit destination-policy return route is exact", exact(func(rx *fakeReceiver) {
			dst := "dst-ip"
			rx.graph.StaticRoutes[0].Policy = &dst
		}), c, grant, nil, false},
		{"exact topology without its policy", realizeTopology(stamped(30, effect(c.Digest, testBackend)), c), c, grant, nil, true},
		{"exact topology without its policy under the same grant", realizeTopology(stamped(40, effect(c.Digest, testBackend)), c), c, grant, ErrNLBOlder, false},
		{"policy without its reply mark", exact(func(rx *fakeReceiver) { rx.graph.QoS = nil }), c, grant, ErrNLBEvidence, false},
		{"policy without its return policy", exact(func(rx *fakeReceiver) { rx.graph.Policies = nil }), c, grant, ErrNLBEvidence, false},
		{"foreign ACL on the transit switch", exact(func(rx *fakeReceiver) {
			rx.graph.Switches[0].ACLs = append(rx.graph.Switches[0].ACLs, "foreign-acl")
		}), c, grant, ErrNLBEvidence, false},
		{"foreign ACL on the transit switch of a topology without policy", func() *fakeReceiver {
			rx := realizeTopology(stamped(30, effect(c.Digest, testBackend)), c)
			rx.graph.Switches[0].ACLs = []string{"foreign-acl"}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"reply mark not on the target switch", exact(func(rx *fakeReceiver) { rx.switches[0].QoSRules = []string{"target-qos"} }), c, grant, ErrNLBEvidence, false},
		{"service ingress not in the target group", exact(func(rx *fakeReceiver) { rx.groups[0].ACLs = []string{"group-acl"} }), c, grant, ErrNLBEvidence, false},
		{"return policy not on the tenant router", exact(func(rx *fakeReceiver) { rx.routers[1].Policies = []string{"tenant-policy"} }), c, grant, ErrNLBEvidence, false},
		{"service ingress with another label", exact(func(rx *fakeReceiver) { rx.graph.ACLs[2].Label = 2 }), c, grant, ErrNLBEvidence, false},
		{"stateless service ingress", exact(func(rx *fakeReceiver) { rx.graph.ACLs[2].Action = "allow" }), c, grant, ErrNLBEvidence, false},
		{"service ingress in another tier", exact(func(rx *fakeReceiver) { rx.graph.ACLs[2].Tier = 1 }), c, grant, ErrNLBEvidence, false},
		{"listener allow with an option", exact(func(rx *fakeReceiver) {
			rx.graph.ACLs[1].Options = map[string]string{"apply-after-lb": "true"}
		}), c, grant, ErrNLBEvidence, false},
		{"service ingress with empty options is exact", exact(func(rx *fakeReceiver) { rx.graph.ACLs[2].Options = map[string]string{} }), c, grant, nil, false},
		{"listener allow on another port", exact(func(rx *fakeReceiver) {
			rx.graph.ACLs[1].Match = strings.Replace(rx.graph.ACLs[1].Match, "tcp.dst == 80", "tcp.dst == 81", 1)
		}), c, grant, ErrNLBEvidence, false},
		{"reply mark with another value", exact(func(rx *fakeReceiver) { rx.graph.QoS[0].Action = map[string]int{"mark": 2} }), c, grant, ErrNLBEvidence, false},
		{"reply mark with a bandwidth limit", exact(func(rx *fakeReceiver) { rx.graph.QoS[0].Bandwidth = map[string]int{"rate": 1000} }), c, grant, ErrNLBEvidence, false},
		{"reply mark with no bandwidth map is exact", exact(func(rx *fakeReceiver) { rx.graph.QoS[0].Bandwidth = nil }), c, grant, nil, false},
		{"return policy with the single nexthop column", exact(func(rx *fakeReceiver) {
			hop := testTopology.TransitService.Addr().String()
			rx.graph.Policies[0].Nexthop = &hop
		}), c, grant, ErrNLBEvidence, false},
		{"policy rows without the topology", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.graph.Policies = []nbdb.LogicalRouterPolicy{{UUID: "stray", ExternalIDs: map[string]string{nlbKeyScope: name, nlbKeyAllocation: c.AllocationToken}}}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"no target port group", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.groups = nil
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"target port outside its group", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.groups[0].Ports = nil
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"target port off the target switch", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.switches[0].Ports = []string{"target-port"}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"target port without the backend address", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.ports[0].Addresses = []string{"0a:00:00:00:51:21 10.81.1.99"}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"target port of another ENI", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.ports[0].ExternalIDs = map[string]string{keyENIID: "eni-other", keySubnetID: testTargetSubnet, keyVPCID: c.VpcID}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"two target ports", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.ports = append(rx.ports, rx.ports[0])
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"disabled target port", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			off := false
			rx.ports[0].Enabled = &off
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"explicitly enabled target port", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			on := true
			rx.ports[0].Enabled = &on
			return rx
		}(), c, grant, nil, true},
		{"no tenant return port", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.rports = nil
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"two tenant return ports", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			second := rx.rports[0]
			second.UUID = "tenant-port-2"
			rx.rports = append(rx.rports, second)
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"tenant return port of another VPC", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.rports[0].ExternalIDs = map[string]string{keySubnetID: testTargetSubnet, keyVPCID: "vpc-other"}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"tenant return port of another subnet", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.rports[0].ExternalIDs = map[string]string{keySubnetID: "subnet-other", keyVPCID: c.VpcID}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"tenant return port off the tenant router", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.rports[0].UUID = "detached-port"
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"exact policy with a disabled target port", exact(func(rx *fakeReceiver) {
			off := false
			rx.ports[0].Enabled = &off
		}), c, grant, ErrNLBEvidence, false},
		{"target without a backend address", seededReceiver(c, testStream), func() NLBCandidate {
			o := c.clone()
			o.Targets = append(o.Targets, NLBTarget{InstanceID: "i-00000000000000009", Port: 8080})
			return o
		}(), grant, ErrNLBEvidence, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rechecks := 0
			before := receiverRows(tt.rx)
			w := guardedWriter(tt.rx)
			w.Policy = testPolicy(tt.cand)
			err := w.WriteNLB(t.Context(), tt.cand, tt.grant, func(context.Context) error {
				rechecks++
				return nil
			})
			if tt.want != nil {
				require.ErrorIs(t, err, tt.want)
				for _, other := range []error{ErrNLBEvidence, ErrNLBOlder} {
					if !errors.Is(other, tt.want) {
						require.NotErrorIs(t, err, other)
					}
				}
			} else {
				require.NoError(t, err)
			}
			writes := tt.rx.writes()
			if !tt.write {
				assert.Empty(t, writes)
				assert.Zero(t, rechecks, "no write, no recheck")
				return
			}
			require.Len(t, writes, 1)
			assert.Equal(t, 1, rechecks)
			wr := writes[0]
			assert.Equal(t, before.routers[0], wr.Router, "the write is guarded by the router as read")
			assert.Equal(t, nlbStamp(name, c.AllocationToken, tt.cand.OwnerRevision, grant.Token, testStream), wr.Stamp)
			wantVips := map[string]string{"10.81.1.4:80": testBackend + ":8080"}
			if len(tt.cand.Targets) == 0 {
				wantVips = map[string]string{}
			}
			assert.Equal(t, wantVips, wr.Effect.Vips)
			assert.Equal(t, map[string]string{nlbKeyScope: name, nlbKeyDigest: tt.cand.Digest}, wr.Effect.ExternalIDs)
			if len(before.lbs) == 0 {
				assert.Nil(t, wr.Current)
			} else {
				require.NotNil(t, wr.Current)
				assert.Equal(t, before.lbs[0], *wr.Current, "an update is guarded by the load balancer as read")
			}
			if !before.graph.TopologyEmpty() && !before.graph.PolicyEmpty() {
				assert.Nil(t, wr.Topology, "an exact topology is not written again")
				assert.Nil(t, wr.Policy, "an exact policy is not written again")
				assert.Nil(t, wr.TenantRouter)
				assert.Nil(t, wr.TargetSwitch)
				return
			}
			if before.graph.TopologyEmpty() {
				require.NotNil(t, wr.Topology)
				assert.Equal(t, guardedWriter(tt.rx).closedTopology(name, tt.cand), *wr.Topology)
				assert.Nil(t, wr.Transit, "the transit switch is created with its rules")
			} else {
				assert.Nil(t, wr.Topology, "an exact topology is not written again")
				require.NotNil(t, wr.Transit)
				assert.Equal(t, before.graph.Switches[0], *wr.Transit, "the adopted transit switch is guarded as read")
			}
			require.NotNil(t, wr.Policy)
			assert.Equal(t, guardedWriter(tt.rx).servicePolicy(name, tt.cand), *wr.Policy)
			require.NotNil(t, wr.TargetGroup)
			assert.Equal(t, before.groups[0], *wr.TargetGroup, "the target port group is guarded as read")
			require.NotNil(t, wr.TargetPort)
			assert.Equal(t, before.ports[0], *wr.TargetPort, "the target port is guarded as read")
			require.NotNil(t, wr.ReturnPort)
			assert.Equal(t, before.rports[0], *wr.ReturnPort, "the tenant return port is guarded as read")
			require.NotNil(t, wr.TenantRouter)
			require.NotNil(t, wr.TargetSwitch)
			assert.Equal(t, before.routers[1], *wr.TenantRouter, "the tenant router is guarded as read")
			assert.Equal(t, before.switches[0], *wr.TargetSwitch, "the target switch is guarded as read")
		})
	}
}

// setLSP edits the graph's switch port named name.
func setLSP(rx *fakeReceiver, name string, edit func(*nbdb.LogicalSwitchPort)) {
	for i := range rx.graph.SwitchPorts {
		if rx.graph.SwitchPorts[i].Name == name {
			edit(&rx.graph.SwitchPorts[i])
		}
	}
}

func receiverRows(f *fakeReceiver) fakeReceiver {
	return fakeReceiver{routers: slices.Clone(f.routers), switches: slices.Clone(f.switches),
		ports: slices.Clone(f.ports), rports: slices.Clone(f.rports), groups: slices.Clone(f.groups), lbs: slices.Clone(f.lbs), graph: f.graph}
}

// An invalid topology input is refused before any read or write.
func TestGuardedNLBWriter_RefusesInvalidTopologyInput(t *testing.T) {
	c := *nlbCandidate(3)
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	pfx := netip.MustParsePrefix
	tests := []struct {
		name string
		edit func(*NLBTopologyInput)
	}{
		{"no target subnet", func(in *NLBTopologyInput) { in.TargetSubnetID = "" }},
		{"no gateway chassis", func(in *NLBTopologyInput) { in.GatewayChassis = "" }},
		{"transit wider than /30", func(in *NLBTopologyInput) {
			in.TransitTenant, in.TransitService = pfx("169.254.250.1/29"), pfx("169.254.250.2/29")
		}},
		{"transit ends in two networks", func(in *NLBTopologyInput) { in.TransitService = pfx("169.254.250.6/30") }},
		{"both transit ends on one address", func(in *NLBTopologyInput) { in.TransitService = in.TransitTenant }},
		{"transit end on the network address", func(in *NLBTopologyInput) { in.TransitTenant = pfx("169.254.250.0/30") }},
		{"tenant transit end on the broadcast address", func(in *NLBTopologyInput) { in.TransitTenant = pfx("169.254.250.3/30") }},
		{"service transit end on the broadcast address", func(in *NLBTopologyInput) { in.TransitService = pfx("169.254.250.3/30") }},
		{"IPv6 transit", func(in *NLBTopologyInput) {
			in.TransitTenant, in.TransitService = pfx("fd00::1/126"), pfx("fd00::2/126")
		}},
		{"no target leg", func(in *NLBTopologyInput) { in.TargetLeg = netip.Prefix{} }},
		{"no return prefix", func(in *NLBTopologyInput) { in.ReturnPrefixes = nil }},
		{"return prefix with host bits", func(in *NLBTopologyInput) { in.ReturnPrefixes = []netip.Prefix{pfx("10.81.1.7/16")} }},
		{"repeated return prefix", func(in *NLBTopologyInput) {
			in.ReturnPrefixes = []netip.Prefix{pfx("10.81.0.0/16"), pfx("10.82.0.0/16"), pfx("10.81.0.0/16")}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rx := seededReceiver(c, testStream)
			w := guardedWriter(rx)
			w.Topology.ReturnPrefixes = slices.Clone(w.Topology.ReturnPrefixes)
			tt.edit(&w.Topology)
			err := w.WriteNLB(t.Context(), c, grant, func(context.Context) error { return nil })
			require.ErrorIs(t, err, ErrNLBEvidence)
			assert.Empty(t, rx.writes())
			assert.Zero(t, rx.reads, "the input is refused before any receiver read")
		})
	}
}

// A policy input that is not tied to the sealed candidate, or that lacks the
// exact outbound permission to its one target, is refused before any read or write.
func TestGuardedNLBWriter_RefusesInvalidPolicyInput(t *testing.T) {
	c := *nlbCandidate(3)
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	pfx := netip.MustParsePrefix
	tests := []struct {
		name string
		edit func(*NLBPolicyInput)
	}{
		{"no outbound permission", func(in *NLBPolicyInput) { in.Outbound, in.OutboundPort = netip.Prefix{}, 0 }},
		{"outbound permission to another address", func(in *NLBPolicyInput) { in.Outbound = pfx("10.81.1.22/32") }},
		{"outbound permission to the target's subnet", func(in *NLBPolicyInput) { in.Outbound = pfx("10.81.1.0/24") }},
		{"outbound permission to another port", func(in *NLBPolicyInput) { in.OutboundPort = 8081 }},
		{"outbound permission to an IPv6 address", func(in *NLBPolicyInput) { in.Outbound = pfx("fd00::21/128") }},
		{"another account", func(in *NLBPolicyInput) { in.AccountID = "000000000002" }},
		{"another VPC", func(in *NLBPolicyInput) { in.VpcID = "vpc-other" }},
		{"another mapping", func(in *NLBPolicyInput) { in.SubnetID = "subnet-other" }},
		{"another VIP", func(in *NLBPolicyInput) { in.VIP = "10.81.1.5" }},
		{"another allocation of the same VIP", func(in *NLBPolicyInput) { in.AllocationToken = "alloc-reused" }},
		{"an earlier owner revision", func(in *NLBPolicyInput) { in.OwnerRevision, in.Digest = 2, nlbCandidate(2).Digest }},
		{"a later owner revision", func(in *NLBPolicyInput) { in.OwnerRevision, in.Digest = 4, nlbCandidate(4).Digest }},
		{"another digest at the same revision", func(in *NLBPolicyInput) { in.Digest = "digest-other" }},
		{"another listener", func(in *NLBPolicyInput) { in.ListenerArn += "-other" }},
		{"group the load balancer does not hold", func(in *NLBPolicyInput) { in.NLBGroup = "sg-other" }},
		{"no target group", func(in *NLBPolicyInput) { in.TargetGroup = "" }},
		{"no target ENI", func(in *NLBPolicyInput) { in.TargetENI = "" }},
		{"no listener source", func(in *NLBPolicyInput) { in.ListenerSource = netip.Prefix{} }},
		{"IPv6 listener source", func(in *NLBPolicyInput) { in.ListenerSource = pfx("fd00::/64") }},
		{"listener source with host bits", func(in *NLBPolicyInput) { in.ListenerSource = pfx("10.81.1.7/16") }},
		{"zero reply label", func(in *NLBPolicyInput) { in.Label = 0 }},
		{"reply label wider than 32 bits", func(in *NLBPolicyInput) { in.Label = 1 << 32 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rx := seededReceiver(c, testStream)
			w := guardedWriter(rx)
			tt.edit(w.Policy)
			err := w.WriteNLB(t.Context(), c, grant, func(context.Context) error { return nil })
			require.ErrorIs(t, err, ErrNLBEvidence)
			assert.Empty(t, rx.writes())
			assert.Zero(t, rx.reads, "the input is refused before any receiver read")
		})
	}
}

// Without a policy input the writer closes the topology only, and refuses any
// policy row it finds, so a policy is never left half managed.
func TestGuardedNLBWriter_WithoutPolicyInput(t *testing.T) {
	c := *nlbCandidate(3)
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	noPolicy := func(rx *fakeReceiver) *GuardedNLBWriter {
		w := guardedWriter(rx)
		w.Policy = nil
		return w
	}
	t.Run("topology only", func(t *testing.T) {
		rx := seededReceiver(c, testStream)
		require.NoError(t, noPolicy(rx).WriteNLB(t.Context(), c, grant, func(context.Context) error { return nil }))
		require.Len(t, rx.writes(), 1)
		wr := rx.writes()[0]
		require.NotNil(t, wr.Topology)
		assert.Nil(t, wr.Policy)
		assert.Nil(t, wr.TargetGroup)
		assert.Nil(t, wr.Transit)
	})
	written := func() *fakeReceiver {
		name, _ := NLBServiceRouterSeed(c, testStream)
		tcp := "tcp"
		lb := ovn.NLBLoadBalancer{UUID: "lb-1", Name: name, Vips: map[string]string{"10.81.1.4:80": testBackend + ":8080"}, Protocol: &tcp,
			ExternalIDs: map[string]string{nlbKeyScope: name, nlbKeyDigest: c.Digest}}
		ids := nlbStamp(name, c.AllocationToken, c.OwnerRevision, kvsync.Token{Holder: "node-1", Generation: 30}, testStream)
		return withParents(&fakeReceiver{
			routers: []ovn.NLBRouter{{UUID: "router-uuid", Name: name, LoadBalancer: []string{lb.UUID}, ExternalIDs: ids}},
			lbs:     []ovn.NLBLoadBalancer{lb},
		}, c)
	}
	t.Run("exact topology is skipped", func(t *testing.T) {
		rx := realizeTopology(written(), c)
		require.NoError(t, noPolicy(rx).WriteNLB(t.Context(), c, grant, func(context.Context) error { return nil }))
		assert.Empty(t, rx.writes())
	})
	for name, rx := range map[string]*fakeReceiver{
		"policy rows present": realize(written(), c),
		"a rule on the transit": func() *fakeReceiver {
			rx := realizeTopology(written(), c)
			rx.graph.Switches[0].ACLs = []string{"acl"}
			return rx
		}(),
		"a stray scoped reply mark": func() *fakeReceiver {
			rx := realizeTopology(written(), c)
			rx.graph.QoS = []ovn.NLBQoS{{UUID: "q", ExternalIDs: map[string]string{nlbKeyScope: nlbScope(c)}}}
			return rx
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			err := noPolicy(rx).WriteNLB(t.Context(), c, grant, func(context.Context) error { return nil })
			require.ErrorIs(t, err, ErrNLBEvidence)
			assert.Empty(t, rx.writes())
		})
	}
}

// A failed recheck stops the prepared write.
func TestGuardedNLBWriter_RecheckFailureSubmitsNothing(t *testing.T) {
	c := *nlbCandidate(3)
	rx := seededReceiver(c, testStream)
	lost := errors.New("lost")
	err := guardedWriter(rx).WriteNLB(t.Context(), c, NLBGrant{Token: kvsync.Token{Generation: 9}, Stream: testStream},
		func(context.Context) error { return lost })
	require.ErrorIs(t, err, lost)
	assert.Empty(t, rx.writes())
}
