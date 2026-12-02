//test:in-package — the publication cases drive the elected writer through the
//package ovnCreateHarness and the lab helpers of the drift policy cases.

package elbv2

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedProxy is the unrelated address in the mapped port's seeded proxy ARP
// value.
const seedProxy = "10.81.1.77"

// installed runs one elected pass without an observation, which closes the
// topology and installs the policy of c, and returns the written state.
func (l *nlbLab) installed(src reconcile.NLBSource, c *reconcile.NLBCandidate, pl policyLab) labState {
	t := l.h.t
	t.Helper()
	rx := l.receiver()
	w, a := l.h.policyLoop(src, rx, l.policyInput(c, pl))
	defer a.stop()
	a.trigger <- struct{}{}
	res := w.await(t, intentDeadline, "the installing pass")
	require.NoError(t, res.err)
	s := l.requireWritten(rx.NLBWriter, c, res.grant, l.policyBackend())
	l.requirePolicy(rx.NLBWriter, s, c, pl)
	return s
}

// observe is the fixture's observation of the policy that the server holds
// for c: the sealed snapshot it was installed for and the installed rows.
func (l *nlbLab) observe(c *reconcile.NLBCandidate) *reconcile.NLBPolicyObservation {
	return l.observeAs(c, func(*ovn.NLBGraph) {})
}

// observeAs is the observation of the installed rows after f edits a copy of them.
func (l *nlbLab) observeAs(c *reconcile.NLBCandidate, f func(*ovn.NLBGraph)) *reconcile.NLBPolicyObservation {
	t := l.h.t
	t.Helper()
	g := l.state(l.connect()).Graph
	require.Len(t, g.ACLs, 3)
	require.Len(t, g.QoS, 1)
	require.Len(t, g.Policies, 1)
	f(&g)
	digest, err := reconcile.NLBPolicyDigest(g)
	require.NoError(t, err)
	return &reconcile.NLBPolicyObservation{Scope: l.scope, AllocationToken: c.AllocationToken, OwnerRevision: c.OwnerRevision,
		Digest: c.Digest, Policy: digest}
}

// proxyOptions is the mapped router port's options with the proxy ARP value proxy.
func (l *nlbLab) proxyOptions(c *reconcile.NLBCandidate, proxy string) ovsdb.OvsMap {
	return ovsdb.OvsMap{GoMap: map[any]any{"router-port": topology.SubnetRouterPort(c.SubnetID), "arp_proxy": proxy}}
}

// mappedOptions is the mapped router port's options as the server holds them.
func (l *nlbLab) mappedOptions() any {
	rows := l.rawRows("Logical_Switch_Port", "name", l.mapped)
	require.Len(l.h.t, rows, 1)
	return rows[0]["options"]
}

// vipRouteRows returns every route row to the VIP, in either prefix form,
// that the tenant router holds or the scope tags. Other fixtures on the lab
// server can hold routes to the same address.
func (l *nlbLab) vipRouteRows(c *reconcile.NLBCandidate) []ovsdb.Row {
	tenant := l.rawRows("Logical_Router", "name", l.tenant)
	require.Len(l.h.t, tenant, 1)
	held := rawSet(tenant[0]["static_routes"])
	rows := append(l.rawRows("Logical_Router_Static_Route", "ip_prefix", c.VIP+"/32"),
		l.rawRows("Logical_Router_Static_Route", "ip_prefix", c.VIP)...)
	return slices.DeleteFunc(rows, func(r ovsdb.Row) bool {
		return !slices.Contains(held, r["_uuid"]) && r["external_ids"].(ovsdb.OvsMap).GoMap["spinifex:nlb_scope"] != l.scope
	})
}

// requirePublished asserts the one owned VIP route on the tenant router
// through the service transit and the VIP added after before in the mapped
// port's proxy ARP value. It returns s without the VIP route.
func (l *nlbLab) requirePublished(s labState, c *reconcile.NLBCandidate, before string) labState {
	t := l.h.t
	t.Helper()
	var vip, rest []nbdb.LogicalRouterStaticRoute
	for _, r := range s.Graph.StaticRoutes {
		if r.ExternalIDs["spinifex:nlb_role"] == "vip" {
			vip = append(vip, r)
		} else {
			rest = append(rest, r)
		}
	}
	require.Len(t, vip, 1)
	route := vip[0]
	assert.Equal(t, c.VIP+"/32", route.IPPrefix)
	assert.Equal(t, l.topo.TransitService.Addr().String(), route.Nexthop, "the route is through the service transit")
	assert.Nil(t, route.OutputPort)
	assert.Equal(t, map[string]string{"spinifex:nlb_scope": l.scope, "spinifex:nlb_allocation": c.AllocationToken,
		"spinifex:nlb_role": "vip"}, route.ExternalIDs)
	require.Len(t, s.Tenant, 1)
	assert.Contains(t, s.Tenant[0].StaticRoutes, route.UUID)
	rows := l.vipRouteRows(c)
	require.Len(t, rows, 1, "one route row to the VIP exists")
	assert.Equal(t, route.UUID, rows[0]["_uuid"].(ovsdb.UUID).GoUUID)
	assert.Equal(t, l.proxyOptions(c, before+" "+c.VIP), l.mappedOptions(), "the VIP is added to the proxy ARP value")

	s.Graph.StaticRoutes = rest
	s.Tenant = slices.Clone(s.Tenant)
	s.Tenant[0].StaticRoutes = slices.DeleteFunc(slices.Clone(s.Tenant[0].StaticRoutes), func(id string) bool { return id == route.UUID })
	return s
}

// withdrawVIP removes the exact VIP route and proxy ARP entry outside the
// writer, as the lab teardown does.
func (l *nlbLab) withdrawVIP(s labState, c *reconcile.NLBCandidate) {
	l.h.t.Helper()
	require.NoError(l.h.t, l.tryWithdrawVIP(l.h.t.Context(), s, c))
}

// tryWithdrawVIP removes the writer's one VIP route of s from the run's tenant
// router and the VIP from the run's mapped port proxy value in one
// transaction, which requires the identity, owner and values that it read.
func (l *nlbLab) tryWithdrawVIP(ctx context.Context, s labState, c *reconcile.NLBCandidate) error {
	var routes []string
	for _, r := range s.Graph.StaticRoutes {
		if r.ExternalIDs["spinifex:nlb_role"] == "vip" {
			routes = append(routes, r.UUID)
		}
	}
	if len(routes) != 1 || len(s.Tenant) != 1 {
		return fmt.Errorf("withdraw %s: %d VIP routes and %d tenant routers in the state", c.VIP, len(routes), len(s.Tenant))
	}
	route := ovsdb.UUID{GoUUID: routes[0]}
	own := ownerOf(map[string]string{"owner": l.control})
	byName := func(name string) ovsdb.Condition {
		return ovsdb.Condition{Column: "name", Function: ovsdb.ConditionEqual, Value: name}
	}
	ports, err := l.selectWhere(ctx, "Logical_Switch_Port", []ovsdb.Condition{byName(l.mapped), own})
	if err != nil {
		return err
	}
	if len(ports) != 1 {
		return fmt.Errorf("withdraw %s: %d ports of the run are named %s", c.VIP, len(ports), l.mapped)
	}
	cur, _ := ports[0]["options"].(ovsdb.OvsMap).GoMap["arp_proxy"].(string)
	kept := strings.Fields(cur)
	if !slices.Contains(kept, c.VIP) {
		return fmt.Errorf("withdraw %s: the proxy value %q of %s has no VIP", c.VIP, cur, l.mapped)
	}
	kept = slices.DeleteFunc(kept, func(a string) bool { return a == c.VIP })
	if l.afterRead != nil {
		l.afterRead()
	}
	byID := func(id any) ovsdb.Condition {
		return ovsdb.Condition{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: id}
	}
	held := ovsdb.OvsSet{GoSet: []any{route}}
	routeAt := []ovsdb.Condition{byID(route), {Column: "ip_prefix", Function: ovsdb.ConditionEqual, Value: c.VIP + "/32"},
		ownerOf(map[string]string{"spinifex:nlb_scope": l.scope, "spinifex:nlb_allocation": c.AllocationToken, "spinifex:nlb_role": "vip"})}
	tenant := []ovsdb.Condition{byID(ovsdb.UUID{GoUUID: s.Tenant[0].UUID}), byName(l.tenant),
		{Column: "static_routes", Function: ovsdb.ConditionIncludes, Value: held}, own}
	port := []ovsdb.Condition{byID(ports[0]["_uuid"]), byName(l.mapped),
		{Column: "options", Function: ovsdb.ConditionIncludes, Value: ovsdb.OvsMap{GoMap: map[any]any{"arp_proxy": cur}}}, own}
	proxy := []ovsdb.Mutation{{Column: "options", Mutator: ovsdb.MutateOperationDelete, Value: ovsdb.OvsMap{GoMap: map[any]any{"arp_proxy": cur}}}}
	if len(kept) > 0 {
		proxy = append(proxy, ovsdb.Mutation{Column: "options", Mutator: ovsdb.MutateOperationInsert,
			Value: ovsdb.OvsMap{GoMap: map[any]any{"arp_proxy": strings.Join(kept, " ")}}})
	}
	ops := []ovsdb.Operation{present("Logical_Router_Static_Route", "ip_prefix", c.VIP+"/32", routeAt),
		present("Logical_Router", "name", l.tenant, tenant), present("Logical_Switch_Port", "name", l.mapped, port),
		{Op: ovsdb.OperationMutate, Table: "Logical_Router", Where: tenant,
			Mutations: []ovsdb.Mutation{{Column: "static_routes", Mutator: ovsdb.MutateOperationDelete, Value: held}}},
		{Op: ovsdb.OperationMutate, Table: "Logical_Switch_Port", Where: port, Mutations: proxy}}
	res, err := l.raw.Transact(ctx, ops...)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(res, ops)
	}
	if err != nil {
		return fmt.Errorf("withdraw %s: %w", c.VIP, err)
	}
	if res[3].Count != 1 || res[4].Count != 1 {
		return fmt.Errorf("withdraw %s: the transaction changed %d routers and %d ports", c.VIP, res[3].Count, res[4].Count)
	}
	return nil
}

// setProxy replaces the mapped port's proxy ARP value outside the writer.
func (l *nlbLab) setProxy(from, to string) {
	rows := l.rawRows("Logical_Switch_Port", "name", l.mapped)
	require.Len(l.h.t, rows, 1)
	lsp := &nbdb.LogicalSwitchPort{UUID: rows[0]["_uuid"].(ovsdb.UUID).GoUUID}
	m, err := l.raw.Where(lsp).Mutate(lsp,
		model.Mutation{Field: &lsp.Options, Mutator: ovsdb.MutateOperationDelete, Value: map[string]string{"arp_proxy": from}},
		model.Mutation{Field: &lsp.Options, Mutator: ovsdb.MutateOperationInsert, Value: map[string]string{"arp_proxy": to}})
	require.NoError(l.h.t, err)
	l.must(m...)
}

// replaceReturnPolicy puts a newer return policy row with the same content on
// the tenant router in place of the installed one.
func (l *nlbLab) replaceReturnPolicy(s labState) {
	t := l.h.t
	t.Helper()
	require.Len(t, s.Graph.Policies, 1)
	old := s.Graph.Policies[0]
	newer := old
	newer.UUID = "newer"
	ops := l.create(&newer)
	ten := &ovn.NLBRouter{UUID: s.Tenant[0].UUID}
	m, err := l.raw.Where(ten).Mutate(ten,
		model.Mutation{Field: &ten.Policies, Mutator: ovsdb.MutateOperationDelete, Value: []string{old.UUID}},
		model.Mutation{Field: &ten.Policies, Mutator: ovsdb.MutateOperationInsert, Value: []string{"newer"}})
	require.NoError(t, err)
	l.must(append(ops, m...)...)
}

// Without an observation, or with one that is stale or not of the installed
// policy, the VIP stays closed. A matching observation publishes the route and
// the responder in one transaction, and the next pass submits nothing.
func TestOVNFixtureDriftPublish_ObservedPolicyPublishesTheVIP(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	in := lab.policyInput(c, pl)
	installed := lab.installed(src, c, pl)

	rx0 := lab.receiver()
	w0, a0 := h.policyLoop(src, rx0, in)
	a0.trigger <- struct{}{}
	res0 := w0.await(t, intentDeadline, "the pass without an observation")
	require.NoError(t, res0.err)
	assert.Zero(t, rx0.applied(), "without an observation the converged pass submits nothing")
	assert.Equal(t, installed, lab.state(rx0.NLBWriter))
	lab.requireClosedVIP(c)
	a0.stop()

	observed := lab.observe(c)
	partial := lab.observeAs(c, func(g *ovn.NLBGraph) { g.ACLs = g.ACLs[1:] })
	for name, edit := range map[string]func(*reconcile.NLBPolicyObservation){
		"an earlier owner revision":       func(o *reconcile.NLBPolicyObservation) { o.OwnerRevision-- },
		"another allocation":              func(o *reconcile.NLBPolicyObservation) { o.AllocationToken += "-reused" },
		"another listener digest":         func(o *reconcile.NLBPolicyObservation) { o.Digest += "-earlier" },
		"a policy row it did not observe": func(o *reconcile.NLBPolicyObservation) { o.Policy = partial.Policy },
	} {
		o := *observed
		edit(&o)
		rx := lab.receiver()
		w, a := h.observedLoop(src, rx, in, &o)
		a.trigger <- struct{}{}
		res := w.await(t, intentDeadline, "the pass with "+name)
		require.ErrorIs(t, res.err, reconcile.ErrNLBEvidence, name)
		assert.Zero(t, rx.applied(), name)
		assert.Equal(t, installed, lab.state(rx.NLBWriter), name)
		lab.requireClosedVIP(c)
		a.stop()
	}

	rx := lab.receiver()
	w, a := h.observedLoop(src, rx, in, observed)
	a.trigger <- struct{}{}
	res := w.await(t, intentDeadline, "the publishing pass")
	require.NoError(t, res.err)
	assert.Equal(t, 1, rx.applied(), "one transaction publishes the route and the responder")
	s := lab.state(rx.NLBWriter)
	rest := lab.requirePublished(s, c, seedProxy)
	lab.requireEffect(rest, c, res.grant, lab.policyBackend())
	lab.requirePolicyRows(rx.NLBWriter, rest, c, pl)
	assert.Equal(t, installed.Graph, rest.Graph, "the topology and policy rows are unchanged")
	assert.Equal(t, installed.Tenant, rest.Tenant, "the tenant router gains only the VIP route")
	assert.Equal(t, installed.LBs, rest.LBs)
	assert.Equal(t, installed.Target, rest.Target)
	assert.Equal(t, installed.Control, rest.Control)
	assert.Equal(t, installed.CtrlLBs, rest.CtrlLBs)
	route := s.Graph.StaticRoutes[slices.IndexFunc(s.Graph.StaticRoutes, func(r nbdb.LogicalRouterStaticRoute) bool {
		return r.ExternalIDs["spinifex:nlb_role"] == "vip"
	})]
	t.Logf("published: tenant route %s via %s on %s, mapped port %s arp_proxy=%q", route.IPPrefix, route.Nexthop, lab.tenant, lab.mapped,
		lab.mappedOptions().(ovsdb.OvsMap).GoMap["arp_proxy"])

	a.trigger <- struct{}{}
	again := w.await(t, nextPassDeadline, "the converged pass")
	require.NoError(t, again.err)
	assert.Equal(t, 1, rx.applied(), "the converged pass submits nothing")
	assert.Equal(t, s, lab.state(rx.NLBWriter))
	a.stop()

	lab.withdrawVIP(s, c)
	lab.requireClosedVIP(c)
	assert.Empty(t, lab.vipRouteRows(c), "the teardown leaves no route row to the VIP")
	after := lab.state(rx.NLBWriter)
	require.Len(t, after.Routers, 1)
	assert.Equal(t, s.Routers, after.Routers, "the teardown keeps the witness")
	after.Routers = installed.Routers
	assert.Equal(t, installed, after, "the teardown removes only the VIP route and responder")
	assert.Equal(t, lab.proxyOptions(c, seedProxy), lab.mappedOptions(), "the unrelated proxy entry and the router port option stay")
}

// A concurrent edit of the mapped port's proxy ARP value after A prepared its
// publication aborts the whole transaction. The retry keeps the edit and adds the VIP.
func TestOVNFixtureDriftPublish_ConcurrentProxyEditAbortsThePublication(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	installed := lab.installed(src, c, pl)

	rxA := lab.receiver()
	rxA.holdApply = true
	wA, a := h.observedLoop(src, rxA, lab.policyInput(c, pl), lab.observe(c))
	a.trigger <- struct{}{}
	awaitClosed(t, rxA.reached, "A's publication")
	edit := seedProxy + " 10.81.1.78"
	lab.setProxy(seedProxy, edit)
	edited := lab.state(rxA.NLBWriter)
	assert.Equal(t, installed, edited, "the edit is only on the mapped port")

	close(rxA.resume)
	resA := wA.await(t, intentDeadline, "A's held publication")
	require.ErrorIs(t, resA.err, ovn.ErrNLBParentChanged)
	assert.True(t, strings.HasSuffix(resA.err.Error(), ": mapped switch port"), "the refusal names the mapped switch port: %v", resA.err)
	assert.Equal(t, edited, lab.state(rxA.NLBWriter), "the refused write changed nothing")
	assert.Empty(t, lab.vipRouteRows(c), "the refused write left no route to the VIP")
	assert.Equal(t, lab.proxyOptions(c, edit), lab.mappedOptions(), "only the independent edit stays")

	retry := wA.await(t, nextPassDeadline, "A's retry after the incomplete pass")
	require.NoError(t, retry.err)
	assert.Equal(t, 2, rxA.applied())
	published := lab.state(rxA.NLBWriter)
	rest := lab.requirePublished(published, c, edit)
	lab.requireEffect(rest, c, retry.grant, lab.policyBackend())
	a.stop()

	lab.withdrawVIP(published, c)
	assert.Equal(t, lab.proxyOptions(c, edit), lab.mappedOptions(), "the teardown keeps the independent edit")
	assert.Empty(t, lab.vipRouteRows(c))
}

// A newer policy row on the same tenant router attachment makes an earlier
// observation stale: before preparation the pass refuses it, and after
// preparation the guarded transaction aborts. The VIP stays closed in both.
func TestOVNFixtureDriftPublish_NewerPolicyRefusesTheStaleObservation(t *testing.T) {
	for _, when := range []string{"before preparation", "after preparation"} {
		t.Run(when, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			lab := newNLBLab(h)
			p, src, _ := h.writeFixture()
			c := h.oneTarget(p, src)
			lab.seed(c)
			pl := lab.seedPolicy(c)
			installed := lab.installed(src, c, pl)
			stale := lab.observe(c)

			rx := lab.receiver()
			rx.holdApply = when == "after preparation"
			w, a := h.observedLoop(src, rx, lab.policyInput(c, pl), stale)
			defer a.stop()
			if when == "before preparation" {
				lab.replaceReturnPolicy(installed)
				a.trigger <- struct{}{}
			} else {
				a.trigger <- struct{}{}
				awaitClosed(t, rx.reached, "the held publication")
				lab.replaceReturnPolicy(installed)
			}
			newer := lab.state(rx.NLBWriter)
			require.NotEqual(t, installed.Graph.Policies, newer.Graph.Policies, "a newer return policy is installed")
			if when == "after preparation" {
				close(rx.resume)
				res := w.await(t, intentDeadline, "the held publication")
				require.ErrorIs(t, res.err, ovn.ErrNLBParentChanged)
				assert.True(t, strings.HasSuffix(res.err.Error(), ": tenant router"), "the refusal names the tenant router: %v", res.err)
				assert.Equal(t, newer, lab.state(rx.NLBWriter), "the refused write changed nothing")
				assert.Empty(t, lab.vipRouteRows(c))
				lab.requireClosedVIP(c)
			}
			res := w.await(t, nextPassDeadline, "the pass with the stale observation")
			require.ErrorIs(t, res.err, reconcile.ErrNLBEvidence)
			assert.ErrorContains(t, res.err, "not of the installed policy")
			applied := 0
			if when == "after preparation" {
				applied = 1
			}
			assert.Equal(t, applied, rx.applied(), "the stale observation submits nothing")
			assert.Equal(t, newer, lab.state(rx.NLBWriter))
			assert.Empty(t, lab.vipRouteRows(c))
			lab.requireClosedVIP(c)
		})
	}
}

// editListenerSource edits the installed listener allow in place to admit
// clients from to instead of from. The row keeps its UUID.
func (l *nlbLab) editListenerSource(s labState, from, to string) {
	t := l.h.t
	t.Helper()
	var ops []ovsdb.Operation
	for _, a := range s.Graph.ACLs {
		if !strings.Contains(a.Match, "ip4.src == "+from+" ") {
			continue
		}
		acl := &ovn.NLBACL{UUID: a.UUID, Match: strings.Replace(a.Match, "ip4.src == "+from+" ", "ip4.src == "+to+" ", 1)}
		u, err := l.raw.Where(acl).Update(acl, &acl.Match)
		require.NoError(t, err)
		ops = append(ops, u...)
	}
	require.Len(t, ops, 1, "one installed ACL admits the listener source")
	l.must(ops...)
}

// An observation of the policy for one listener source does not publish
// after the same rows are edited in place for another source, with the same
// UUIDs, owner revision and listener digest. A fresh observation publishes.
func TestOVNFixtureDriftPublish_InPlacePolicyEditRefusesTheEarlierObservation(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	installed := lab.installed(src, c, pl)
	earlier := lab.observe(c)

	lab.editListenerSource(installed, "10.81.0.0/16", "10.81.1.0/24")
	edited := lab.state(lab.connect())
	require.Equal(t, policyUUIDs(installed.Graph), policyUUIDs(edited.Graph), "the edit keeps each policy row's UUID")
	require.NotEqual(t, installed.Graph.ACLs, edited.Graph.ACLs)
	in := lab.policyInput(c, pl)
	in.ListenerSource = netip.MustParsePrefix("10.81.1.0/24")

	rx0 := lab.receiver()
	w0, a0 := h.policyLoop(src, rx0, in)
	a0.trigger <- struct{}{}
	res0 := w0.await(t, intentDeadline, "the pass for the edited source without an observation")
	require.NoError(t, res0.err)
	assert.Zero(t, rx0.applied(), "the edited rows are the exact policy of the edited source")
	a0.stop()

	rx := lab.receiver()
	w, a := h.observedLoop(src, rx, in, earlier)
	a.trigger <- struct{}{}
	res := w.await(t, intentDeadline, "the pass with the earlier observation")
	require.ErrorIs(t, res.err, reconcile.ErrNLBEvidence)
	assert.ErrorContains(t, res.err, "not of the installed policy")
	assert.Zero(t, rx.applied(), "the earlier observation submits nothing")
	assert.Equal(t, edited, lab.state(rx.NLBWriter))
	assert.Empty(t, lab.vipRouteRows(c))
	lab.requireClosedVIP(c)
	a.stop()

	rx2 := lab.receiver()
	w2, a2 := h.observedLoop(src, rx2, in, lab.observe(c))
	a2.trigger <- struct{}{}
	res2 := w2.await(t, intentDeadline, "the pass with a fresh observation")
	require.NoError(t, res2.err)
	assert.Equal(t, 1, rx2.applied(), "a fresh observation of the edited policy publishes")
	published := lab.state(rx2.NLBWriter)
	rest := lab.requirePublished(published, c, seedProxy)
	assert.Equal(t, edited.Graph, rest.Graph, "the publication keeps the edited policy rows")
	a2.stop()
	lab.withdrawVIP(published, c)
}

// updatePolicyRow sets row outside the writer on the installed listener allow
// when table is ACL, or on the installed reply mark when table is QoS.
func (l *nlbLab) updatePolicyRow(s labState, table string, row ovsdb.Row) {
	t := l.h.t
	t.Helper()
	var ids []string
	if table == "QoS" {
		for _, q := range s.Graph.QoS {
			ids = append(ids, q.UUID)
		}
	}
	for _, a := range s.Graph.ACLs {
		if table == "ACL" && a.Action == "allow" && strings.Contains(a.Match, "ip4.src == ") {
			ids = append(ids, a.UUID)
		}
	}
	require.Len(t, ids, 1, "one installed %s row takes the edit", table)
	l.must(ovsdb.Operation{Op: ovsdb.OperationUpdate, Table: table, Row: row,
		Where: []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: ids[0]}}}})
}

// An in-place edit of the listener allow's tier or options, or of the reply
// mark's bandwidth, before or after the publication is prepared, refuses the
// publication with a typed error. The refused pass changes nothing.
func TestOVNFixtureDriftPublish_ForwardingFieldEditRefusesThePublication(t *testing.T) {
	empty := ovsdb.OvsMap{GoMap: map[any]any{}}
	edits := map[string]struct {
		table      string
		edit, undo ovsdb.Row
	}{
		"tier":      {"ACL", ovsdb.Row{"tier": 1}, ovsdb.Row{"tier": 0}},
		"options":   {"ACL", ovsdb.Row{"options": ovsdb.OvsMap{GoMap: map[any]any{"apply-after-lb": "true"}}}, ovsdb.Row{"options": empty}},
		"bandwidth": {"QoS", ovsdb.Row{"bandwidth": ovsdb.OvsMap{GoMap: map[any]any{"rate": 1000}}}, ovsdb.Row{"bandwidth": empty}},
	}
	for name, e := range edits {
		for _, when := range []string{"before preparation", "after preparation"} {
			t.Run(name+" "+when, func(t *testing.T) {
				h := newOVNCreateHarness(t)
				lab := newNLBLab(h)
				p, src, _ := h.writeFixture()
				c := h.oneTarget(p, src)
				lab.seed(c)
				pl := lab.seedPolicy(c)
				installed := lab.installed(src, c, pl)
				observed := lab.observe(c)

				rx := lab.receiver()
				rx.holdApply = when == "after preparation"
				w, a := h.observedLoop(src, rx, lab.policyInput(c, pl), observed)
				defer a.stop()
				if when == "before preparation" {
					lab.updatePolicyRow(installed, e.table, e.edit)
					a.trigger <- struct{}{}
				} else {
					a.trigger <- struct{}{}
					awaitClosed(t, rx.reached, "the held publication")
					lab.updatePolicyRow(installed, e.table, e.edit)
				}
				edited := lab.content(t.Context())
				if when == "after preparation" {
					close(rx.resume)
					res := w.await(t, intentDeadline, "the held publication")
					require.ErrorIs(t, res.err, ovn.ErrNLBParentChanged)
					assert.True(t, strings.HasSuffix(res.err.Error(), ": installed policy"), "the refusal names the installed policy: %v", res.err)
				}
				res := w.await(t, nextPassDeadline, "the pass after the edit")
				require.ErrorIs(t, res.err, reconcile.ErrNLBEvidence)
				applied := 0
				if when == "after preparation" {
					applied = 1
				}
				assert.Equal(t, applied, rx.applied(), "the pass after the edit submits nothing")
				assert.Empty(t, lab.content(t.Context()).changes(edited), "the refused publication changes nothing")
				assert.Empty(t, lab.vipRouteRows(c), "no route to the VIP")
				assert.Equal(t, lab.proxyOptions(c, seedProxy), lab.mappedOptions(), "no proxy entry for the VIP")
				lab.requireClosedVIP(c)
				a.stop()
				lab.updatePolicyRow(installed, e.table, e.undo)
			})
		}
	}
}

func policyUUIDs(g ovn.NLBGraph) []string {
	var out []string
	for _, a := range g.ACLs {
		out = append(out, a.UUID)
	}
	for _, q := range g.QoS {
		out = append(out, q.UUID)
	}
	for _, p := range g.Policies {
		out = append(out, p.UUID)
	}
	return out
}

// moveMappedPort moves the mapped router switch port, with its UUID and
// columns, from the mapped switch to a new switch that the fixture owns. The
// returned function moves it back and deletes the new switch.
func (l *nlbLab) moveMappedPort(c *reconcile.NLBCandidate) func() {
	t := l.h.t
	t.Helper()
	mapped := l.rawRows("Logical_Switch", "name", topology.SubnetSwitch(c.SubnetID))
	require.Len(t, mapped, 1)
	port := l.rawRows("Logical_Switch_Port", "name", l.mapped)
	require.Len(t, port, 1)
	from, id := mapped[0]["_uuid"].(ovsdb.UUID).GoUUID, port[0]["_uuid"].(ovsdb.UUID).GoUUID
	ops := l.create(&ovn.NLBSwitch{UUID: "moved", Name: l.control + "-moved", Ports: []string{id},
		ExternalIDs: map[string]string{"owner": l.control}})
	sw := &ovn.NLBSwitch{UUID: from}
	m, err := l.raw.Where(sw).Mutate(sw, model.Mutation{Field: &sw.Ports, Mutator: ovsdb.MutateOperationDelete, Value: []string{id}})
	require.NoError(t, err)
	res := l.must(append(ops, m...)...)
	to := res[0].UUID.GoUUID
	return func() {
		back, err := l.raw.Where(sw).Mutate(sw, model.Mutation{Field: &sw.Ports, Mutator: ovsdb.MutateOperationInsert, Value: []string{id}})
		require.NoError(t, err)
		del, err := l.raw.Where(&ovn.NLBSwitch{UUID: to}).Delete()
		require.NoError(t, err)
		l.must(append(del, back...)...)
	}
}

// With distinct mapped and backend subnets, a move of the mapped router
// switch port to another switch after preparation aborts the whole
// publication, though the port keeps its UUID and columns.
func TestOVNFixtureDriftPublish_MovedMappedPortAbortsThePublication(t *testing.T) {
	h := newOVNCreateHarness(t)
	h.backendSubnet = h.subnet2ID
	lab := newNLBLab(h)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	require.NotEqual(t, lab.target, topology.SubnetSwitch(c.SubnetID), "the target switch is not the mapped switch")
	installed := lab.installed(src, c, pl)
	portBefore := lab.rawRows("Logical_Switch_Port", "name", lab.mapped)

	rx := lab.receiver()
	rx.holdApply = true
	w, a := h.observedLoop(src, rx, lab.policyInput(c, pl), lab.observe(c))
	defer a.stop()
	a.trigger <- struct{}{}
	awaitClosed(t, rx.reached, "the held publication")
	restore := lab.moveMappedPort(c)
	moved := lab.state(rx.NLBWriter)
	assert.Equal(t, installed, moved, "the move is outside the scoped rows and the parents the policy uses")
	assert.Equal(t, portBefore, lab.rawRows("Logical_Switch_Port", "name", lab.mapped), "the port keeps its UUID and columns")
	mappedSwitch := lab.rawRows("Logical_Switch", "name", topology.SubnetSwitch(c.SubnetID))

	close(rx.resume)
	res := w.await(t, intentDeadline, "the held publication")
	require.ErrorIs(t, res.err, ovn.ErrNLBParentChanged)
	assert.True(t, strings.HasSuffix(res.err.Error(), ": mapped switch"), "the refusal names the mapped switch: %v", res.err)
	assert.Equal(t, moved, lab.state(rx.NLBWriter), "the refused write changed nothing")
	assert.Empty(t, lab.vipRouteRows(c), "the refused write left no route to the VIP")
	assert.Equal(t, lab.proxyOptions(c, seedProxy), lab.mappedOptions(), "the refused write left no responder")
	assert.Equal(t, mappedSwitch, lab.rawRows("Logical_Switch", "name", topology.SubnetSwitch(c.SubnetID)))

	retry := w.await(t, nextPassDeadline, "the retry after the incomplete pass")
	require.ErrorIs(t, retry.err, reconcile.ErrNLBEvidence)
	assert.ErrorContains(t, retry.err, "no single router switch port")
	assert.Equal(t, 1, rx.applied(), "the retry submits nothing")
	assert.Empty(t, lab.vipRouteRows(c))
	restore()
}

// tenantRoute is the seeded unrelated route on the tenant router of s.
func (l *nlbLab) tenantRoute(s labState) string {
	l.h.t.Helper()
	require.Len(l.h.t, s.Tenant, 1)
	require.Len(l.h.t, s.Tenant[0].StaticRoutes, 1)
	return s.Tenant[0].StaticRoutes[0]
}

// setRoutePrefix edits the prefix of route id in place.
func (l *nlbLab) setRoutePrefix(id, prefix string) {
	r := &nbdb.LogicalRouterStaticRoute{UUID: id, IPPrefix: prefix}
	ops, err := l.raw.Where(r).Update(r, &r.IPPrefix)
	require.NoError(l.h.t, err)
	l.must(ops...)
}

// An unrelated route on the tenant router, edited in place to the VIP after
// preparation, aborts the whole publication although the tenant router's
// route set is unchanged.
func TestOVNFixtureDriftPublish_TenantRouteEditedToTheVIPAbortsThePublication(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	installed := lab.installed(src, c, pl)
	route := lab.tenantRoute(installed)

	rx := lab.receiver()
	rx.holdApply = true
	w, a := h.observedLoop(src, rx, lab.policyInput(c, pl), lab.observe(c))
	defer a.stop()
	a.trigger <- struct{}{}
	awaitClosed(t, rx.reached, "the held publication")
	lab.setRoutePrefix(route, c.VIP+"/32")
	edited := lab.state(rx.NLBWriter)
	assert.Equal(t, installed, edited, "the tenant router keeps the same route set")

	close(rx.resume)
	res := w.await(t, intentDeadline, "the held publication")
	require.ErrorIs(t, res.err, ovn.ErrNLBParentChanged)
	assert.True(t, strings.HasSuffix(res.err.Error(), ": tenant route"), "the refusal names the tenant route: %v", res.err)
	assert.Equal(t, edited, lab.state(rx.NLBWriter), "the refused write kept the witness, the load balancer and the policy")
	rows := lab.vipRouteRows(c)
	require.Len(t, rows, 1, "the refused write added no owned route")
	assert.Equal(t, route, rows[0]["_uuid"].(ovsdb.UUID).GoUUID, "the only route to the VIP is the edited one")
	assert.Equal(t, lab.proxyOptions(c, seedProxy), lab.mappedOptions(), "the refused write left no responder")

	retry := w.await(t, nextPassDeadline, "the retry after the incomplete pass")
	require.ErrorIs(t, retry.err, reconcile.ErrNLBEvidence)
	assert.ErrorContains(t, retry.err, "foreign route to "+c.VIP+"/32")
	assert.Equal(t, 1, rx.applied(), "the retry submits nothing")
	lab.setRoutePrefix(route, "192.0.2.0/24")
}

// A route to the VIP on another tenant's router does not depend on this
// publication: an in-place edit to the VIP after preparation lets it commit.
func TestOVNFixtureDriftPublish_SamePrefixOnAnotherTenantStaysIndependent(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	lab.installed(src, c, pl)
	other := &ovn.NLBRouter{UUID: "other", Name: lab.control + "-other", StaticRoutes: []string{"other_route"},
		ExternalIDs: map[string]string{"owner": lab.control}}
	res0 := lab.must(append(lab.create(&nbdb.LogicalRouterStaticRoute{UUID: "other_route", IPPrefix: "192.0.2.0/24", Nexthop: "10.81.1.254"}),
		lab.create(other)...)...)
	otherRoute, otherRouter := res0[0].UUID.GoUUID, res0[1].UUID.GoUUID
	defer func() {
		del, err := lab.raw.Where(&ovn.NLBRouter{UUID: otherRouter}).Delete()
		require.NoError(t, err)
		lab.must(del...)
	}()

	rx := lab.receiver()
	rx.holdApply = true
	w, a := h.observedLoop(src, rx, lab.policyInput(c, pl), lab.observe(c))
	defer a.stop()
	a.trigger <- struct{}{}
	awaitClosed(t, rx.reached, "the held publication")
	lab.setRoutePrefix(otherRoute, c.VIP+"/32")

	close(rx.resume)
	res := w.await(t, intentDeadline, "the held publication")
	require.NoError(t, res.err)
	assert.Equal(t, 1, rx.applied())
	published := lab.state(rx.NLBWriter)
	lab.requirePublished(published, c, seedProxy)
	held := lab.rawRows("Logical_Router_Static_Route", "ip_prefix", c.VIP+"/32")
	assert.True(t, slices.ContainsFunc(held, func(r ovsdb.Row) bool { return r["_uuid"].(ovsdb.UUID).GoUUID == otherRoute }),
		"the other tenant keeps its route to the VIP")
	lab.withdrawVIP(published, c)
}
