//test:in-package — the elected writer reads the fixture candidate through the
//unexported projectOVNFixture and the package ovnCreateHarness.

package elbv2

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SPINIFEX_OVN_NLB_NB names a lab OVN Northbound server ("tcp:host:port") for
// the elected writer. CI has none, so these cases are skipped there; the
// ordinary network stages stay on the in-memory mock either way.
const nlbLabEnv = "SPINIFEX_OVN_NLB_NB"

// SPINIFEX_OVN_NLB_GATEWAY names the gateway chassis of the closed topology
// when the lab server has real chassis; the default binds to no chassis.
const nlbGatewayEnv = "SPINIFEX_OVN_NLB_GATEWAY"

// fixtureBackends is the fixed address of each fixture instance.
var fixtureBackends = map[string]string{
	targetID(1): "10.81.1.21", targetID(2): "10.81.1.22", targetID(3): "10.81.1.23",
}

// splitBackends is the fixed address of each fixture instance in the distinct
// backend subnet.
var splitBackends = map[string]string{
	targetID(1): "10.81.2.21", targetID(2): "10.81.2.22", targetID(3): "10.81.2.23",
}

// fixturePlan is where the fixture's targets live: the mapped subnet, or a
// distinct subnet of the same VPC when the harness names a backend subnet.
// gateway is the tenant router's address on it, and leg the service router's.
type fixturePlan struct {
	subnet       string
	gateway, leg netip.Prefix
	backends     map[string]string
}

func (h *ovnCreateHarness) plan() fixturePlan {
	if h.backendSubnet == "" || h.backendSubnet == h.subnetID {
		return fixturePlan{subnet: h.subnetID, gateway: netip.MustParsePrefix("10.81.1.1/24"),
			leg: netip.MustParsePrefix("10.81.1.250/24"), backends: fixtureBackends}
	}
	return fixturePlan{subnet: h.backendSubnet, gateway: netip.MustParsePrefix("10.81.2.1/24"),
		leg: netip.MustParsePrefix("10.81.2.250/24"), backends: splitBackends}
}

// fixtureTopology is the closed-topology input of the fixture: its VPC prefix, the
// targets' subnet, a fixed transit /30 and one gateway chassis.
func fixtureTopology(h *ovnCreateHarness) reconcile.NLBTopologyInput {
	gateway := os.Getenv(nlbGatewayEnv)
	if gateway == "" {
		gateway = "nlbfx-gateway-1"
	}
	p := h.plan()
	return reconcile.NLBTopologyInput{
		TargetSubnetID: p.subnet,
		TransitTenant:  netip.MustParsePrefix("169.254.250.1/30"),
		TransitService: netip.MustParsePrefix("169.254.250.2/30"),
		TargetLeg:      p.leg,
		GatewayChassis: gateway,
		ReturnPrefixes: []netip.Prefix{netip.MustParsePrefix("10.81.0.0/16")},
	}
}

// gatedReceiver is a real guarded Northbound connection that can hold the
// first witness read, the first write or the first unpublish, and holds every
// witness read after the first pass when later is set. Parent reads are not gated.
type gatedReceiver struct {
	*ovn.NLBWriter

	holdRead, holdApply, holdUnpublish bool
	holdGroups                         bool
	later                              bool
	reached, resume                    chan struct{}
	done                               <-chan struct{}

	mu                                  sync.Mutex
	witness                             string
	reads, writes, unpublishes, retires int
	groupReads                          int
}

var _ reconcile.NLBReceiver = (*gatedReceiver)(nil)

func (g *gatedReceiver) wait(ctx context.Context) {
	close(g.reached)
	select {
	case <-g.resume:
	case <-ctx.Done():
	}
}

func (g *gatedReceiver) ReadRouters(ctx context.Context, name string) ([]ovn.NLBRouter, error) {
	g.mu.Lock()
	if g.witness == "" {
		g.witness = name
	}
	if name != g.witness {
		g.mu.Unlock()
		return g.NLBWriter.ReadRouters(ctx, name)
	}
	g.reads++
	n := g.reads
	g.mu.Unlock()
	if n == 1 && g.holdRead {
		g.wait(ctx)
	}
	if n > 1 && g.later {
		select {
		case <-g.done:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}
	return g.NLBWriter.ReadRouters(ctx, name)
}

func (g *gatedReceiver) Apply(ctx context.Context, wr ovn.NLBWrite) (string, error) {
	g.mu.Lock()
	g.writes++
	n := g.writes
	g.mu.Unlock()
	if n == 1 && g.holdApply {
		g.wait(ctx)
	}
	return g.NLBWriter.Apply(ctx, wr)
}

func (g *gatedReceiver) applied() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.writes
}

// writeResult is one WriteNLB call of an elected pass.
type writeResult struct {
	grant reconcile.NLBGrant
	err   error
}

// resultWriter reports every write of the elected stage.
type resultWriter struct {
	inner   reconcile.NLBWriter
	results chan writeResult
}

var _ reconcile.NLBWriter = (*resultWriter)(nil)

func (w *resultWriter) WriteNLB(ctx context.Context, c reconcile.NLBCandidate, grant reconcile.NLBGrant, recheck func(context.Context) error) error {
	err := w.inner.WriteNLB(ctx, c, grant, recheck)
	w.results <- writeResult{grant, err}
	return err
}

func (w *resultWriter) await(t *testing.T, within time.Duration, what string) writeResult {
	t.Helper()
	select {
	case r := <-w.results:
		return r
	case <-time.After(within):
		t.Fatalf("%s did not finish", what)
		return writeResult{}
	}
}

// nlbLab is the lab Northbound server with the scoped rows of one fixture.
type nlbLab struct {
	h        *ovnCreateHarness
	endpoint string
	raw      client.Client
	scope    string
	control  string
	topo     reconcile.NLBTopologyInput
	tenant   string
	target   string
	mapped   string
	policy   policyLab
	second   string
	done     chan struct{}
	// afterRead runs once in a fixture removal after its reads and before its
	// transaction, when set.
	afterRead func()
	// beforeRootDelete runs once in teardown and removeSecond immediately
	// before the transaction that deletes their root rows, when set.
	beforeRootDelete func()
}

func newNLBLab(h *ovnCreateHarness) *nlbLab {
	h.t.Helper()
	endpoint := os.Getenv(nlbLabEnv)
	if endpoint == "" {
		h.t.Skip(nlbLabEnv + " names a lab OVN Northbound server")
	}
	m, err := ovn.NLBDatabaseModel()
	require.NoError(h.t, err)
	raw, err := client.NewOVSDBClient(m, client.WithEndpoint(endpoint))
	require.NoError(h.t, err)
	require.NoError(h.t, raw.Connect(h.t.Context()))
	h.t.Cleanup(raw.Close)
	done := make(chan struct{})
	h.t.Cleanup(func() { close(done) })
	return &nlbLab{h: h, endpoint: endpoint, raw: raw, done: done}
}

func (l *nlbLab) must(ops ...ovsdb.Operation) []ovsdb.OperationResult {
	l.h.t.Helper()
	res, err := l.raw.Transact(l.h.t.Context(), ops...)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(res, ops)
	}
	require.NoError(l.h.t, err)
	return res
}

func (l *nlbLab) create(m model.Model) []ovsdb.Operation {
	ops, err := l.raw.Create(m)
	require.NoError(l.h.t, err)
	return ops
}

// seed pre-establishes the empty service router of c on the current sync
// stream, the tenant router with its tagged subnet ports and an unrelated
// route, the mapped subnet's switch with its proxy ARP router port and an
// instance port, the backend subnet's switch and router port when the plan
// names a distinct one, and an unrelated control router with its own load balancer.
func (l *nlbLab) seed(c *reconcile.NLBCandidate) {
	l.h.t.Helper()
	l.must(l.seedOps(c)...)
}

// seedOps records the names of the seed rows of c and returns the seed
// transaction without running it. Each fixture row carries the run's owner.
func (l *nlbLab) seedOps(c *reconcile.NLBCandidate) []ovsdb.Operation {
	t := l.h.t
	t.Helper()
	l.h.warmSync()
	stream, err := reconcile.NewLeaderLease(kvstore.OpenSyncBucket(l.h.js), reconcile.KeyVPCDReconcile, "seed").StreamStamp(t.Context())
	require.NoError(t, err)
	name, ids := reconcile.NLBServiceRouterSeed(*c, stream)
	l.scope = name
	b := make([]byte, 4)
	_, err = rand.Read(b)
	require.NoError(t, err)
	l.control = "nlbfx-control-" + hex.EncodeToString(b)
	tcp := "tcp"
	ops := append(l.create(&ovn.NLBRouter{UUID: "svc", Name: name, ExternalIDs: ids}),
		l.create(&ovn.NLBLoadBalancer{UUID: "ctrl_lb", Name: l.control, Vips: map[string]string{"10.9.9.9:80": "10.9.9.10:80"},
			Protocol: &tcp, ExternalIDs: map[string]string{"owner": l.control}})...)
	ops = append(ops, l.create(&ovn.NLBRouter{UUID: "ctrl", Name: l.control, LoadBalancer: []string{"ctrl_lb"},
		ExternalIDs: map[string]string{"owner": l.control}})...)

	l.topo = fixtureTopology(l.h)
	mapped, subnet := c.SubnetID, l.topo.TargetSubnetID
	l.tenant, l.target, l.mapped = topology.VPCRouter(c.VpcID), topology.SubnetSwitch(subnet), topology.SubnetSwitchRouterPort(mapped)
	subnetIDs := func(subnet string) map[string]string {
		return map[string]string{"spinifex:subnet_id": subnet, "spinifex:vpc_id": c.VpcID, "owner": l.control}
	}
	tenantPorts := []string{"ten_port"}
	ops = append(ops, l.create(&nbdb.LogicalRouterPort{UUID: "ten_port", Name: topology.SubnetRouterPort(mapped),
		MAC: "0a:00:00:00:51:01", Networks: []string{"10.81.1.1/24"}, ExternalIDs: subnetIDs(mapped)})...)
	ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "mapped_port", Name: l.mapped, Type: "router", Addresses: []string{"router"},
		Options: map[string]string{"router-port": topology.SubnetRouterPort(mapped), "arp_proxy": "10.81.1.77"}, ExternalIDs: subnetIDs(mapped)})...)
	ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "tgt_port", Name: "nlbfx-port-" + mapped,
		Addresses: []string{"0a:00:00:00:51:15 10.81.1.21"}, ExternalIDs: map[string]string{"owner": l.control}})...)
	ops = append(ops, l.create(&ovn.NLBSwitch{UUID: "mapped_sw", Name: topology.SubnetSwitch(mapped), Ports: []string{"mapped_port", "tgt_port"},
		ExternalIDs: subnetIDs(mapped)})...)
	if subnet != mapped {
		p := l.h.plan()
		tenantPorts = append(tenantPorts, "backend_port")
		ops = append(ops, l.create(&nbdb.LogicalRouterPort{UUID: "backend_port", Name: topology.SubnetRouterPort(subnet),
			MAC: "0a:00:00:00:52:01", Networks: []string{p.gateway.String()}, ExternalIDs: subnetIDs(subnet)})...)
		ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "backend_lsp", Name: topology.SubnetSwitchRouterPort(subnet), Type: "router",
			Addresses: []string{"router"}, Options: map[string]string{"router-port": topology.SubnetRouterPort(subnet)}, ExternalIDs: subnetIDs(subnet)})...)
		ops = append(ops, l.create(&ovn.NLBSwitch{UUID: "backend_sw", Name: l.target, Ports: []string{"backend_lsp"}, ExternalIDs: subnetIDs(subnet)})...)
	}
	ops = append(ops, l.create(&nbdb.LogicalRouterStaticRoute{UUID: "ten_route", IPPrefix: "192.0.2.0/24", Nexthop: "10.81.1.254",
		ExternalIDs: map[string]string{"owner": l.control}})...)
	return append(ops, l.create(&ovn.NLBRouter{UUID: "ten", Name: l.tenant, Ports: tenantPorts, StaticRoutes: []string{"ten_route"},
		ExternalIDs: map[string]string{"spinifex:vpc_id": c.VpcID, "owner": l.control}})...)
}

func (l *nlbLab) connect() *ovn.NLBWriter {
	w, err := ovn.ConnectNLBWriter(l.h.t.Context(), l.endpoint)
	require.NoError(l.h.t, err)
	l.h.t.Cleanup(w.Close)
	return w
}

func (l *nlbLab) receiver() *gatedReceiver {
	return &gatedReceiver{NLBWriter: l.connect(), reached: make(chan struct{}), resume: make(chan struct{}), done: l.done}
}

// labState is the service router, its scoped load balancers and topology,
// the shared parents and the control rows, as the server holds them.
type labState struct {
	Routers []ovn.NLBRouter
	LBs     []ovn.NLBLoadBalancer
	Graph   ovn.NLBGraph
	Tenant  []ovn.NLBRouter
	Target  []ovn.NLBSwitch
	Control []ovn.NLBRouter
	CtrlLBs []ovn.NLBLoadBalancer
}

func (l *nlbLab) state(r *ovn.NLBWriter) labState {
	ctx := l.h.t.Context()
	var s labState
	var err error
	s.Routers, err = r.ReadRouters(ctx, l.scope)
	require.NoError(l.h.t, err)
	s.LBs, err = r.ReadLoadBalancers(ctx, "spinifex:nlb_scope", l.scope)
	require.NoError(l.h.t, err)
	s.Graph, err = r.ReadGraph(ctx, "spinifex:nlb_scope", l.scope)
	require.NoError(l.h.t, err)
	s.Tenant, err = r.ReadRouters(ctx, l.tenant)
	require.NoError(l.h.t, err)
	s.Target, err = r.ReadSwitches(ctx, l.target)
	require.NoError(l.h.t, err)
	s.Control, err = r.ReadRouters(ctx, l.control)
	require.NoError(l.h.t, err)
	s.CtrlLBs, err = r.ReadLoadBalancers(ctx, "owner", l.control)
	require.NoError(l.h.t, err)
	return s.canonical()
}

// canonical orders every row list of s by UUID. A Northbound server returns
// table rows in no fixed order, and a clustered one returns them in another
// order on each read; each row's columns are kept as read.
func (s labState) canonical() labState {
	router := func(r ovn.NLBRouter) string { return r.UUID }
	lb := func(r ovn.NLBLoadBalancer) string { return r.UUID }
	sw := func(r ovn.NLBSwitch) string { return r.UUID }
	s.Routers, s.Tenant, s.Control = byUUID(s.Routers, router), byUUID(s.Tenant, router), byUUID(s.Control, router)
	s.LBs, s.CtrlLBs = byUUID(s.LBs, lb), byUUID(s.CtrlLBs, lb)
	s.Target = byUUID(s.Target, sw)
	g := &s.Graph
	g.Switches = byUUID(g.Switches, sw)
	g.SwitchPorts = byUUID(g.SwitchPorts, func(r nbdb.LogicalSwitchPort) string { return r.UUID })
	g.RouterPorts = byUUID(g.RouterPorts, func(r nbdb.LogicalRouterPort) string { return r.UUID })
	g.Gateways = byUUID(g.Gateways, func(r nbdb.GatewayChassis) string { return r.UUID })
	g.StaticRoutes = byUUID(g.StaticRoutes, func(r nbdb.LogicalRouterStaticRoute) string { return r.UUID })
	g.ACLs = byUUID(g.ACLs, func(r ovn.NLBACL) string { return r.UUID })
	g.QoS = byUUID(g.QoS, func(r ovn.NLBQoS) string { return r.UUID })
	g.Policies = byUUID(g.Policies, func(r nbdb.LogicalRouterPolicy) string { return r.UUID })
	return s
}

func byUUID[T any](rows []T, uuid func(T) string) []T {
	out := slices.Clone(rows)
	slices.SortFunc(out, func(a, b T) int { return strings.Compare(uuid(a), uuid(b)) })
	return out
}

// The same router ports read in another order compare equal, and a changed
// column, a lost row or another row UUID still compares unequal.
func TestNLBLabState_RowOrderIsCanonical(t *testing.T) {
	ten := nbdb.LogicalRouterPort{UUID: "15c98bbd", Name: "scope-ten", MAC: "02:b4:9e:a4:4f:ea",
		Networks: []string{"169.254.250.1/30"}, GatewayChassis: []string{"5e5487e1"}}
	tgt := nbdb.LogicalRouterPort{UUID: "af379135", Name: "scope-tgt", MAC: "02:48:4b:19:4f:51", Networks: []string{"10.81.2.250/24"}}
	read := func(ports ...nbdb.LogicalRouterPort) labState {
		return labState{Routers: []ovn.NLBRouter{{UUID: "82da9aee", Ports: []string{tgt.UUID, ten.UUID}}},
			Graph: ovn.NLBGraph{RouterPorts: ports}}.canonical()
	}
	require.NotEqual(t, []nbdb.LogicalRouterPort{tgt, ten}, []nbdb.LogicalRouterPort{ten, tgt}, "the two reads differ only in row order")
	first := read(tgt, ten)
	assert.Equal(t, first, read(ten, tgt), "the same rows in another order compare equal")

	moved := tgt
	moved.Networks = []string{"10.81.2.251/24"}
	assert.NotEqual(t, first, read(ten, moved), "a changed column still differs")
	assert.NotEqual(t, first, read(ten), "a lost row still differs")
	other := tgt
	other.UUID = "0f000000"
	assert.NotEqual(t, first, read(ten, other), "another row UUID still differs")
}

// requireWritten asserts the exact effect of c under grant and returns it.
func (l *nlbLab) requireWritten(r *ovn.NLBWriter, c *reconcile.NLBCandidate, grant reconcile.NLBGrant, backends string) labState {
	l.h.t.Helper()
	return l.requireEffect(l.state(r), c, grant, backends)
}

// requireEffect asserts that s is the exact effect of c under grant.
func (l *nlbLab) requireEffect(s labState, c *reconcile.NLBCandidate, grant reconcile.NLBGrant, backends string) labState {
	t := l.h.t
	t.Helper()
	require.Len(t, s.Routers, 1)
	require.Len(t, s.LBs, 1)
	assert.Equal(t, []string{s.LBs[0].UUID}, s.Routers[0].LoadBalancer)
	ids := s.Routers[0].ExternalIDs
	assert.Equal(t, grant.Token.Holder, ids["spinifex:nlb_grant_holder"])
	assert.Equal(t, uintString(grant.Token.Generation), ids["spinifex:nlb_grant_generation"])
	assert.Equal(t, uintString(c.OwnerRevision), ids["spinifex:nlb_owner_revision"])
	if backends == "" {
		assert.Empty(t, s.LBs[0].Vips)
	} else {
		assert.Equal(t, map[string]string{c.VIP + ":80": backends}, s.LBs[0].Vips)
	}
	assert.Equal(t, c.Digest, s.LBs[0].ExternalIDs["spinifex:nlb_digest"])
	l.requireTopology(s, c)
	require.Len(t, s.Control, 1)
	require.Len(t, s.CtrlLBs, 1)
	assert.Equal(t, []string{s.CtrlLBs[0].UUID}, s.Control[0].LoadBalancer)
	return s
}

// requireTopology asserts the closed topology of c: every owned row tagged,
// both transit ports on the one gateway chassis, the service router's ports
// and return route, one element in each parent, and no VIP route or arp_proxy.
func (l *nlbLab) requireTopology(s labState, c *reconcile.NLBCandidate) {
	t := l.h.t
	t.Helper()
	g, in := s.Graph, l.topo
	tags := map[string]string{"spinifex:nlb_scope": l.scope, "spinifex:nlb_allocation": c.AllocationToken}
	require.Len(t, g.Switches, 1)
	require.Len(t, g.SwitchPorts, 3)
	require.Len(t, g.RouterPorts, 3)
	require.Len(t, g.Gateways, 2)
	require.Len(t, g.StaticRoutes, 1)
	lsp, lrp, gc := map[string]nbdb.LogicalSwitchPort{}, map[string]nbdb.LogicalRouterPort{}, map[string]nbdb.GatewayChassis{}
	for _, p := range g.SwitchPorts {
		assert.Equal(t, tags, p.ExternalIDs)
		lsp[p.Name] = p
	}
	for _, p := range g.RouterPorts {
		assert.Equal(t, tags, p.ExternalIDs)
		lrp[p.Name] = p
	}
	for _, x := range g.Gateways {
		assert.Equal(t, tags, x.ExternalIDs)
		assert.Equal(t, in.GatewayChassis, x.ChassisName)
		assert.Equal(t, topology.NLBGatewayPriority, x.Priority)
		gc[x.UUID] = x
	}
	ten, svc, tgt := topology.NLBTenantTransitPort(l.scope), topology.NLBServiceTransitPort(l.scope), topology.NLBServiceTargetPort(l.scope)
	assert.Equal(t, topology.NLBTransitSwitch(l.scope), g.Switches[0].Name)
	assert.Equal(t, tags, g.Switches[0].ExternalIDs)
	assert.ElementsMatch(t, []string{lsp[topology.NLBSwitchPort(ten)].UUID, lsp[topology.NLBSwitchPort(svc)].UUID}, g.Switches[0].Ports)
	for name, net := range map[string]netip.Prefix{ten: in.TransitTenant, svc: in.TransitService, tgt: in.TargetLeg} {
		require.Contains(t, lrp, name)
		assert.Equal(t, []string{net.String()}, lrp[name].Networks)
		assert.Nil(t, lrp[name].Peer)
		assert.Equal(t, map[string]string{"router-port": name}, lsp[topology.NLBSwitchPort(name)].Options, "no arp_proxy")
		assert.Equal(t, "router", lsp[topology.NLBSwitchPort(name)].Type)
	}
	for _, name := range []string{ten, svc} {
		require.Len(t, lrp[name].GatewayChassis, 1, "%s redirects through one gateway chassis", name)
		assert.Equal(t, name+"-"+in.GatewayChassis, gc[lrp[name].GatewayChassis[0]].Name)
	}
	assert.Empty(t, lrp[tgt].GatewayChassis)

	require.Len(t, s.Routers, 1)
	assert.ElementsMatch(t, []string{lrp[svc].UUID, lrp[tgt].UUID}, s.Routers[0].Ports)
	assert.Equal(t, []string{g.StaticRoutes[0].UUID}, s.Routers[0].StaticRoutes)
	route := g.StaticRoutes[0]
	assert.Equal(t, in.ReturnPrefixes[0].String(), route.IPPrefix)
	assert.Equal(t, in.TransitTenant.Addr().String(), route.Nexthop)
	assert.Equal(t, tags, route.ExternalIDs)

	require.Len(t, s.Tenant, 1)
	assert.Contains(t, s.Tenant[0].Ports, lrp[ten].UUID)
	// A packet fixture also attaches its default route to the internet gateway.
	seeded := slices.DeleteFunc(slices.Clone(s.Tenant[0].StaticRoutes), func(id string) bool {
		rows := l.rawRows("Logical_Router_Static_Route", "_uuid", ovsdb.UUID{GoUUID: id})
		return len(rows) == 1 && rows[0]["ip_prefix"] == "0.0.0.0/0"
	})
	require.Len(t, seeded, 1, "the tenant router keeps only its seeded routes, so no VIP route")
	for _, prefix := range []string{c.VIP, c.VIP + "/32"} {
		for _, r := range l.rawRows("Logical_Router_Static_Route", "ip_prefix", prefix) {
			assert.NotContains(t, s.Tenant[0].StaticRoutes, r["_uuid"].(ovsdb.UUID).GoUUID, "no exact VIP route on the tenant router")
		}
	}
	require.Len(t, s.Target, 1)
	assert.Contains(t, s.Target[0].Ports, lsp[topology.NLBSwitchPort(tgt)].UUID)
}

func uintString(v uint64) string { return strconv.FormatUint(v, 10) }

// driftLB rewrites the scoped load balancer's VIPs outside the writer.
func (l *nlbLab) driftLB(uuid string) {
	lb := &ovn.NLBLoadBalancer{UUID: uuid, Vips: map[string]string{"10.81.1.250:80": "10.81.1.99:80"}}
	ops, err := l.raw.Where(lb).Update(lb, &lb.Vips)
	require.NoError(l.h.t, err)
	l.must(ops...)
}

// writerLoop is one drift loop of the concrete reconciler with only the
// guarded writer selected, under a vpcd-a lease on its own sync handle.
func (h *ovnCreateHarness) writerLoop(src reconcile.NLBSource, rx reconcile.NLBReceiver) (*resultWriter, stageLoop) {
	return h.policyLoop(src, rx, nil)
}

// policyLoop is writerLoop with the guarded writer's policy input set.
func (h *ovnCreateHarness) policyLoop(src reconcile.NLBSource, rx reconcile.NLBReceiver, policy *reconcile.NLBPolicyInput) (*resultWriter, stageLoop) {
	return h.observedLoop(src, rx, policy, nil)
}

// observedLoop is policyLoop with the fixture's observation of the installed policy.
func (h *ovnCreateHarness) observedLoop(src reconcile.NLBSource, rx reconcile.NLBReceiver, policy *reconcile.NLBPolicyInput,
	observed *reconcile.NLBPolicyObservation) (*resultWriter, stageLoop) {
	w := &resultWriter{inner: &reconcile.GuardedNLBWriter{Receiver: rx, Backends: h.plan().backends, Topology: fixtureTopology(h),
		Policy: policy, Observed: observed}, results: make(chan writeResult, 8)}
	lease := reconcile.NewLeaderLease(kvstore.OpenSyncBucket(h.js), reconcile.KeyVPCDReconcile, "vpcd-a")
	h.warmSync()
	trigger, stop := h.drift(networkReconciler(h.t, &reconcile.NLBStage{Source: src, Writer: w}), lease)
	return w, stageLoop{lease: lease, trigger: trigger, stop: stop}
}

func (h *ovnCreateHarness) writeFixture() (projected, *fixtureNLBSource, *reconcile.NLBCandidate) {
	p := h.projected(true)
	h.restart()
	h.openVIPs()
	src := &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}
	c, err := src.NLBCandidate(h.t.Context())
	require.NoError(h.t, err)
	require.NotNil(h.t, c)
	return p, src, c
}

const firstBackends = "10.81.1.21:8080,10.81.1.22:9000"

func TestOVNFixtureDriftWrite_ElectedPassWritesThenSkips(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	_, src, c := h.writeFixture()
	lab.seed(c)
	rx := lab.receiver()
	w, a := h.writerLoop(src, rx)

	a.trigger <- struct{}{}
	first := w.await(t, intentDeadline, "the first elected pass")
	require.NoError(t, first.err)
	written := lab.requireWritten(rx.NLBWriter, c, first.grant, firstBackends)
	assert.Equal(t, 1, rx.applied())

	a.trigger <- struct{}{}
	again := w.await(t, nextPassDeadline, "the converged pass")
	require.NoError(t, again.err)
	assert.Greater(t, again.grant.Token.Generation, first.grant.Token.Generation, "a new acquisition")
	assert.Equal(t, 1, rx.applied(), "the converged pass submits nothing")
	assert.Equal(t, written, lab.state(rx.NLBWriter), "the converged pass leaves the receiver fence")
	a.stop()
}

// A is held after its final check and before submission. B, the same holder
// on another handle, commits the effect at the same owner revision under a
// newer grant. The receiver refuses A, B's state stays, and A's pass is
// incomplete, so its loop retries and finds the effect already present.
func TestOVNFixtureDriftWrite_TakeoverAfterTheFinalCheckIsRefused(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	_, src, c := h.writeFixture()
	lab.seed(c)
	empty := lab.state(lab.connect())
	require.Len(t, empty.Routers, 1)
	require.Empty(t, empty.Routers[0].LoadBalancer, "the attachment starts empty")
	require.Empty(t, empty.LBs)
	require.True(t, empty.Graph.Empty(), "the topology starts absent")

	rxA := lab.receiver()
	rxA.holdApply = true
	wA, a := h.writerLoop(src, rxA)
	a.trigger <- struct{}{}
	awaitClosed(t, rxA.reached, "A's submission")

	rxB := lab.receiver()
	wB, b := h.writerLoop(src, rxB)
	b.trigger <- struct{}{}
	resB := wB.await(t, intentDeadline, "B's pass")
	require.NoError(t, resB.err)
	b.stop()
	committed := lab.requireWritten(rxB.NLBWriter, c, resB.grant, firstBackends)
	assert.Equal(t, 1, rxB.applied())

	close(rxA.resume)
	resA := wA.await(t, intentDeadline, "A's held pass")
	require.ErrorIs(t, resA.err, ovn.ErrNLBStaleAuthority)
	require.NotErrorIs(t, resA.err, ovn.ErrNLBEffectDrift)
	assert.Equal(t, resA.grant.Token.Holder, resB.grant.Token.Holder, "one holder")
	assert.Greater(t, resB.grant.Token.Generation, resA.grant.Token.Generation, "B holds the newer grant")
	assert.Equal(t, committed, lab.state(rxA.NLBWriter), "the refused write changed nothing")

	retry := wA.await(t, nextPassDeadline, "A's retry after the incomplete pass")
	require.NoError(t, retry.err)
	assert.Equal(t, 1, rxA.applied(), "the retry finds the effect present and submits nothing")
	assert.Equal(t, committed, lab.state(rxA.NLBWriter))
	a.stop()
}

// A is held before its witness read while an API edit seals revision 4 and
// B writes it. A resumes with revision 3 and cannot prepare a write from B's
// newer witness.
func TestOVNFixtureDriftWrite_HeldBeforeTheWitnessCannotWriteOlderContent(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, c := h.writeFixture()
	lab.seed(c)

	rxA := lab.receiver()
	rxA.holdRead, rxA.later = true, true
	wA, a := h.writerLoop(src, rxA)
	a.trigger <- struct{}{}
	awaitClosed(t, rxA.reached, "A's witness read")

	require.NoError(t, h.register(p.tgArn, tuple(h.running(3), 0)))
	newer, err := src.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.Equal(t, c.OwnerRevision+1, newer.OwnerRevision)
	rxB := lab.receiver()
	wB, b := h.writerLoop(src, rxB)
	b.trigger <- struct{}{}
	resB := wB.await(t, intentDeadline, "B's pass")
	require.NoError(t, resB.err)
	b.stop()
	committed := lab.requireWritten(rxB.NLBWriter, newer, resB.grant, firstBackends+",10.81.1.23:8080")

	close(rxA.resume)
	resA := wA.await(t, intentDeadline, "A's held pass")
	require.ErrorIs(t, resA.err, reconcile.ErrNLBOlder)
	assert.Zero(t, rxA.applied(), "A prepared no write")
	assert.Equal(t, committed, lab.state(rxB.NLBWriter))
	a.stop()
}

// The same hold with no owner edit: B writes the same revision under a newer
// grant, and the effect drifts afterwards. A cannot use B's witness to write
// under its older grant.
func TestOVNFixtureDriftWrite_HeldBeforeTheWitnessCannotWriteUnderAnOlderGrant(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	_, src, c := h.writeFixture()
	lab.seed(c)

	rxA := lab.receiver()
	rxA.holdRead, rxA.later = true, true
	wA, a := h.writerLoop(src, rxA)
	a.trigger <- struct{}{}
	awaitClosed(t, rxA.reached, "A's witness read")

	rxB := lab.receiver()
	wB, b := h.writerLoop(src, rxB)
	b.trigger <- struct{}{}
	resB := wB.await(t, intentDeadline, "B's pass")
	require.NoError(t, resB.err)
	b.stop()
	committed := lab.requireWritten(rxB.NLBWriter, c, resB.grant, firstBackends)
	lab.driftLB(committed.LBs[0].UUID)
	drifted := lab.state(rxB.NLBWriter)

	close(rxA.resume)
	resA := wA.await(t, intentDeadline, "A's held pass")
	require.ErrorIs(t, resA.err, reconcile.ErrNLBOlder)
	assert.Greater(t, resB.grant.Token.Generation, resA.grant.Token.Generation)
	assert.Zero(t, rxA.applied(), "A prepared no write")
	assert.Equal(t, drifted, lab.state(rxB.NLBWriter))
	a.stop()
}

// A held before submitting an update finds the load balancer changed by
// another writer. The receiver reports effect drift, the pass is incomplete,
// and the retry under a fresh grant restores the effect.
func TestOVNFixtureDriftWrite_EffectDriftIsIncompleteAndRepaired(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	_, src, c := h.writeFixture()
	lab.seed(c)
	plain := lab.receiver()
	w0, first := h.writerLoop(src, plain)
	first.trigger <- struct{}{}
	res0 := w0.await(t, intentDeadline, "the first write")
	require.NoError(t, res0.err)
	first.stop()
	written := lab.requireWritten(plain.NLBWriter, c, res0.grant, firstBackends)
	lab.driftLB(written.LBs[0].UUID)

	rxA := lab.receiver()
	rxA.holdApply = true
	wA, a := h.writerLoop(src, rxA)
	a.trigger <- struct{}{}
	awaitClosed(t, rxA.reached, "A's update")
	lb := &ovn.NLBLoadBalancer{UUID: written.LBs[0].UUID, Vips: map[string]string{"10.81.1.251:80": "10.81.1.98:80"}}
	ops, err := lab.raw.Where(lb).Update(lb, &lb.Vips)
	require.NoError(t, err)
	lab.must(ops...)
	before := lab.state(rxA.NLBWriter)

	close(rxA.resume)
	resA := wA.await(t, intentDeadline, "A's held update")
	require.ErrorIs(t, resA.err, ovn.ErrNLBEffectDrift)
	require.NotErrorIs(t, resA.err, ovn.ErrNLBStaleAuthority)
	assert.Equal(t, before, lab.state(rxA.NLBWriter), "the refused update changed nothing")

	retry := wA.await(t, nextPassDeadline, "A's retry after the incomplete pass")
	require.NoError(t, retry.err)
	assert.Equal(t, 2, rxA.applied())
	repaired := lab.requireWritten(rxA.NLBWriter, c, retry.grant, firstBackends)
	assert.Equal(t, written.LBs[0].UUID, repaired.LBs[0].UUID, "the same load balancer row")
	a.stop()
}

// Deregistering every target seals an empty set. The next pass empties the
// VIPs of the same load balancer, keeps the attachment and allocation,
// advances the stamp, and a further pass finds the empty effect present.
func TestOVNFixtureDriftWrite_DeregisterLastTargetEmptiesTheSameLB(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, c := h.writeFixture()
	lab.seed(c)
	rx := lab.receiver()
	w, a := h.writerLoop(src, rx)
	a.trigger <- struct{}{}
	first := w.await(t, intentDeadline, "the first write")
	require.NoError(t, first.err)
	written := lab.requireWritten(rx.NLBWriter, c, first.grant, firstBackends)

	require.NoError(t, h.deregister(p.tgArn, tuple(targetID(1), 8080), tuple(targetID(2), 9000)))
	empty, err := src.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.NotNil(t, empty)
	require.Equal(t, c.OwnerRevision+1, empty.OwnerRevision)
	require.Empty(t, empty.Targets)

	a.trigger <- struct{}{}
	second := w.await(t, nextPassDeadline, "the pass after the last deregistration")
	require.NoError(t, second.err)
	assert.Equal(t, 2, rx.applied())
	emptied := lab.requireWritten(rx.NLBWriter, empty, second.grant, "")
	assert.Equal(t, written.Routers[0].UUID, emptied.Routers[0].UUID, "the same service router")
	assert.Equal(t, written.LBs[0].UUID, emptied.LBs[0].UUID, "the same load balancer row")
	stamp := maps.Clone(written.Routers[0].ExternalIDs)
	stamp["spinifex:nlb_owner_revision"] = uintString(empty.OwnerRevision)
	stamp["spinifex:nlb_grant_holder"] = second.grant.Token.Holder
	stamp["spinifex:nlb_grant_generation"] = uintString(second.grant.Token.Generation)
	assert.Equal(t, stamp, emptied.Routers[0].ExternalIDs, "only the revision and the grant advance")
	assert.Equal(t, map[string]string{"spinifex:nlb_scope": lab.scope, "spinifex:nlb_digest": empty.Digest}, emptied.LBs[0].ExternalIDs)
	require.NotNil(t, emptied.LBs[0].Protocol)
	assert.Equal(t, "tcp", *emptied.LBs[0].Protocol)
	assert.Equal(t, written.Control, emptied.Control)
	assert.Equal(t, written.CtrlLBs, emptied.CtrlLBs)

	a.trigger <- struct{}{}
	third := w.await(t, nextPassDeadline, "the converged pass")
	require.NoError(t, third.err)
	assert.Equal(t, 2, rx.applied(), "the empty effect is present, so nothing is submitted")
	assert.Equal(t, emptied, lab.state(rx.NLBWriter))
	a.stop()
}
