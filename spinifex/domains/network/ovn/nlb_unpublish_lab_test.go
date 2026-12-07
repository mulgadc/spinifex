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

const labVIPPrefix = "10.4.1.100/32"

// pubLab is one published VIP of the receiver lab: the tenant router with the
// owned VIP route and an unrelated route, the mapped attachment, and a second
// VPC's router with its own route.
type pubLab struct {
	*nlbLab

	tenant, vipRoute, otherRoute, rport, port, sw string
	tenant2, route2                               string
}

// publish seeds the published path. proxy is the mapped port's arp_proxy
// value, or "" for no option. withRoute attaches the owned VIP route, and
// withLB first writes the owned load balancer through the receiver.
func publish(t *testing.T, name, proxy string, withRoute, withLB bool) *pubLab {
	l := newNLBLab(t, name)
	if withLB {
		_, err := l.apply(l.prepare(2, 1, "10.4.1.21:80"))
		require.NoError(t, err)
	}
	lab := map[string]string{"lab": l.prefix}
	opts := map[string]string{"router-port": l.prefix + "rtr-m", "keep": "1"}
	if proxy != "" {
		opts[ovn.NLBProxyOption] = proxy
	}
	routes := []string{"other_route"}
	if withRoute {
		routes = append(routes, "vip_route")
	}
	ops := l.ops(
		create(t, l.raw, &nbdb.LogicalRouterStaticRoute{UUID: "vip_route", IPPrefix: labVIPPrefix, Nexthop: "169.254.0.2",
			ExternalIDs: map[string]string{labScopeKey: l.scope, "spinifex:nlb_role": "vip", "lab": l.prefix}}),
		create(t, l.raw, &nbdb.LogicalRouterStaticRoute{UUID: "other_route", IPPrefix: "192.0.2.0/24", Nexthop: "10.4.1.254", ExternalIDs: lab}),
		create(t, l.raw, &nbdb.LogicalRouterPort{UUID: "rport", Name: l.prefix + "rtr-m", MAC: "0a:00:00:00:51:01",
			Networks: []string{"10.4.1.1/24"}, ExternalIDs: lab}),
		create(t, l.raw, &ovn.NLBRouter{UUID: "tenant", Name: l.prefix + "vpc", Ports: []string{"rport"}, StaticRoutes: routes, ExternalIDs: lab}),
		create(t, l.raw, &nbdb.LogicalSwitchPort{UUID: "port", Name: l.prefix + "rtr-port-m", Type: "router", Addresses: []string{"router"},
			Options: opts, ExternalIDs: lab}),
		create(t, l.raw, &ovn.NLBSwitch{UUID: "sw", Name: l.prefix + "subnet-m", Ports: []string{"port"}, ExternalIDs: lab}),
		create(t, l.raw, &nbdb.LogicalRouterStaticRoute{UUID: "route2", IPPrefix: "192.0.2.0/24", Nexthop: "10.5.1.254", ExternalIDs: lab}),
		create(t, l.raw, &ovn.NLBRouter{UUID: "tenant2", Name: l.prefix + "vpc2", StaticRoutes: []string{"route2"}, ExternalIDs: lab}),
	)
	if !withRoute {
		ops = ops[1:]
	}
	res := l.must(ops)
	id := func(i int) string { return res[i].UUID.GoUUID }
	p := &pubLab{nlbLab: l}
	if withRoute {
		p.vipRoute, res = id(0), res[1:]
	}
	p.otherRoute, p.rport, p.tenant, p.port, p.sw, p.route2, p.tenant2 = id(0), id(1), id(2), id(3), id(4), id(5), id(6)
	return p
}

func readOne[T any](t *testing.T, rows []T, err error) T {
	t.Helper()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	return rows[0]
}

// prepareUnpublish reads every row the unpublish compares and stamps the
// router unpublished at gen and rev.
func (p *pubLab) prepareUnpublish(gen, rev int) ovn.NLBUnpublish {
	t := p.t
	u := ovn.NLBUnpublish{Router: p.readRouter(), Stamp: p.stamp(gen, rev, "unpublished"), Prefix: labVIPPrefix}
	if owned := p.readOwned(); len(owned) == 1 {
		u.Current = &owned[0]
	}
	rs, err := p.w.ReadRouters(p.ctx, p.prefix+"vpc")
	u.TenantRouter = readOne(t, rs, err)
	sws, err := p.w.ReadSwitches(p.ctx, p.prefix+"subnet-m")
	u.MappedSwitch = readOne(t, sws, err)
	ports, err := p.w.ReadSwitchPorts(p.ctx, p.prefix+"rtr-port-m")
	u.MappedPort = readOne(t, ports, err)
	rports, err := p.w.ReadRouterPorts(p.ctx, p.prefix+"rtr-m")
	u.MappedRouterPort = readOne(t, rports, err)
	routes, err := p.w.ReadStaticRoutes(p.ctx, labVIPPrefix)
	require.NoError(t, err)
	for _, r := range routes {
		if slices.Contains(u.TenantRouter.StaticRoutes, r.UUID) {
			require.Nil(t, u.Route, "one tenant route to the VIP")
			u.Route = &r
		}
	}
	return u
}

// state reads every column of each row of this case, including _version,
// keyed by table and UUID, with each set sorted.
func (p *pubLab) state() labRows {
	ids := map[string][]string{
		"Logical_Router":              {p.router, p.ctrl, p.tenant, p.tenant2},
		"Logical_Router_Static_Route": {p.vipRoute, p.otherRoute, p.route2},
		"Logical_Router_Port":         {p.rport},
		"Logical_Switch_Port":         {p.port},
		"Logical_Switch":              {p.sw},
	}
	out := labRows{}
	for table, uuids := range ids {
		out[table] = map[string]ovsdb.Row{}
		for _, id := range uuids {
			if id == "" {
				continue
			}
			res := p.must([]ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: table,
				Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: id}}}}})
			for _, row := range res[0].Rows {
				out[table][id] = normRow(row)
			}
		}
	}
	out["Load_Balancer"] = map[string]ovsdb.Row{}
	res := p.must([]ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: "Load_Balancer", Where: []ovsdb.Condition{}}})
	for _, row := range res[0].Rows {
		if name, _ := row["name"].(string); strings.HasPrefix(name, p.prefix) {
			out["Load_Balancer"][row["_uuid"].(ovsdb.UUID).GoUUID] = normRow(row)
		}
	}
	return out
}

func normRow(row ovsdb.Row) ovsdb.Row {
	norm := ovsdb.Row{}
	for col, v := range row {
		if set, ok := v.(ovsdb.OvsSet); ok {
			elems := slices.Clone(set.GoSet)
			slices.SortFunc(elems, func(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
			v = ovsdb.OvsSet{GoSet: elems}
		}
		norm[col] = v
	}
	return norm
}

// refusedUnpublish sends u and requires want and every row of the case,
// with all its columns and _version, unchanged.
func (p *pubLab) refusedUnpublish(u ovn.NLBUnpublish, want error, named string) {
	before := p.state()
	err := p.w.Unpublish(p.ctx, u)
	p.t.Logf("unpublish: %v", err)
	require.ErrorIs(p.t, err, want)
	if named != "" {
		require.Equal(p.t, want.Error()+": "+named, err.Error())
	}
	require.Equal(p.t, before, p.state(), "a refused unpublish changed the server")
}

func (p *pubLab) options() map[string]string {
	ports, err := p.w.ReadSwitchPorts(p.ctx, p.prefix+"rtr-port-m")
	return readOne(p.t, ports, err).Options
}

func (p *pubLab) setPrefix(id, prefix string) {
	r := &nbdb.LogicalRouterStaticRoute{UUID: id, IPPrefix: prefix}
	ops, err := p.raw.Where(r).Update(r, &r.IPPrefix)
	require.NoError(p.t, err)
	p.must(ops)
}

// The unpublish detaches and collects the owned VIP route, removes only the
// VIP token and stamps the witness. Every other row is identical.
func TestNLBUnpublishLabClosesThePublication(t *testing.T) {
	for _, tc := range []struct {
		name, proxy string
		want        map[string]string
	}{
		{"shared", "10.4.1.7 10.4.1.100 10.4.1.8", map[string]string{ovn.NLBProxyOption: "10.4.1.7 10.4.1.8"}},
		{"last", "10.4.1.100", map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := publish(t, "unpub-"+tc.name, tc.proxy, true, true)
			u := p.prepareUnpublish(3, 2)
			before := p.state()
			require.NoError(t, p.w.Unpublish(p.ctx, u))
			after := p.state()
			require.Equal(t, map[string][]string{
				"Logical_Router " + p.router:                {"_version", "external_ids"},
				"Logical_Router " + p.tenant:                {"_version", "static_routes"},
				"Logical_Switch_Port " + p.port:             {"_version", "options"},
				"Logical_Router_Static_Route " + p.vipRoute: {"removed"},
			}, changed(before, after), "only the witness, the route reference, the collected route and the proxy value change")
			want := map[string]string{"router-port": p.prefix + "rtr-m", "keep": "1"}
			maps.Copy(want, tc.want)
			require.Equal(t, want, p.options())
			r := p.readRouter()
			require.Equal(t, p.stamp(3, 2, "unpublished"), r.ExternalIDs)
			require.Equal(t, []string{u.Current.UUID}, r.LoadBalancer, "the translation row stays attached")
			require.Equal(t, []ovn.NLBLoadBalancer{*u.Current}, p.readOwned())
		})
	}
}

// A live write prepared before the unpublish fails its witness guard and
// leaves the unpublished graph as it is.
func TestNLBUnpublishLabHeldApplyIsStale(t *testing.T) {
	p := publish(t, "unpub-held", "10.4.1.100", true, true)
	held := p.prepare(3, 2, "10.4.1.31:80")
	require.NotNil(t, held.Current)
	require.NoError(t, p.w.Unpublish(p.ctx, p.prepareUnpublish(4, 2)))

	before := p.state()
	_, err := p.apply(held)
	require.ErrorIs(t, err, ovn.ErrNLBStaleAuthority)
	require.Equal(t, before, p.state(), "the stale write changed the unpublished graph")
	require.Equal(t, p.stamp(4, 2, "unpublished"), p.readRouter().ExternalIDs)
}

// Each case changes one compared row after the unpublish is prepared. The
// whole transaction is refused and no row changes.
func TestNLBUnpublishLabRefusesDrift(t *testing.T) {
	cases := []struct {
		name  string
		want  error
		named string
		edit  func(p *pubLab, u ovn.NLBUnpublish)
	}{
		{"witness restamped", ovn.ErrNLBStaleAuthority, "", func(p *pubLab, _ ovn.NLBUnpublish) {
			_, err := p.apply(p.prepare(4, 1, "10.4.1.21:80"))
			require.NoError(p.t, err)
		}},
		{"load balancer edited", ovn.ErrNLBEffectDrift, "", func(p *pubLab, u ovn.NLBUnpublish) {
			lb := &ovn.NLBLoadBalancer{UUID: u.Current.UUID, Vips: map[string]string{labVIP: "10.4.1.99:80"}}
			ops, err := p.raw.Where(lb).Update(lb, &lb.Vips)
			require.NoError(p.t, err)
			p.must(ops)
		}},
		{"tenant route deleted", ovn.ErrNLBParentChanged, "tenant router", func(p *pubLab, _ ovn.NLBUnpublish) {
			r := &ovn.NLBRouter{UUID: p.tenant}
			ops, err := p.raw.Where(r).Mutate(r, model.Mutation{Field: &r.StaticRoutes, Mutator: ovsdb.MutateOperationDelete, Value: []string{p.otherRoute}})
			require.NoError(p.t, err)
			p.must(ops)
		}},
		{"proxy value edited", ovn.ErrNLBParentChanged, "mapped switch port", func(p *pubLab, _ ovn.NLBUnpublish) {
			lsp := &nbdb.LogicalSwitchPort{UUID: p.port}
			ops, err := p.raw.Where(lsp).Mutate(lsp, model.Mutation{Field: &lsp.Options, Mutator: ovsdb.MutateOperationInsert,
				Value: map[string]string{"other": "1"}})
			require.NoError(p.t, err)
			p.must(ops)
		}},
		{"router port replaced", ovn.ErrNLBParentChanged, "mapped router port", func(p *pubLab, _ ovn.NLBUnpublish) {
			lrp := &nbdb.LogicalRouterPort{UUID: p.rport, Networks: []string{"10.4.9.1/24"}}
			ops, err := p.raw.Where(lrp).Update(lrp, &lrp.Networks)
			require.NoError(p.t, err)
			p.must(ops)
		}},
		{"another tenant route edited in place to the VIP", ovn.ErrNLBParentChanged, "tenant route", func(p *pubLab, _ ovn.NLBUnpublish) {
			p.setPrefix(p.otherRoute, labVIPPrefix)
		}},
		{"another tenant route edited in place to the bare VIP", ovn.ErrNLBParentChanged, "tenant route", func(p *pubLab, _ ovn.NLBUnpublish) {
			p.setPrefix(p.otherRoute, strings.TrimSuffix(labVIPPrefix, "/32"))
		}},
		{"VIP route next hop edited", ovn.ErrNLBParentChanged, "VIP route", func(p *pubLab, _ ovn.NLBUnpublish) {
			r := &nbdb.LogicalRouterStaticRoute{UUID: p.vipRoute, Nexthop: "169.254.0.6"}
			ops, err := p.raw.Where(r).Update(r, &r.Nexthop)
			require.NoError(p.t, err)
			p.must(ops)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := publish(t, "unpub-drift", "10.4.1.7 10.4.1.100", true, true)
			u := p.prepareUnpublish(3, 2)
			tc.edit(p, u)
			p.refusedUnpublish(u, tc.want, tc.named)
		})
	}
}

// A route to the VIP on another VPC's router does not depend on this
// mapping, so an in-place edit to it after preparation lets the unpublish commit.
func TestNLBUnpublishLabOtherVPCStaysIndependent(t *testing.T) {
	p := publish(t, "unpub-vpc2", "10.4.1.100", true, true)
	u := p.prepareUnpublish(3, 2)
	p.setPrefix(p.route2, labVIPPrefix)
	require.NoError(t, p.w.Unpublish(p.ctx, u))
	require.Equal(t, p.stamp(3, 2, "unpublished"), p.readRouter().ExternalIDs)
	require.NotContains(t, p.options(), ovn.NLBProxyOption)
}

// A seed router with no route, no proxy token and no load balancer is only
// stamped, and its closure is still compared.
func TestNLBUnpublishLabStampOnly(t *testing.T) {
	t.Run("closed path", func(t *testing.T) {
		p := publish(t, "unpub-stamp", "10.4.1.7", false, false)
		u := p.prepareUnpublish(2, 1)
		require.Nil(t, u.Route)
		require.Nil(t, u.Current)
		before := p.state()
		require.NoError(t, p.w.Unpublish(p.ctx, u))
		require.Equal(t, map[string][]string{"Logical_Router " + p.router: {"_version", "external_ids"}}, changed(before, p.state()))
		require.Equal(t, p.stamp(2, 1, "unpublished"), p.readRouter().ExternalIDs)
	})
	t.Run("a tenant route edited to the VIP after preparation refuses it", func(t *testing.T) {
		p := publish(t, "unpub-stamp", "10.4.1.7", false, false)
		u := p.prepareUnpublish(2, 1)
		p.setPrefix(p.otherRoute, labVIPPrefix)
		p.refusedUnpublish(u, ovn.ErrNLBParentChanged, "tenant route")
	})
}

// A route-only remainder detaches the route and keeps the proxy value.
func TestNLBUnpublishLabRouteOnly(t *testing.T) {
	p := publish(t, "unpub-route", "10.4.1.7", true, true)
	u := p.prepareUnpublish(3, 2)
	before := p.state()
	require.NoError(t, p.w.Unpublish(p.ctx, u))
	require.Equal(t, map[string][]string{
		"Logical_Router " + p.router:                {"_version", "external_ids"},
		"Logical_Router " + p.tenant:                {"_version", "static_routes"},
		"Logical_Router_Static_Route " + p.vipRoute: {"removed"},
	}, changed(before, p.state()))
	require.Equal(t, "10.4.1.7", p.options()[ovn.NLBProxyOption])
}
