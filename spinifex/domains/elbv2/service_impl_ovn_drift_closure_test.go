//test:in-package — the closure cases drive the elected writer through the
//package ovnCreateHarness and the lab helpers of the drift policy cases.

package elbv2

import (
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closureLab is one fixture whose next pass writes the closed topology, or
// the policy onto a topology that an earlier pass closed.
type closureLab struct {
	lab  *nlbLab
	src  *fixtureNLBSource
	c    *reconcile.NLBCandidate
	pl   policyLab
	loop func(rx *gatedReceiver) (*resultWriter, stageLoop)
}

// The backend subnet is distinct, so each mapped row has only its closure guard.
func newClosureLab(t *testing.T, policyOnTopology bool) closureLab {
	h := newOVNCreateHarness(t)
	h.backendSubnet = h.subnet2ID
	lab := newNLBLab(h)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	cl := closureLab{lab: lab, src: src, c: c, pl: pl}
	if !policyOnTopology {
		cl.loop = func(rx *gatedReceiver) (*resultWriter, stageLoop) { return h.writerLoop(src, rx) }
		return cl
	}
	plain := lab.receiver()
	w0, a0 := h.writerLoop(src, plain)
	a0.trigger <- struct{}{}
	res0 := w0.await(t, intentDeadline, "the pass that closes the topology")
	require.NoError(t, res0.err)
	a0.stop()
	closed := lab.requireWritten(plain.NLBWriter, c, res0.grant, lab.policyBackend())
	require.True(t, closed.Graph.PolicyEmpty())
	cl.loop = func(rx *gatedReceiver) (*resultWriter, stageLoop) {
		return h.policyLoop(src, rx, lab.policyInput(c, pl))
	}
	return cl
}

// attachTenantRoute adds a route to prefix through nexthop on the tenant
// router outside the writer, and returns its UUID.
func (l *nlbLab) attachTenantRoute(prefix, nexthop string) string {
	t := l.h.t
	t.Helper()
	tenant := l.rawRows("Logical_Router", "name", l.tenant)
	require.Len(t, tenant, 1)
	ops := l.create(&nbdb.LogicalRouterStaticRoute{UUID: "foreign_vip", IPPrefix: prefix, Nexthop: nexthop,
		ExternalIDs: map[string]string{"owner": l.control}})
	ten := &ovn.NLBRouter{UUID: tenant[0]["_uuid"].(ovsdb.UUID).GoUUID}
	m, err := l.raw.Where(ten).Mutate(ten, model.Mutation{Field: &ten.StaticRoutes, Mutator: ovsdb.MutateOperationInsert, Value: []string{"foreign_vip"}})
	require.NoError(t, err)
	return l.must(append(ops, m...)...)[0].UUID.GoUUID
}

// detachTenantRoute removes route id from the tenant router.
func (l *nlbLab) detachTenantRoute(id string) {
	tenant := l.rawRows("Logical_Router", "name", l.tenant)
	require.Len(l.h.t, tenant, 1)
	ten := &ovn.NLBRouter{UUID: tenant[0]["_uuid"].(ovsdb.UUID).GoUUID}
	m, err := l.raw.Where(ten).Mutate(ten, model.Mutation{Field: &ten.StaticRoutes, Mutator: ovsdb.MutateOperationDelete, Value: []string{id}})
	require.NoError(l.h.t, err)
	l.must(m...)
}

// tenantHolds reports whether the tenant router holds route id.
func (l *nlbLab) tenantHolds(id string) bool {
	tenant := l.rawRows("Logical_Router", "name", l.tenant)
	require.Len(l.h.t, tenant, 1)
	for _, r := range rawSet(tenant[0]["static_routes"]) {
		if r.(ovsdb.UUID).GoUUID == id {
			return true
		}
	}
	return false
}

// setMappedNetworks replaces the networks of the tenant router's mapped port.
func (l *nlbLab) setMappedNetworks(c *reconcile.NLBCandidate, networks []string) {
	rows := l.rawRows("Logical_Router_Port", "name", "rtr-"+c.SubnetID)
	require.Len(l.h.t, rows, 1)
	row := &nbdb.LogicalRouterPort{UUID: rows[0]["_uuid"].(ovsdb.UUID).GoUUID, Networks: networks}
	m, err := l.raw.Where(row).Update(row, &row.Networks)
	require.NoError(l.h.t, err)
	l.must(m...)
}

var closureBases = map[string]bool{"first topology write": false, "policy on a closed topology": true}

// A route to the VIP on the tenant router, in either prefix form, or the VIP
// in the mapped port's proxy value refuses the topology or policy write before
// any submission. The conflicting input stays and nothing else changes. The
// same route on another router does not stop the write.
func TestOVNFixtureDriftClosure_OpenVIPRefusesTheShapingWrite(t *testing.T) {
	for base, policyOnTopology := range closureBases {
		for _, input := range []string{"foreign route to the bare VIP", "foreign route to the VIP's /32", "VIP in the mapped proxy",
			"another router's route to the VIP"} {
			t.Run(base+"/"+input, func(t *testing.T) {
				cl := newClosureLab(t, policyOnTopology)
				lab, c := cl.lab, cl.c
				var route string
				want := "foreign route to "
				switch input {
				case "foreign route to the bare VIP":
					route = lab.attachTenantRoute(c.VIP, "10.81.1.254")
					want += c.VIP
				case "foreign route to the VIP's /32":
					route = lab.attachTenantRoute(c.VIP+"/32", "10.81.1.254")
					want += c.VIP + "/32"
				case "VIP in the mapped proxy":
					lab.setProxy(seedProxy, seedProxy+" "+c.VIP)
					want = "VIP is not closed before the topology or policy write"
				default:
					other := &ovn.NLBRouter{UUID: "other", Name: lab.control + "-other", StaticRoutes: []string{"other_route"},
						ExternalIDs: map[string]string{"owner": lab.control}}
					res := lab.must(append(lab.create(&nbdb.LogicalRouterStaticRoute{UUID: "other_route", IPPrefix: c.VIP + "/32",
						Nexthop: "10.81.1.254"}), lab.create(other)...)...)
					route, want = res[0].UUID.GoUUID, ""
					defer func() {
						del, err := lab.raw.Where(&ovn.NLBRouter{UUID: res[1].UUID.GoUUID}).Delete()
						require.NoError(t, err)
						lab.must(del...)
					}()
				}
				before := lab.content(t.Context())
				rx := lab.receiver()
				w, a := cl.loop(rx)
				defer a.stop()
				a.trigger <- struct{}{}
				res := w.await(t, intentDeadline, "the shaping pass")
				if want == "" {
					require.NoError(t, res.err)
					assert.Equal(t, 1, rx.applied())
					assert.Len(t, lab.rawRows("Logical_Router_Static_Route", "_uuid", ovsdb.UUID{GoUUID: route}), 1,
						"the other router keeps its route to the VIP")
					lab.requireClosedVIP(c)
					return
				}
				require.ErrorIs(t, res.err, reconcile.ErrNLBEvidence)
				assert.ErrorContains(t, res.err, want)
				assert.Zero(t, rx.applied(), "the refused pass submits nothing")
				assert.Empty(t, lab.content(t.Context()).changes(before), "the refused pass changes nothing")
				if route != "" {
					assert.True(t, lab.tenantHolds(route), "the tenant router keeps the conflicting route")
					lab.detachTenantRoute(route)
				} else {
					assert.Equal(t, lab.proxyOptions(c, seedProxy+" "+c.VIP), lab.mappedOptions(), "the mapped port keeps its proxy value")
					lab.setProxy(seedProxy+" "+c.VIP, seedProxy)
				}
				lab.requireClosedVIP(c)
			})
		}
	}
}

// A change after preparation to the mapped attachment or to the tenant
// router's routes aborts the whole topology or policy write: the transaction
// names the guard, and no topology, policy, route or proxy effect remains.
func TestOVNFixtureDriftClosure_ChangeAfterPreparationAbortsTheShapingWrite(t *testing.T) {
	type edit struct {
		guard string
		apply func(cl closureLab) (undo func())
		retry string
	}
	edits := map[string]edit{
		"mapped switch loses the router port": {"mapped switch", func(cl closureLab) func() { return cl.lab.moveMappedPort(cl.c) },
			"no single router switch port"},
		"mapped proxy gains the VIP": {"mapped switch port", func(cl closureLab) func() {
			cl.lab.setProxy(seedProxy, seedProxy+" "+cl.c.VIP)
			return func() { cl.lab.setProxy(seedProxy+" "+cl.c.VIP, seedProxy) }
		}, "VIP is not closed"},
		"mapped router port networks": {"mapped router port", func(cl closureLab) func() {
			cl.lab.setMappedNetworks(cl.c, []string{"10.81.1.1/24", "10.81.3.1/24"})
			return func() { cl.lab.setMappedNetworks(cl.c, []string{"10.81.1.1/24"}) }
		}, ""},
		"tenant router gains a route to the VIP": {"tenant router", func(cl closureLab) func() {
			id := cl.lab.attachTenantRoute(cl.c.VIP+"/32", "10.81.1.254")
			return func() { cl.lab.detachTenantRoute(id) }
		}, "foreign route to "},
		"tenant route edited to the VIP": {"tenant route", func(cl closureLab) func() {
			tenant := cl.lab.rawRows("Logical_Router", "name", cl.lab.tenant)
			require.Len(cl.lab.h.t, tenant, 1)
			routes := rawSet(tenant[0]["static_routes"])
			require.Len(cl.lab.h.t, routes, 1)
			id := routes[0].(ovsdb.UUID).GoUUID
			cl.lab.setRoutePrefix(id, cl.c.VIP+"/32")
			return func() { cl.lab.setRoutePrefix(id, "192.0.2.0/24") }
		}, "foreign route to "},
	}
	for base, policyOnTopology := range closureBases {
		for name, e := range edits {
			t.Run(base+"/"+name, func(t *testing.T) {
				cl := newClosureLab(t, policyOnTopology)
				lab, c := cl.lab, cl.c
				rx := lab.receiver()
				rx.holdApply = true
				w, a := cl.loop(rx)
				defer a.stop()
				a.trigger <- struct{}{}
				awaitClosed(t, rx.reached, "the held shaping write")
				undo := e.apply(cl)
				edited := lab.content(t.Context())

				close(rx.resume)
				res := w.await(t, intentDeadline, "the held shaping write")
				require.ErrorIs(t, res.err, ovn.ErrNLBParentChanged)
				assert.True(t, strings.HasSuffix(res.err.Error(), ": "+e.guard), "the refusal names the %s: %v", e.guard, res.err)
				assert.Empty(t, lab.content(t.Context()).changes(edited), "the refused write changed nothing")
				for _, r := range lab.vipRouteRows(c) {
					assert.Empty(t, r["external_ids"].(ovsdb.OvsMap).GoMap["spinifex:nlb_scope"], "no owned route to the VIP")
				}

				retry := w.await(t, nextPassDeadline, "the retry after the incomplete pass")
				if e.retry != "" {
					require.ErrorIs(t, retry.err, reconcile.ErrNLBEvidence)
					assert.ErrorContains(t, retry.err, e.retry)
					assert.Equal(t, 1, rx.applied(), "the retry submits nothing")
					assert.Empty(t, lab.content(t.Context()).changes(edited), "the retry changed nothing")
					undo()
					lab.requireClosedVIP(c)
					return
				}
				require.NoError(t, retry.err)
				assert.Equal(t, 2, rx.applied(), "the retry compares the new attachment and writes")
				written := lab.requireWritten(rx.NLBWriter, c, retry.grant, lab.policyBackend())
				if policyOnTopology {
					lab.requirePolicy(rx.NLBWriter, written, c, cl.pl)
				}
				lab.requireClosedVIP(c)
				undo()
			})
		}
	}
}
