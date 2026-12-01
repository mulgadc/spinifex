//test:in-package — the publication cases drive the elected writer through the
//package ovnCreateHarness and the lab helpers of the drift policy cases.

package elbv2

import (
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
// for c: the sealed snapshot it was installed for and each installed row.
func (l *nlbLab) observe(c *reconcile.NLBCandidate) *reconcile.NLBPolicyObservation {
	t := l.h.t
	t.Helper()
	g := l.state(l.connect()).Graph
	require.Len(t, g.ACLs, 3)
	require.Len(t, g.QoS, 1)
	require.Len(t, g.Policies, 1)
	o := &reconcile.NLBPolicyObservation{Scope: l.scope, AllocationToken: c.AllocationToken, OwnerRevision: c.OwnerRevision, Digest: c.Digest}
	for _, a := range g.ACLs {
		o.PolicyRows = append(o.PolicyRows, a.UUID)
	}
	o.PolicyRows = append(o.PolicyRows, g.QoS[0].UUID, g.Policies[0].UUID)
	return o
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
		return !slices.Contains(held, any(r["_uuid"])) && r["external_ids"].(ovsdb.OvsMap).GoMap["spinifex:nlb_scope"] != l.scope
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
	t := l.h.t
	t.Helper()
	var route string
	for _, r := range s.Graph.StaticRoutes {
		if r.ExternalIDs["spinifex:nlb_role"] == "vip" {
			route = r.UUID
		}
	}
	require.NotEmpty(t, route)
	ten := &ovn.NLBRouter{UUID: s.Tenant[0].UUID}
	ops, err := l.raw.Where(ten).Mutate(ten, model.Mutation{Field: &ten.StaticRoutes, Mutator: ovsdb.MutateOperationDelete, Value: []string{route}})
	require.NoError(t, err)
	rows := l.rawRows("Logical_Switch_Port", "name", l.mapped)
	require.Len(t, rows, 1)
	cur := rows[0]["options"].(ovsdb.OvsMap).GoMap["arp_proxy"].(string)
	kept := slices.DeleteFunc(strings.Fields(cur), func(a string) bool { return a == c.VIP })
	lsp := &nbdb.LogicalSwitchPort{UUID: rows[0]["_uuid"].(ovsdb.UUID).GoUUID}
	proxy := []model.Mutation{{Field: &lsp.Options, Mutator: ovsdb.MutateOperationDelete, Value: map[string]string{"arp_proxy": cur}}}
	if len(kept) > 0 {
		proxy = append(proxy, model.Mutation{Field: &lsp.Options, Mutator: ovsdb.MutateOperationInsert,
			Value: map[string]string{"arp_proxy": strings.Join(kept, " ")}})
	}
	m, err := l.raw.Where(lsp).Mutate(lsp, proxy...)
	require.NoError(t, err)
	l.must(append(ops, m...)...)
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
	for name, edit := range map[string]func(*reconcile.NLBPolicyObservation){
		"an earlier owner revision":       func(o *reconcile.NLBPolicyObservation) { o.OwnerRevision-- },
		"another allocation":              func(o *reconcile.NLBPolicyObservation) { o.AllocationToken += "-reused" },
		"another listener digest":         func(o *reconcile.NLBPolicyObservation) { o.Digest += "-earlier" },
		"a policy row it did not observe": func(o *reconcile.NLBPolicyObservation) { o.PolicyRows = o.PolicyRows[1:] },
	} {
		o := *observed
		o.PolicyRows = slices.Clone(observed.PolicyRows)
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
