package ovn_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
)

const labAllocKey = "spinifex:nlb_allocation"

// retLab is a VPC with a mapped subnet, a target subnet with one ENI port in
// a security group, an unrelated second VPC router, and the mappings on it.
type retLab struct {
	*nlbLab

	tenant, tenant2, otherRoute, rport, port, sw string
	targetSw, eni, group, returnPort, sgACL      string
}

// retMapping is one mapping's service router and ownership scope.
type retMapping struct {
	name, router, scope string
	octet               int
}

func (l *retLab) tags(m retMapping) map[string]string {
	return map[string]string{labScopeKey: m.scope, labAllocKey: "alloc-1"}
}

func (l *retLab) stampOf(m retMapping, gen, rev int, state string) map[string]string {
	s := l.stamp(gen, rev, state)
	s[labScopeKey] = m.scope
	return s
}

// newRetLab seeds the shared rows. Every row carries the case prefix in its
// name or external IDs, so state reads exactly this case.
func newRetLab(t *testing.T, name string) *retLab {
	l := newNLBLab(t, name)
	lab := map[string]string{"lab": l.prefix}
	p := l.prefix
	res := l.must(l.ops(
		create(t, l.raw, &nbdb.LogicalRouterStaticRoute{UUID: "other_route", IPPrefix: "192.0.2.0/24", Nexthop: "10.4.1.254", ExternalIDs: lab}),
		create(t, l.raw, &nbdb.LogicalRouterPort{UUID: "rport", Name: p + "rtr-m", MAC: "0a:00:00:00:51:01", Networks: []string{"10.4.1.1/24"}, ExternalIDs: lab}),
		create(t, l.raw, &nbdb.LogicalRouterPort{UUID: "rport_t", Name: "rtr-" + p + "t", MAC: "0a:00:00:00:52:01", Networks: []string{"10.4.2.1/24"}, ExternalIDs: lab}),
		create(t, l.raw, &ovn.NLBRouter{UUID: "tenant", Name: p + "vpc", Ports: []string{"rport", "rport_t"}, StaticRoutes: []string{"other_route"}, ExternalIDs: lab}),
		create(t, l.raw, &nbdb.LogicalSwitchPort{UUID: "port", Name: p + "rtr-port-m", Type: "router", Addresses: []string{"router"},
			Options: map[string]string{"router-port": p + "rtr-m", ovn.NLBProxyOption: "10.4.1.7"}, ExternalIDs: lab}),
		create(t, l.raw, &ovn.NLBSwitch{UUID: "sw", Name: p + "subnet-m", Ports: []string{"port"}, ExternalIDs: lab}),
		create(t, l.raw, &nbdb.LogicalSwitchPort{UUID: "eni", Name: p + "eni-1", Addresses: []string{"0a:00:00:00:53:01 10.4.2.10"}, ExternalIDs: lab}),
		create(t, l.raw, &ovn.NLBSwitch{UUID: "target", Name: p + "subnet-t", Ports: []string{"eni"}, ExternalIDs: lab}),
		create(t, l.raw, &ovn.NLBACL{UUID: "sg_acl", Direction: "to-lport", Priority: 1001, Match: "outport == @" + p + "sg && ip4", Action: "allow-related", ExternalIDs: lab}),
		create(t, l.raw, &nbdb.PortGroup{UUID: "group", Name: p + "sg", Ports: []string{"eni"}, ACLs: []string{"sg_acl"}, ExternalIDs: lab}),
		create(t, l.raw, &nbdb.LogicalRouterStaticRoute{UUID: "route2", IPPrefix: "192.0.2.0/24", Nexthop: "10.5.1.254", ExternalIDs: lab}),
		create(t, l.raw, &ovn.NLBRouter{UUID: "tenant2", Name: p + "vpc2", StaticRoutes: []string{"route2"}, ExternalIDs: lab}),
	))
	id := func(i int) string { return res[i].UUID.GoUUID }
	return &retLab{nlbLab: l, otherRoute: id(0), rport: id(1), returnPort: id(2), tenant: id(3), port: id(4), sw: id(5),
		eni: id(6), targetSw: id(7), sgACL: id(8), group: id(9), tenant2: id(11)}
}

// primary is the mapping on the lab's seeded service router.
func (l *retLab) primary() retMapping {
	return retMapping{name: l.prefix + "svc", router: l.router, scope: l.scope, octet: 1}
}

// sibling seeds a second service router for a mapping on the same VPC.
func (l *retLab) sibling() retMapping {
	m := retMapping{name: l.prefix + "svc2", scope: l.prefix + "mapping2", octet: 2}
	res := l.must(create(l.t, l.raw, &ovn.NLBRouter{UUID: "svc2", Name: m.name, ExternalIDs: l.stampOf(m, 1, 1, "")}))
	m.router = res[0].UUID.GoUUID
	return m
}

func (l *retLab) readSwitch(name string) ovn.NLBSwitch {
	sws, err := l.w.ReadSwitches(l.ctx, name)
	return readOne(l.t, sws, err)
}

func (l *retLab) readTenant() ovn.NLBRouter {
	r, err := l.w.ReadRouter(l.ctx, l.tenant)
	require.NoError(l.t, err)
	return *r
}

func (l *retLab) closure() *ovn.NLBVIPClosure {
	ports, err := l.w.ReadSwitchPorts(l.ctx, l.prefix+"rtr-port-m")
	port := readOne(l.t, ports, err)
	rports, err := l.w.ReadRouterPorts(l.ctx, l.prefix+"rtr-m")
	return &ovn.NLBVIPClosure{Prefix: labVIPPrefix, MappedSwitch: l.readSwitch(l.prefix + "subnet-m"), MappedPort: port,
		MappedRouterPort: readOne(l.t, rports, err)}
}

func (l *retLab) owned(m retMapping) []ovn.NLBLoadBalancer {
	lbs, err := l.w.ReadLoadBalancers(l.ctx, labScopeKey, m.scope)
	require.NoError(l.t, err)
	return lbs
}

func (l *retLab) svcRouter(m retMapping) ovn.NLBRouter {
	r, err := l.w.ReadRouter(l.ctx, m.router)
	require.NoError(l.t, err)
	require.NotNil(l.t, r)
	return *r
}

// topology is the closed topology of m in the shapes the daemon compiles.
func (l *retLab) topology(m retMapping) ovn.NLBTopology {
	tags := l.tags(m)
	rp := func(name, network string, gw bool) ovn.NLBRouterPort {
		p := ovn.NLBRouterPort{Port: nbdb.LogicalRouterPort{Name: name, MAC: fmt.Sprintf("0a:00:00:%02x:00:%02x", m.octet, len(name)),
			Networks: []string{network}, ExternalIDs: maps.Clone(tags)}}
		if gw {
			p.Gateway = &nbdb.GatewayChassis{Name: name + "-ch1", ChassisName: "ch1", Priority: 20, ExternalIDs: maps.Clone(tags)}
		}
		return p
	}
	sp := func(rp string) nbdb.LogicalSwitchPort {
		return nbdb.LogicalSwitchPort{Name: "lsp-" + rp, Type: "router", Addresses: []string{"router"},
			Options: map[string]string{"router-port": rp}, ExternalIDs: maps.Clone(tags)}
	}
	return ovn.NLBTopology{
		Transit:      ovn.NLBSwitch{Name: m.name + "-transit", ExternalIDs: maps.Clone(tags)},
		TransitPorts: []nbdb.LogicalSwitchPort{sp(m.name + "-ten"), sp(m.name + "-svc")},
		TenantPort:   rp(m.name+"-ten", fmt.Sprintf("169.254.%d.1/30", m.octet), true),
		ServicePorts: []ovn.NLBRouterPort{rp(m.name+"-svc", fmt.Sprintf("169.254.%d.2/30", m.octet), true),
			rp(m.name+"-tgt", fmt.Sprintf("10.4.2.%d/24", 250-m.octet), false)},
		TargetPort: sp(m.name + "-tgt"),
		Routes: []nbdb.LogicalRouterStaticRoute{{IPPrefix: "10.4.1.0/24", Nexthop: fmt.Sprintf("169.254.%d.1", m.octet),
			ExternalIDs: maps.Clone(tags)}},
	}
}

// policy is the policy of m in the shapes the daemon compiles.
func (l *retLab) policy(m retMapping) ovn.NLBPolicy {
	tags := l.tags(m)
	ten := fmt.Sprintf("inport == %q && ip4.dst == 10.4.1.100", "lsp-"+m.name+"-ten")
	return ovn.NLBPolicy{
		TransitACLs: []ovn.NLBACL{
			{Direction: "from-lport", Priority: 1000, Match: ten, Action: "drop", Options: map[string]string{}, ExternalIDs: maps.Clone(tags)},
			{Direction: "from-lport", Priority: 1100, Match: ten + " && ip4.src == 10.4.1.0/24 && tcp && tcp.dst == 80", Action: "allow",
				Options: map[string]string{}, ExternalIDs: maps.Clone(tags)},
		},
		TargetACL: ovn.NLBACL{Direction: "to-lport", Priority: 1000, Action: "allow-related", Label: m.octet, Options: map[string]string{},
			ExternalIDs: maps.Clone(tags),
			Match:       fmt.Sprintf("outport == @%ssg && inport == %q && ip4.dst == 10.4.2.10 && tcp && tcp.dst == 8080", l.prefix, "lsp-"+m.name+"-tgt")},
		Mark: ovn.NLBQoS{Direction: "from-lport", Priority: 100, Action: map[string]int{"mark": m.octet}, Bandwidth: map[string]int{},
			ExternalIDs: maps.Clone(tags),
			Match:       fmt.Sprintf("inport == %q && ct.est && ct.rpl && ct_label.label == %d", l.prefix+"eni-1", m.octet)},
		Return: nbdb.LogicalRouterPolicy{Priority: 100, Action: "reroute", Nexthops: []string{fmt.Sprintf("169.254.%d.2", m.octet)},
			ExternalIDs: maps.Clone(tags), Match: fmt.Sprintf("inport == %q && pkt.mark == %d", "rtr-"+l.prefix+"t", m.octet)},
	}
}

// realize writes m through the receiver: the load balancer, then the closed
// topology, then the policy when policed, then the unpublish stamp. withLB
// false leaves a seed that is only stamped unpublished.
func (l *retLab) realize(m retMapping, withLB, withTopology, policed bool) {
	t := l.t
	effect := ovn.NLBLoadBalancer{Name: m.name + "-lb", Vips: map[string]string{labVIP: "10.4.2.10:8080"}, Protocol: tcp(),
		ExternalIDs: map[string]string{labScopeKey: m.scope, labDigestKey: "digest-1"}}
	cur := func() *ovn.NLBLoadBalancer {
		lbs := l.owned(m)
		require.Len(t, lbs, 1)
		return &lbs[0]
	}
	if withLB && !withTopology {
		_, err := l.w.Apply(l.ctx, ovn.NLBWrite{Router: l.svcRouter(m), Stamp: l.stampOf(m, 2, 1, ""), Effect: effect})
		require.NoError(t, err)
	}
	if withTopology {
		topo := l.topology(m)
		ten, tsw := l.readTenant(), l.readSwitch(l.prefix+"subnet-t")
		_, err := l.w.Apply(l.ctx, ovn.NLBWrite{Router: l.svcRouter(m), Stamp: l.stampOf(m, 2, 1, ""), Effect: effect,
			Topology: &topo, TenantRouter: &ten, TargetSwitch: &tsw, Closed: l.closure()})
		require.NoError(t, err)
	}
	if policed {
		pol := l.policy(m)
		ten, tsw := l.readTenant(), l.readSwitch(l.prefix+"subnet-t")
		groups, err := l.w.ReadPortGroups(l.ctx, l.prefix+"sg")
		group := readOne(t, groups, err)
		enis, err := l.w.ReadSwitchPorts(l.ctx, l.prefix+"eni-1")
		eni := readOne(t, enis, err)
		rets, err := l.w.ReadRouterPorts(l.ctx, "rtr-"+l.prefix+"t")
		ret := readOne(t, rets, err)
		transit := l.readSwitch(m.name + "-transit")
		_, err = l.w.Apply(l.ctx, ovn.NLBWrite{Router: l.svcRouter(m), Stamp: l.stampOf(m, 3, 1, ""), Current: cur(), Effect: effect,
			Policy: &pol, TenantRouter: &ten, TargetSwitch: &tsw, TargetGroup: &group, TargetPort: &eni, ReturnPort: &ret,
			Transit: &transit, Closed: l.closure()})
		require.NoError(t, err)
	}
	c := l.closure()
	u := ovn.NLBUnpublish{Router: l.svcRouter(m), Stamp: l.stampOf(m, 4, 2, "unpublished"), Prefix: labVIPPrefix,
		TenantRouter: l.readTenant(), MappedSwitch: c.MappedSwitch, MappedPort: c.MappedPort, MappedRouterPort: c.MappedRouterPort}
	if withLB {
		u.Current = cur()
	}
	require.NoError(t, l.w.Unpublish(l.ctx, u))
}

// prepare reads every row the retirement of m compares, and stamps it
// withdrawn at gen.
func (l *retLab) prepare(m retMapping, gen int) ovn.NLBRetire {
	t := l.t
	c := l.closure()
	r := ovn.NLBRetire{Router: l.svcRouter(m), Stamp: l.stampOf(m, gen, 2, "withdrawn"), Prefix: labVIPPrefix,
		LBTags: map[string]string{labScopeKey: m.scope}, Tags: l.tags(m), TenantRouter: l.readTenant(),
		MappedSwitch: c.MappedSwitch, MappedPort: c.MappedPort, MappedRouterPort: c.MappedRouterPort}
	if lbs := l.owned(m); len(lbs) == 1 {
		r.Current = &lbs[0]
	}
	g, err := l.w.ReadGraph(l.ctx, labScopeKey, m.scope)
	require.NoError(t, err)
	if g.Empty() {
		return r
	}
	require.Len(t, g.Switches, 1)
	gr := &ovn.NLBRetireGraph{Transit: g.Switches[0], TargetSwitchName: l.prefix + "subnet-t", TargetPort: nbdb.LogicalSwitchPort{Name: "lsp-" + m.name + "-tgt"}}
	gws := map[string]*nbdb.GatewayChassis{}
	for i := range g.Gateways {
		gws[g.Gateways[i].UUID] = &g.Gateways[i]
	}
	for _, p := range g.RouterPorts {
		rp := ovn.NLBRouterPort{Port: p}
		if len(p.GatewayChassis) == 1 {
			rp.Gateway = gws[p.GatewayChassis[0]]
		}
		if slices.Contains(r.TenantRouter.Ports, p.UUID) {
			gr.TenantPort = rp
		} else {
			gr.ServicePorts = append(gr.ServicePorts, rp)
		}
	}
	for _, p := range g.SwitchPorts {
		if slices.Contains(gr.Transit.Ports, p.UUID) {
			gr.TransitPorts = append(gr.TransitPorts, p)
		} else {
			gr.TargetPort = p
		}
	}
	gr.Routes = g.StaticRoutes
	if sws, err := l.w.ReadSwitches(l.ctx, gr.TargetSwitchName); err == nil && len(sws) == 1 {
		gr.TargetSwitch = &sws[0]
	}
	if g.PolicyEmpty() {
		r.Graph = gr
		return r
	}
	gr.TargetGroupName = l.prefix + "sg"
	for i, a := range g.ACLs {
		if slices.Contains(gr.Transit.ACLs, a.UUID) {
			gr.TransitACLs = append(gr.TransitACLs, a)
		} else {
			gr.TargetACL = &g.ACLs[i]
		}
	}
	if len(g.QoS) == 1 {
		gr.Mark = &g.QoS[0]
	}
	require.Len(t, g.Policies, 1)
	gr.Return = &g.Policies[0]
	if groups, err := l.w.ReadPortGroups(l.ctx, gr.TargetGroupName); err == nil && len(groups) == 1 && gr.TargetACL != nil {
		gr.TargetGroup = &groups[0]
	}
	r.Graph = gr
	return r
}

var retTables = []string{"Logical_Router", "Logical_Router_Port", "Logical_Router_Static_Route", "Logical_Router_Policy",
	"Logical_Switch", "Logical_Switch_Port", "Port_Group", "ACL", "QoS", "Load_Balancer", "Load_Balancer_Group", "NAT", "Gateway_Chassis"}

// state reads every column of every row of this case, including _version,
// and any probe row a retirement left behind.
func (l *retLab) state() labRows {
	out := labRows{}
	for _, table := range retTables {
		out[table] = map[string]ovsdb.Row{}
		res := l.must([]ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: table, Where: []ovsdb.Condition{}}})
		for _, row := range res[0].Rows {
			name, _ := row["name"].(string)
			ids, _ := row["external_ids"].(ovsdb.OvsMap)
			mine := strings.HasPrefix(name, l.prefix) || strings.HasPrefix(name, "rtr-"+l.prefix) ||
				strings.HasPrefix(name, "lsp-"+l.prefix) || strings.HasPrefix(name, "nlb-retire-probe-")
			for _, v := range ids.GoMap {
				mine = mine || strings.HasPrefix(fmt.Sprint(v), l.prefix)
			}
			if mine {
				out[table][row["_uuid"].(ovsdb.UUID).GoUUID] = normRow(row)
			}
		}
	}
	return out
}

func (l *retLab) retire(r ovn.NLBRetire) error {
	err := l.w.Retire(l.ctx, r)
	l.t.Logf("retire gen=%s: %v", r.Stamp["spinifex:nlb_grant_generation"], err)
	return err
}

// refused sends r and requires want, named, and every row of the case unchanged.
func (l *retLab) refused(r ovn.NLBRetire, want error, named string) {
	before := l.state()
	err := l.retire(r)
	require.ErrorIs(l.t, err, want)
	if named != "" {
		require.Equal(l.t, want.Error()+": "+named, err.Error())
	}
	require.Equal(l.t, before, l.state(), "a refused retirement changed the server")
}

func (l *retLab) mutate(row model.Model, ms ...model.Mutation) {
	ops, err := l.raw.Where(row).Mutate(row, ms...)
	require.NoError(l.t, err)
	l.must(ops)
}

func (l *retLab) deleteOp(row model.Model) []ovsdb.Operation {
	ops, err := l.raw.Where(row).Delete()
	require.NoError(l.t, err)
	return ops
}

func insertOne(field any, id string) model.Mutation {
	return model.Mutation{Field: field, Mutator: ovsdb.MutateOperationInsert, Value: []string{id}}
}

// removed lists "<table> <uuid>": "removed" for each owned row of r.
func removed(r ovn.NLBRetire) map[string][]string {
	out := map[string][]string{"Load_Balancer " + r.Current.UUID: {"removed"}}
	add := func(table, id string) { out[table+" "+id] = []string{"removed"} }
	g := r.Graph
	if g == nil {
		return out
	}
	add("Logical_Switch", g.Transit.UUID)
	for _, p := range append([]ovn.NLBRouterPort{g.TenantPort}, g.ServicePorts...) {
		add("Logical_Router_Port", p.Port.UUID)
		if p.Gateway != nil {
			add("Gateway_Chassis", p.Gateway.UUID)
		}
	}
	for _, p := range g.TransitPorts {
		add("Logical_Switch_Port", p.UUID)
	}
	if g.TargetSwitch != nil {
		add("Logical_Switch_Port", g.TargetPort.UUID)
	}
	for _, rt := range g.Routes {
		add("Logical_Router_Static_Route", rt.UUID)
	}
	for _, a := range g.TransitACLs {
		add("ACL", a.UUID)
	}
	if g.TargetGroup != nil {
		add("ACL", g.TargetACL.UUID)
	}
	if g.TargetSwitch != nil && g.Mark != nil {
		add("QoS", g.Mark.UUID)
	}
	if g.Return != nil {
		add("Logical_Router_Policy", g.Return.UUID)
	}
	return out
}

// The retirement removes only the mapping's owned rows, detaches them from
// the tenant router, target switch and group, and stamps the kept router.
// The sibling mapping, the ordinary VPC rows and the closure are unchanged.
func TestNLBRetireLabRemovesOnlyTheScopedGraph(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		withLB, withTopology, policed bool
	}{
		{"policed", true, true, true},
		{"topology only", true, true, false},
		{"load balancer only", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRetLab(t, "ret-scope")
			m, sib := l.primary(), l.sibling()
			l.realize(m, tc.withLB, tc.withTopology, tc.policed)
			l.realize(sib, true, true, true)
			r := l.prepare(m, 5)
			before := l.state()
			require.NoError(t, l.retire(r))

			want := removed(r)
			want["Logical_Router "+m.router] = []string{"_version", "external_ids", "load_balancer"}
			if tc.withTopology {
				want["Logical_Router "+m.router] = []string{"_version", "external_ids", "load_balancer", "ports", "static_routes"}
				want["Logical_Router "+l.tenant] = []string{"_version", "ports"}
				want["Logical_Switch "+l.targetSw] = []string{"_version", "ports"}
			}
			if tc.policed {
				want["Logical_Router "+l.tenant] = []string{"_version", "policies", "ports"}
				want["Logical_Switch "+l.targetSw] = []string{"_version", "ports", "qos_rules"}
				want["Port_Group "+l.group] = []string{"_version", "acls"}
			}
			require.Equal(t, want, changed(before, l.state()))

			svc := l.svcRouter(m)
			require.Equal(t, l.stampOf(m, 5, 2, "withdrawn"), svc.ExternalIDs)
			require.Empty(t, svc.LoadBalancer)
			require.Empty(t, svc.Ports)
			require.Empty(t, svc.StaticRoutes)
			require.Empty(t, l.owned(m), "no scope-tagged load balancer remains")
			g, err := l.w.ReadGraph(l.ctx, labScopeKey, m.scope)
			require.NoError(t, err)
			require.True(t, g.Empty(), "no scope-tagged row remains")
			require.Equal(t, "10.4.1.7", l.closure().MappedPort.Options[ovn.NLBProxyOption], "the closure is kept")
		})
	}
}

// A router that never wrote a load balancer is only stamped.
func TestNLBRetireLabSeedStampOnly(t *testing.T) {
	l := newRetLab(t, "ret-seed")
	m := l.primary()
	l.realize(m, false, false, false)
	r := l.prepare(m, 5)
	require.Nil(t, r.Current)
	require.Nil(t, r.Graph)
	before := l.state()
	require.NoError(t, l.retire(r))
	require.Equal(t, map[string][]string{"Logical_Router " + m.router: {"_version", "external_ids"}}, changed(before, l.state()))
}

// Each case changes the server after the retirement is prepared. The whole
// transaction is refused and no row changes.
func TestNLBRetireLabRefusesDrift(t *testing.T) {
	cases := []struct {
		name  string
		want  error
		named string
		edit  func(l *retLab, r ovn.NLBRetire)
	}{
		{"witness restamped", ovn.ErrNLBStaleAuthority, "", func(l *retLab, r ovn.NLBRetire) {
			row := &ovn.NLBRouter{UUID: r.Router.UUID, ExternalIDs: l.stampOf(l.primary(), 9, 2, "unpublished")}
			ops, err := l.raw.Where(row).Update(row, &row.ExternalIDs)
			require.NoError(l.t, err)
			l.must(ops)
		}},
		{"load balancer edited", ovn.ErrNLBEffectDrift, "", func(l *retLab, r ovn.NLBRetire) {
			lb := &ovn.NLBLoadBalancer{UUID: r.Current.UUID, Vips: map[string]string{labVIP: "10.4.2.11:8080"}}
			ops, err := l.raw.Where(lb).Update(lb, &lb.Vips)
			require.NoError(l.t, err)
			l.must(ops)
		}},
		{"foreign port on the transit switch", ovn.ErrNLBParentChanged, "transit switch", func(l *retLab, r ovn.NLBRetire) {
			ts := &ovn.NLBSwitch{UUID: r.Graph.Transit.UUID}
			ops := l.ops(create(l.t, l.raw, &nbdb.LogicalSwitchPort{UUID: "foreign", Name: l.prefix + "foreign"}))
			m, err := l.raw.Where(ts).Mutate(ts, insertOne(&ts.Ports, "foreign"))
			require.NoError(l.t, err)
			l.must(append(ops, m...))
		}},
		{"second holder of the return policy", ovn.ErrNLBParentChanged, "owned policy holder", func(l *retLab, r ovn.NLBRetire) {
			rt := &ovn.NLBRouter{UUID: l.tenant2}
			l.mutate(rt, insertOne(&rt.Policies, r.Graph.Return.UUID))
		}},
		{"second holder of the target ACL on a switch", ovn.ErrNLBParentChanged, "switch referrer", func(l *retLab, r ovn.NLBRetire) {
			sw := &ovn.NLBSwitch{UUID: l.sw}
			l.mutate(sw, insertOne(&sw.ACLs, r.Graph.TargetACL.UUID))
		}},
		{"transit ACL also on a port group", ovn.ErrNLBParentChanged, "port group referrer", func(l *retLab, r ovn.NLBRetire) {
			pg := &nbdb.PortGroup{UUID: l.group}
			l.mutate(pg, insertOne(&pg.ACLs, r.Graph.TransitACLs[0].UUID))
		}},
		{"owned port joins a port group", ovn.ErrNLBParentChanged, "port group referrer", func(l *retLab, r ovn.NLBRetire) {
			pg := &nbdb.PortGroup{UUID: l.group}
			l.mutate(pg, insertOne(&pg.Ports, r.Graph.TargetPort.UUID))
		}},
		{"load balancer on a foreign switch", ovn.ErrNLBParentChanged, "switch referrer", func(l *retLab, r ovn.NLBRetire) {
			sw := &ovn.NLBSwitch{UUID: l.sw}
			l.mutate(sw, insertOne(&sw.LoadBalancer, r.Current.UUID))
		}},
		{"load balancer on a foreign router", ovn.ErrNLBParentChanged, "load balancer holder", func(l *retLab, r ovn.NLBRetire) {
			rt := &ovn.NLBRouter{UUID: l.tenant2}
			l.mutate(rt, insertOne(&rt.LoadBalancer, r.Current.UUID))
		}},
		{"load balancer group on the service router", ovn.ErrNLBStaleAuthority, "", func(l *retLab, r ovn.NLBRetire) {
			ops := create(l.t, l.raw, &ovn.NLBLoadBalancerGroup{UUID: "lbg", Name: l.prefix + "lbg"})
			svc := &ovn.NLBRouter{UUID: r.Router.UUID}
			m, err := l.raw.Where(svc).Mutate(svc, insertOne(&svc.LoadBalancerGroup, "lbg"))
			require.NoError(l.t, err)
			l.must(append(ops, m...))
		}},
		{"load balancer in a group", ovn.ErrNLBParentChanged, "load balancer group referrer", func(l *retLab, r ovn.NLBRetire) {
			l.must(create(l.t, l.raw, &ovn.NLBLoadBalancerGroup{Name: l.prefix + "lbg", LoadBalancer: []string{r.Current.UUID}}))
		}},
		{"NAT on the tenant transit port", ovn.ErrNLBParentChanged, "owned router port holder", func(l *retLab, r ovn.NLBRetire) {
			l.must([]ovsdb.Operation{
				{Op: ovsdb.OperationInsert, Table: "NAT", UUIDName: "nat", Row: ovsdb.Row{"type": "snat", "external_ip": "198.51.100.1",
					"logical_ip": "10.4.1.0/24", "gateway_port": ovsdb.UUID{GoUUID: r.Graph.TenantPort.Port.UUID},
					"external_ids": ovsdb.OvsMap{GoMap: map[any]any{"lab": l.prefix}}}},
				{Op: ovsdb.OperationMutate, Table: "Logical_Router",
					Where:     []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: l.tenant2}}},
					Mutations: []ovsdb.Mutation{{Column: "nat", Mutator: ovsdb.MutateOperationInsert, Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: "nat"}}}}}},
			})
		}},
		{"VIP route added again", ovn.ErrNLBParentChanged, "tenant router", func(l *retLab, _ ovn.NLBRetire) {
			ten := &ovn.NLBRouter{UUID: l.tenant}
			ops := l.ops(create(l.t, l.raw, &nbdb.LogicalRouterStaticRoute{UUID: "vip", IPPrefix: labVIPPrefix, Nexthop: "169.254.1.2",
				ExternalIDs: map[string]string{"lab": l.prefix}}))
			m, err := l.raw.Where(ten).Mutate(ten, insertOne(&ten.StaticRoutes, "vip"))
			require.NoError(l.t, err)
			l.must(append(ops, m...))
		}},
		{"tenant route edited in place to the VIP", ovn.ErrNLBParentChanged, "tenant route", func(l *retLab, _ ovn.NLBRetire) {
			rt := &nbdb.LogicalRouterStaticRoute{UUID: l.otherRoute, IPPrefix: labVIPPrefix}
			ops, err := l.raw.Where(rt).Update(rt, &rt.IPPrefix)
			require.NoError(l.t, err)
			l.must(ops)
		}},
		{"responder added again", ovn.ErrNLBParentChanged, "mapped switch port", func(l *retLab, _ ovn.NLBRetire) {
			lsp := &nbdb.LogicalSwitchPort{UUID: l.port}
			l.mutate(lsp, model.Mutation{Field: &lsp.Options, Mutator: ovsdb.MutateOperationDelete, Value: map[string]string{ovn.NLBProxyOption: "10.4.1.7"}},
				model.Mutation{Field: &lsp.Options, Mutator: ovsdb.MutateOperationInsert, Value: map[string]string{ovn.NLBProxyOption: "10.4.1.7 10.4.1.100"}})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newRetLab(t, "ret-drift")
			m := l.primary()
			l.realize(m, true, true, true)
			l.realize(l.sibling(), true, true, true)
			r := l.prepare(m, 5)
			tc.edit(l, r)
			l.refused(r, tc.want, tc.named)
		})
	}
}

// Changes to members that the mapping does not own leave the retirement free
// to commit, and survive it.
func TestNLBRetireLabUnrelatedMembershipChurn(t *testing.T) {
	l := newRetLab(t, "ret-churn")
	m := l.primary()
	l.realize(m, true, true, true)
	r := l.prepare(m, 5)
	lab := map[string]string{"lab": l.prefix}

	sw, tsw, pg := &ovn.NLBSwitch{UUID: l.sw}, &ovn.NLBSwitch{UUID: l.targetSw}, &nbdb.PortGroup{UUID: l.group}
	ten := &ovn.NLBRouter{UUID: l.tenant}
	ops := l.ops(
		create(t, l.raw, &nbdb.LogicalSwitchPort{UUID: "eni_m", Name: l.prefix + "eni-m", ExternalIDs: lab}),
		create(t, l.raw, &nbdb.LogicalSwitchPort{UUID: "eni_2", Name: l.prefix + "eni-2", ExternalIDs: lab}),
		create(t, l.raw, &ovn.NLBACL{UUID: "acl_2", Direction: "to-lport", Priority: 1002, Match: "ip4", Action: "allow", ExternalIDs: lab}),
		create(t, l.raw, &ovn.NLBQoS{UUID: "qos_2", Direction: "from-lport", Priority: 50, Match: "ip4", Action: map[string]int{"dscp": 10}, ExternalIDs: lab}),
		create(t, l.raw, &nbdb.LogicalRouterPolicy{UUID: "pol_2", Priority: 50, Match: "ip4", Action: "allow", ExternalIDs: lab}),
		create(t, l.raw, &nbdb.LogicalRouterPort{UUID: "rport_n", Name: l.prefix + "rtr-n", MAC: "0a:00:00:00:54:01", Networks: []string{"10.4.3.1/24"}, ExternalIDs: lab}),
	)
	for _, mm := range []struct {
		row model.Model
		m   []model.Mutation
	}{
		{sw, []model.Mutation{insertOne(&sw.Ports, "eni_m")}},
		{tsw, []model.Mutation{insertOne(&tsw.Ports, "eni_2"), insertOne(&tsw.QoSRules, "qos_2")}},
		{pg, []model.Mutation{insertOne(&pg.Ports, "eni_2"), insertOne(&pg.ACLs, "acl_2")}},
		{ten, []model.Mutation{insertOne(&ten.Policies, "pol_2"), insertOne(&ten.Ports, "rport_n")}},
	} {
		m, err := l.raw.Where(mm.row).Mutate(mm.row, mm.m...)
		require.NoError(t, err)
		ops = append(ops, m...)
	}
	res := l.must(ops)
	require.NoError(t, l.retire(r))
	require.Equal(t, l.stampOf(m, 5, 2, "withdrawn"), l.svcRouter(m).ExternalIDs)
	require.Len(t, l.readTenant().Policies, 1, "the unrelated policy stays")
	require.Contains(t, l.readSwitch(l.prefix+"subnet-m").Ports, res[0].UUID.GoUUID, "the new ENI port stays")
	groups, err := l.w.ReadPortGroups(l.ctx, l.prefix+"sg")
	group := readOne(t, groups, err)
	require.ElementsMatch(t, []string{l.sgACL, res[2].UUID.GoUUID}, group.ACLs)
}

// Two retirements prepared from the same unpublished router: the newer one
// commits, and the older one fails its witness guard and changes nothing.
func TestNLBRetireLabStaleRetirementAborts(t *testing.T) {
	for _, tc := range []struct {
		name          string
		withLB, graph bool
	}{
		{"realized", true, true},
		{"seed", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRetLab(t, "ret-stale")
			m := l.primary()
			l.realize(m, tc.withLB, tc.graph, tc.graph)
			older, newer := l.prepare(m, 5), l.prepare(m, 6)
			require.NoError(t, l.retire(newer))
			l.refused(older, ovn.ErrNLBStaleAuthority, "")
			require.Equal(t, l.stampOf(m, 6, 2, "withdrawn"), l.svcRouter(m).ExternalIDs)
		})
	}
}

// A target switch or group deleted before preparation collected its owned
// children. The retirement removes the rest when they are still absent at
// commit. A returned switch refuses it; a returned group changes nothing.
func TestNLBRetireLabGoneParent(t *testing.T) {
	deleteRow := func(l *retLab, row model.Model) { l.must(l.deleteOp(row)) }
	for _, tc := range []struct {
		name   string
		gone   func(l *retLab)
		check  func(t *testing.T, r ovn.NLBRetire)
		revive func(l *retLab)
		named  string
	}{
		{"target switch", func(l *retLab) { deleteRow(l, &ovn.NLBSwitch{UUID: l.targetSw}) },
			func(t *testing.T, r ovn.NLBRetire) {
				require.Nil(t, r.Graph.TargetSwitch)
				require.Empty(t, r.Graph.TargetPort.UUID)
				require.Nil(t, r.Graph.Mark)
			},
			func(l *retLab) { l.must(create(l.t, l.raw, &ovn.NLBSwitch{Name: l.prefix + "subnet-t"})) }, "target switch"},
		{"target port group", func(l *retLab) { deleteRow(l, &nbdb.PortGroup{UUID: l.group}) },
			func(t *testing.T, r ovn.NLBRetire) {
				require.Nil(t, r.Graph.TargetGroup)
				require.Nil(t, r.Graph.TargetACL)
			},
			func(l *retLab) { l.must(create(l.t, l.raw, &nbdb.PortGroup{Name: l.prefix + "sg"})) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, revived := range []bool{false, true} {
				l := newRetLab(t, "ret-gone")
				m := l.primary()
				l.realize(m, true, true, true)
				tc.gone(l)
				r := l.prepare(m, 5)
				tc.check(t, r)
				if revived {
					tc.revive(l)
				}
				if revived && tc.named != "" {
					l.refused(r, ovn.ErrNLBParentChanged, tc.named)
					continue
				}
				l.retiredExactly(m, r)
			}
		})
	}
}

// retiredExactly commits r and requires that only the owned rows of m and
// their detachments change.
func (l *retLab) retiredExactly(m retMapping, r ovn.NLBRetire) {
	t := l.t
	before := l.state()
	require.NoError(t, l.retire(r))
	want := removed(r)
	want["Logical_Router "+m.router] = []string{"_version", "external_ids", "load_balancer", "ports", "static_routes"}
	want["Logical_Router "+l.tenant] = []string{"_version", "ports"}
	if r.Graph.Return != nil {
		want["Logical_Router "+l.tenant] = []string{"_version", "policies", "ports"}
	}
	if r.Graph.TargetSwitch != nil {
		want["Logical_Switch "+l.targetSw] = []string{"_version", "ports", "qos_rules"}
	}
	if r.Graph.TargetGroup != nil {
		want["Port_Group "+l.group] = []string{"_version", "acls"}
	}
	require.Equal(t, want, changed(before, l.state()))
	g, err := l.w.ReadGraph(l.ctx, labScopeKey, m.scope)
	require.NoError(t, err)
	require.True(t, g.Empty())
}

// A scoped mark or target ACL that survives its gone parent on another holder
// refuses the retirement, even with another allocation, a changed match or
// extra external IDs. The same row in another scope does not.
func TestNLBRetireLabGoneParentSurvivor(t *testing.T) {
	qos := func(l *retLab, tags map[string]string) []ovsdb.Operation {
		sw := &ovn.NLBSwitch{UUID: l.sw}
		ops := create(l.t, l.raw, &ovn.NLBQoS{UUID: "survivor", Priority: 10, Direction: "from-lport",
			Match: "inport == \"" + l.prefix + "moved\" && ip4", Action: map[string]int{"mark": 7}, ExternalIDs: tags})
		m, err := l.raw.Where(sw).Mutate(sw, insertOne(&sw.QoSRules, "survivor"))
		require.NoError(l.t, err)
		return append(ops, m...)
	}
	goneSwitch := func(l *retLab) { l.must(l.deleteOp(&ovn.NLBSwitch{UUID: l.targetSw})) }
	for _, tc := range []struct {
		name, named string
		policed     bool
		gone        func(l *retLab)
		survivor    func(l *retLab, tags map[string]string) []ovsdb.Operation
	}{
		{"target switch", "collected mark", true, goneSwitch, qos},
		{"target switch, no policy", "collected mark", false, goneSwitch, qos},
		{"target port group", "collected target ACL", true,
			func(l *retLab) { l.must(l.deleteOp(&nbdb.PortGroup{UUID: l.group})) },
			func(l *retLab, tags map[string]string) []ovsdb.Operation {
				sw := &ovn.NLBSwitch{UUID: l.sw}
				ops := create(l.t, l.raw, &ovn.NLBACL{UUID: "survivor", Direction: "to-lport", Priority: 1000,
					Match: "outport == @" + l.prefix + "moved && ip4", Action: "allow-related", ExternalIDs: tags})
				m, err := l.raw.Where(sw).Mutate(sw, insertOne(&sw.ACLs, "survivor"))
				require.NoError(l.t, err)
				return append(ops, m...)
			}},
		{"returned target port group", "collected target ACL", true,
			func(l *retLab) { l.must(l.deleteOp(&nbdb.PortGroup{UUID: l.group})) },
			func(l *retLab, tags map[string]string) []ovsdb.Operation {
				return l.ops(create(l.t, l.raw, &ovn.NLBACL{UUID: "survivor", Direction: "to-lport", Priority: 1000,
					Match: "outport == @" + l.prefix + "sg && ip4", Action: "allow-related", ExternalIDs: tags}),
					create(l.t, l.raw, &nbdb.PortGroup{Name: l.prefix + "sg", ACLs: []string{"survivor"}}))
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, owner := range []string{"same mapping", "other allocation", "other scope"} {
				l := newRetLab(t, "ret-surv")
				m := l.primary()
				l.realize(m, true, true, tc.policed)
				tags := l.tags(m)
				switch owner {
				case "other allocation":
					tags[labAllocKey] = "alloc-2"
				case "other scope":
					tags = l.tags(l.sibling())
				}
				tags["lab"], tags["extra"] = l.prefix, "1"
				tc.gone(l)
				r := l.prepare(m, 5)
				l.must(tc.survivor(l, tags))
				if owner != "other scope" {
					l.refused(r, ovn.ErrNLBParentChanged, tc.named)
					continue
				}
				l.retiredExactly(m, r)
			}
		})
	}
}

// An ordinary security group refresh replaces the group's ACL set, which
// deletes the target ACL and keeps the group. The retirement then removes the
// rest of the graph and leaves the group and its new rules as they are.
func TestNLBRetireLabRefreshedTargetGroup(t *testing.T) {
	for _, survivor := range []bool{false, true} {
		l := newRetLab(t, "ret-refresh")
		m := l.primary()
		l.realize(m, true, true, true)
		groups, err := l.w.ReadPortGroups(l.ctx, l.prefix+"sg")
		group := readOne(t, groups, err)
		pg := &nbdb.PortGroup{UUID: l.group}
		ops := create(t, l.raw, &ovn.NLBACL{UUID: "refreshed", Direction: "to-lport", Priority: 1001,
			Match: "outport == @" + l.prefix + "sg && ip4 && tcp", Action: "allow-related", ExternalIDs: map[string]string{"lab": l.prefix}})
		m2, err := l.raw.Where(pg).Mutate(pg, model.Mutation{Field: &pg.ACLs, Mutator: ovsdb.MutateOperationDelete, Value: group.ACLs},
			insertOne(&pg.ACLs, "refreshed"))
		require.NoError(t, err)
		l.must(append(ops, m2...))

		r := l.prepare(m, 5)
		require.Nil(t, r.Graph.TargetACL)
		require.Nil(t, r.Graph.TargetGroup, "a group without the target ACL is not compared")
		if survivor {
			tags := l.tags(m)
			tags["lab"] = l.prefix
			ops := create(t, l.raw, &ovn.NLBACL{UUID: "survivor", Direction: "to-lport", Priority: 1000,
				Match: "outport == @" + l.prefix + "sg && ip4", Action: "allow-related", ExternalIDs: tags})
			m3, err := l.raw.Where(pg).Mutate(pg, insertOne(&pg.ACLs, "survivor"))
			require.NoError(t, err)
			l.must(append(ops, m3...))
			l.refused(r, ovn.ErrNLBParentChanged, "collected target ACL")
			continue
		}
		l.retiredExactly(m, r)
		groups, err = l.w.ReadPortGroups(l.ctx, l.prefix+"sg")
		kept := readOne(t, groups, err)
		require.Len(t, kept.ACLs, 1, "the refreshed rule stays")
	}
}

// A detached load balancer in the mapping's scope that appears after the
// retirement is prepared refuses it, for a seed and for a realized mapping.
// A load balancer in another scope does not.
func TestNLBRetireLabScopedLoadBalancers(t *testing.T) {
	for _, realized := range []bool{false, true} {
		for _, sameScope := range []bool{true, false} {
			t.Run(fmt.Sprintf("realized=%v same scope=%v", realized, sameScope), func(t *testing.T) {
				l := newRetLab(t, "ret-lbs")
				m := l.primary()
				l.realize(m, realized, realized, realized)
				r := l.prepare(m, 5)
				scope := m.scope
				if !sameScope {
					scope = l.prefix + "mapping2"
				}
				res := l.must(create(t, l.raw, &ovn.NLBLoadBalancer{Name: l.prefix + "detached",
					ExternalIDs: map[string]string{labScopeKey: scope, labAllocKey: "alloc-2", "lab": l.prefix}}))
				detached := res[0].UUID.GoUUID
				if sameScope {
					l.refused(r, ovn.ErrNLBParentChanged, "scoped load balancer")
					return
				}
				if realized {
					l.retiredExactly(m, r)
				} else {
					before := l.state()
					require.NoError(t, l.retire(r))
					require.Equal(t, map[string][]string{"Logical_Router " + m.router: {"_version", "external_ids"}}, changed(before, l.state()))
				}
				require.Contains(t, l.state()["Load_Balancer"], detached, "the other scope's load balancer stays")
			})
		}
	}
}
