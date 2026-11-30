//test:in-package — the topology cases drive the elected writer through the
//package ovnCreateHarness and the lab helpers of the drift write cases.

package elbv2

import (
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawRows selects the rows of table where column equals value, as the server
// encodes them.
func (l *nlbLab) rawRows(table, column string, value any) []ovsdb.Row {
	l.h.t.Helper()
	res := l.must(ovsdb.Operation{Op: ovsdb.OperationSelect, Table: table,
		Where: []ovsdb.Condition{{Column: column, Function: ovsdb.ConditionEqual, Value: value}}})
	return res[0].Rows
}

// rawSet returns the elements of a set column; the server sends one element
// without the set wrapper.
func rawSet(v any) []any {
	switch s := v.(type) {
	case ovsdb.OvsSet:
		return s.GoSet
	case nil:
		return nil
	default:
		return []any{s}
	}
}

// The first elected pass closes the service router's topology. The check reads
// raw Northbound rows by name, so it states the outcome without the writer's model.
func TestOVNFixtureDriftWrite_FirstPassClosesTheServiceTopology(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	_, src, c := h.writeFixture()
	lab.seed(c)
	mapped := lab.rawRows("Logical_Switch_Port", "name", lab.mapped)
	require.Len(t, mapped, 1)
	w, a := h.writerLoop(src, lab.receiver())
	a.trigger <- struct{}{}
	require.NoError(t, w.await(t, intentDeadline, "the first elected pass").err)
	a.stop()

	// The mapped subnet's router port is the ARP publication surface; this stage leaves it as seeded.
	after := lab.rawRows("Logical_Switch_Port", "name", lab.mapped)
	require.Len(t, after, 1)
	assert.Equal(t, mapped[0]["options"], after[0]["options"], "the mapped router port options are unchanged")
	assert.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"router-port": "rtr-" + c.SubnetID, "arp_proxy": "10.81.1.77"}}, after[0]["options"])
	tenant := lab.rawRows("Logical_Router", "name", "vpc-"+c.VpcID)
	require.Len(t, tenant, 1)
	for _, id := range rawSet(tenant[0]["static_routes"]) {
		route := lab.rawRows("Logical_Router_Static_Route", "_uuid", id)
		require.Len(t, route, 1)
		assert.NotContains(t, []any{c.VIP, c.VIP + "/32"}, route[0]["ip_prefix"], "no exact VIP route on the tenant router")
	}

	svc := lab.rawRows("Logical_Router", "name", lab.scope)
	require.Len(t, svc, 1)
	assert.Len(t, rawSet(svc[0]["load_balancer"]), 1, "the scoped load balancer is attached")
	assert.Len(t, rawSet(svc[0]["ports"]), 2, "the service router has its transit and target ports")
	assert.Len(t, rawSet(svc[0]["static_routes"]), 1, "the service router has its return route")

	transit := lab.rawRows("Logical_Switch", "name", lab.scope+"-transit")
	require.Len(t, transit, 1, "the transit switch exists")
	assert.Len(t, rawSet(transit[0]["ports"]), 2)
	for _, port := range []string{lab.scope + "-ten", lab.scope + "-svc"} {
		lrp := lab.rawRows("Logical_Router_Port", "name", port)
		require.Len(t, lrp, 1, "router port %s exists", port)
		gcs := rawSet(lrp[0]["gateway_chassis"])
		require.Len(t, gcs, 1, "%s redirects through one gateway chassis", port)
		gc := lab.rawRows("Gateway_Chassis", "_uuid", gcs[0])
		require.Len(t, gc, 1)
		assert.Equal(t, "nlbfx-gateway-1", gc[0]["chassis_name"])
	}
	target := lab.rawRows("Logical_Switch_Port", "name", "lsp-"+lab.scope+"-tgt")
	require.Len(t, target, 1, "the target switch has the service router's port")
	assert.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"router-port": lab.scope + "-tgt"}}, target[0]["options"], "no arp_proxy")
}

// A shared parent changes after A prepared its write and before it submits.
// The receiver refuses the whole transaction: the witness, the load balancer
// and the scoped topology stay absent and the parent keeps only the edit. The
// incomplete pass retries, reads the parent again and closes the topology.
func TestOVNFixtureDriftWrite_SharedParentChangeAbortsTheWrite(t *testing.T) {
	for _, parent := range []string{"tenant router", "target switch"} {
		t.Run(parent, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			lab := newNLBLab(h)
			_, src, c := h.writeFixture()
			lab.seed(c)
			seeded := lab.state(lab.connect())
			require.Len(t, seeded.Tenant, 1)
			require.Len(t, seeded.Target, 1)

			rxA := lab.receiver()
			rxA.holdApply = true
			wA, a := h.writerLoop(src, rxA)
			a.trigger <- struct{}{}
			awaitClosed(t, rxA.reached, "A's submission")

			var ops []ovsdb.Operation
			if parent == "tenant router" {
				port := &nbdb.LogicalRouterPort{UUID: "edit", Name: "nlbfx-edit-" + lab.scope, MAC: "0a:00:00:00:51:02",
					Networks: []string{"10.81.2.1/24"}}
				ops = lab.create(port)
				ten := &ovn.NLBRouter{UUID: seeded.Tenant[0].UUID}
				m, err := lab.raw.Where(ten).Mutate(ten, model.Mutation{Field: &ten.Ports, Mutator: ovsdb.MutateOperationInsert, Value: []string{"edit"}})
				require.NoError(t, err)
				ops = append(ops, m...)
			} else {
				port := &nbdb.LogicalSwitchPort{UUID: "edit", Name: "nlbfx-edit-" + lab.scope, Addresses: []string{"0a:00:00:00:51:16 10.81.1.22"}}
				ops = lab.create(port)
				sw := &nbdb.LogicalSwitch{UUID: seeded.Target[0].UUID}
				m, err := lab.raw.Where(sw).Mutate(sw, model.Mutation{Field: &sw.Ports, Mutator: ovsdb.MutateOperationInsert, Value: []string{"edit"}})
				require.NoError(t, err)
				ops = append(ops, m...)
			}
			lab.must(ops...)
			edited := lab.state(rxA.NLBWriter)

			close(rxA.resume)
			resA := wA.await(t, intentDeadline, "A's held write")
			require.ErrorIs(t, resA.err, ovn.ErrNLBParentChanged)
			require.NotErrorIs(t, resA.err, ovn.ErrNLBStaleAuthority)
			require.NotErrorIs(t, resA.err, ovn.ErrNLBEffectDrift)
			assert.Equal(t, edited, lab.state(rxA.NLBWriter), "the refused write changed nothing")
			assert.Equal(t, seeded.Routers, edited.Routers, "the witness is unchanged")
			assert.Empty(t, edited.LBs)
			assert.True(t, edited.Graph.Empty(), "no scoped topology row exists")

			retry := wA.await(t, nextPassDeadline, "A's retry after the incomplete pass")
			require.NoError(t, retry.err)
			assert.Equal(t, 2, rxA.applied())
			written := lab.requireWritten(rxA.NLBWriter, c, retry.grant, firstBackends)
			assert.Subset(t, written.Tenant[0].Ports, edited.Tenant[0].Ports, "the tenant router keeps its ports")
			assert.Subset(t, written.Target[0].Ports, edited.Target[0].Ports, "the target switch keeps its ports")
			assert.Len(t, written.Tenant[0].Ports, len(edited.Tenant[0].Ports)+1, "one element added")
			assert.Len(t, written.Target[0].Ports, len(edited.Target[0].Ports)+1, "one element added")
			a.stop()
		})
	}
}

// A foreign row takes the transit switch name after A prepared its write. No
// unique index covers switch names, so only the transaction's absence guard
// refuses it: the witness, the parents and the control rows stay as they were.
func TestOVNFixtureDriftWrite_TakenTransitNameRefusesTheWrite(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	_, src, c := h.writeFixture()
	lab.seed(c)
	seeded := lab.state(lab.connect())

	rxA := lab.receiver()
	rxA.holdApply = true
	wA, a := h.writerLoop(src, rxA)
	a.trigger <- struct{}{}
	awaitClosed(t, rxA.reached, "A's submission")
	lab.must(lab.create(&nbdb.LogicalSwitch{UUID: "foreign", Name: lab.scope + "-transit",
		ExternalIDs: map[string]string{"owner": lab.control}})...)

	close(rxA.resume)
	resA := wA.await(t, intentDeadline, "A's held write")
	require.ErrorIs(t, resA.err, ovn.ErrNLBNameTaken)
	for _, other := range []error{ovn.ErrNLBStaleAuthority, ovn.ErrNLBEffectDrift, ovn.ErrNLBParentChanged, ovn.ErrNLBWriteUnknown} {
		require.NotErrorIs(t, resA.err, other)
	}
	assert.Equal(t, seeded, lab.state(rxA.NLBWriter), "the witness, parents, scoped rows and control rows are unchanged")
	foreign := lab.rawRows("Logical_Switch", "name", lab.scope+"-transit")
	require.Len(t, foreign, 1, "only the foreign row holds the transit name")
	assert.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"owner": lab.control}}, foreign[0]["external_ids"])
	assert.Empty(t, rawSet(foreign[0]["ports"]))

	retry := wA.await(t, nextPassDeadline, "A's retry after the incomplete pass")
	require.ErrorIs(t, retry.err, ovn.ErrNLBNameTaken, "the retry is refused while the name is taken")
	assert.Equal(t, 2, rxA.applied())
	assert.Equal(t, seeded, lab.state(rxA.NLBWriter))
	a.stop()
}
