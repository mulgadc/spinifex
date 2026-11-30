//test:in-package — asserts the unexported guardedOps composition and reads through the writer's client.
package ovn

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/database/inmemory"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/ovn-kubernetes/libovsdb/server"
	"github.com/stretchr/testify/require"
)

// startNLBTestNB serves the pinned OVN 24.03.6 Northbound schema from libovsdb's
// in-memory server. That server does not qualify wait timeouts; only the lab
// server tests do.
func startNLBTestNB(t *testing.T) string {
	t.Helper()
	clientModel, err := NLBDatabaseModel()
	require.NoError(t, err)
	raw, err := os.ReadFile(filepath.Join("testdata", "ovn-nb-24.03.6.ovsschema"))
	require.NoError(t, err)
	var schema ovsdb.DatabaseSchema
	require.NoError(t, json.Unmarshal(raw, &schema))
	dbModel, errs := model.NewDatabaseModel(schema, clientModel)
	require.Empty(t, errs)
	srv, err := server.NewOvsdbServer(inmemory.NewDatabase(map[string]model.ClientDBModel{"OVN_Northbound": clientModel}, nil), nil, dbModel)
	require.NoError(t, err)

	//nolint:usetesting // t.TempDir() yields a path too long for the unix socket.
	dir, err := os.MkdirTemp("", "nlbnb")
	require.NoError(t, err)
	sock := filepath.Join(dir, "nb.sock")
	go func() { _ = srv.Serve("unix", sock) }()
	t.Cleanup(func() {
		srv.Close()
		_ = os.RemoveAll(dir)
	})
	require.Eventually(t, srv.Ready, 2*time.Second, 5*time.Millisecond)
	return "unix:" + sock
}

func connectNLBTestWriter(t *testing.T) (*NLBWriter, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	w, err := ConnectNLBWriter(ctx, startNLBTestNB(t))
	require.NoError(t, err)
	t.Cleanup(w.Close)
	return w, ctx
}

func nlbTestTCP() *string { s := "tcp"; return &s }

// requireWait checks that op waits, with a zero timeout and ==, on exactly the
// row uuid of table and compares exactly cols.
func requireWait(t *testing.T, op ovsdb.Operation, table, uuid string, cols ...string) {
	t.Helper()
	require.Equal(t, ovsdb.OperationWait, op.Op)
	require.Equal(t, table, op.Table)
	require.Equal(t, []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: uuid}}}, op.Where)
	require.Equal(t, string(ovsdb.WaitConditionEqual), op.Until)
	require.NotNil(t, op.Timeout)
	require.Zero(t, *op.Timeout)
	got := slices.Clone(op.Columns)
	slices.Sort(got)
	want := slices.Clone(cols)
	slices.Sort(want)
	require.Equal(t, want, got)
	require.Len(t, op.Rows, 1)
	require.ElementsMatch(t, cols, slices.Collect(maps.Keys(op.Rows[0])), "the wait row carries exactly the compared columns")
}

// witnessCols are the service router columns that every write compares.
var witnessCols = []string{"name", "external_ids", "load_balancer", "ports", "static_routes"}

// nlbTestTopology is a closed topology with one return route.
func nlbTestTopology() NLBTopology {
	tags := map[string]string{"scope": "s"}
	gc := func(port string) *nbdb.GatewayChassis {
		return &nbdb.GatewayChassis{Name: port + "-ch1", ChassisName: "ch1", Priority: 20, ExternalIDs: tags}
	}
	rp := func(name, net string, gw bool) NLBRouterPort {
		p := NLBRouterPort{Port: nbdb.LogicalRouterPort{Name: name, MAC: "0a:00:00:00:00:01", Networks: []string{net}, ExternalIDs: tags}}
		if gw {
			p.Gateway = gc(name)
		}
		return p
	}
	sp := func(rp string) nbdb.LogicalSwitchPort {
		return nbdb.LogicalSwitchPort{Name: "lsp-" + rp, Type: "router", Addresses: []string{"router"},
			Options: map[string]string{"router-port": rp}, ExternalIDs: tags}
	}
	return NLBTopology{
		Transit:      nbdb.LogicalSwitch{Name: "s-transit", ExternalIDs: tags},
		TransitPorts: []nbdb.LogicalSwitchPort{sp("s-ten"), sp("s-svc")},
		TenantPort:   rp("s-ten", "169.254.0.1/30", true),
		ServicePorts: []NLBRouterPort{rp("s-svc", "169.254.0.2/30", true), rp("s-tgt", "10.0.1.250/24", false)},
		TargetPort:   sp("s-tgt"),
		Routes:       []nbdb.LogicalRouterStaticRoute{{IPPrefix: "10.0.0.0/24", Nexthop: "169.254.0.1", ExternalIDs: tags}},
	}
}

func TestNLBWriterGuardedOps_Composition(t *testing.T) {
	w, _ := connectNLBTestWriter(t)
	router := NLBRouter{UUID: "11111111-1111-1111-1111-111111111111", Name: "nlb-svc",
		LoadBalancer: []string{"22222222-2222-2222-2222-222222222222"}, ExternalIDs: map[string]string{"k": "old"}}
	stamp := map[string]string{"k": "new"}
	effect := NLBLoadBalancer{Name: "nlb-svc", Vips: map[string]string{"10.0.0.9:80": "10.0.1.5:8080"},
		Protocol: nlbTestTCP(), ExternalIDs: map[string]string{"scope": "s", "digest": "d2"}}

	t.Run("update guards the router then the owned load balancer before any effect", func(t *testing.T) {
		cur := &NLBLoadBalancer{UUID: router.LoadBalancer[0], Name: "nlb-svc", Vips: map[string]string{"10.0.0.9:80": "10.0.1.4:8080"},
			Protocol: nlbTestTCP(), ExternalIDs: map[string]string{"scope": "s", "digest": "d1"}}
		ops, err := w.guardedOps(NLBWrite{Router: router, Stamp: stamp, Current: cur, Effect: effect})
		require.NoError(t, err)
		require.Len(t, ops, 4)
		requireWait(t, ops[0], "Logical_Router", router.UUID, witnessCols...)
		requireWait(t, ops[1], "Load_Balancer", cur.UUID, "vips", "protocol", "external_ids")
		require.Equal(t, ovsdb.OperationUpdate, ops[2].Op)
		require.Equal(t, "Load_Balancer", ops[2].Table)
		require.Equal(t, ops[1].Where, ops[2].Where)
		require.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"10.0.0.9:80": "10.0.1.5:8080"}}, ops[2].Row["vips"])
		require.Equal(t, ovsdb.OperationUpdate, ops[3].Op)
		require.Equal(t, "Logical_Router", ops[3].Table)
		require.Equal(t, ops[0].Where, ops[3].Where)
		require.Equal(t, ovsdb.Row{"external_ids": ovsdb.OvsMap{GoMap: map[any]any{"k": "new"}}}, ops[3].Row)
	})

	t.Run("create guards the router, then inserts, attaches and stamps", func(t *testing.T) {
		seed := router
		seed.LoadBalancer = nil
		ops, err := w.guardedOps(NLBWrite{Router: seed, Stamp: stamp, Effect: effect})
		require.NoError(t, err)
		require.Len(t, ops, 4)
		requireWait(t, ops[0], "Logical_Router", router.UUID, witnessCols...)
		require.Equal(t, ovsdb.OperationInsert, ops[1].Op)
		require.Equal(t, "Load_Balancer", ops[1].Table)
		require.Equal(t, nlbEffectNamedUUID, ops[1].UUIDName)
		require.Equal(t, ovsdb.OperationMutate, ops[2].Op)
		require.Equal(t, ops[0].Where, ops[2].Where)
		require.Equal(t, []ovsdb.Mutation{{Column: "load_balancer", Mutator: ovsdb.MutateOperationInsert,
			Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: nlbEffectNamedUUID}}}}}, ops[2].Mutations)
		require.Equal(t, ovsdb.OperationUpdate, ops[3].Op)
		require.Equal(t, ops[0].Where, ops[3].Where)
	})

	t.Run("topology guards both parents before any effect and attaches exact elements", func(t *testing.T) {
		seed := router
		seed.LoadBalancer = nil
		tenant := &NLBRouter{UUID: "55555555-5555-5555-5555-555555555555", Name: "vpc-r", Ports: []string{"66666666-6666-6666-6666-666666666666"},
			ExternalIDs: map[string]string{"spinifex:vpc_id": "vpc-1"}}
		target := &nbdb.LogicalSwitch{UUID: "77777777-7777-7777-7777-777777777777", Name: "subnet-s", Ports: []string{"88888888-8888-8888-8888-888888888888"},
			ExternalIDs: map[string]string{"spinifex:subnet_id": "subnet-1"}}
		topo := nlbTestTopology()
		wr := NLBWrite{Router: seed, Stamp: stamp, Effect: effect, Topology: &topo, TenantRouter: tenant, TargetSwitch: target}
		ops, err := w.guardedOps(wr)
		require.NoError(t, err)
		require.Equal(t, nlbLayout{parents: 2, absent: 1}, guardLayout(wr))

		requireWait(t, ops[0], "Logical_Router", seed.UUID, witnessCols...)
		requireWait(t, ops[1], "Logical_Router", tenant.UUID, "name", "external_ids", "ports")
		requireWait(t, ops[2], "Logical_Switch", target.UUID, "name", "external_ids", "ports")
		free := ops[3]
		require.Equal(t, ovsdb.OperationWait, free.Op)
		require.Equal(t, "Logical_Switch", free.Table)
		require.Equal(t, []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: "s-transit"}}, free.Where)
		require.Equal(t, string(ovsdb.WaitConditionNotEqual), free.Until)
		require.NotNil(t, free.Timeout)
		require.Zero(t, *free.Timeout)
		require.Equal(t, []string{"name"}, free.Columns)
		require.Equal(t, []ovsdb.Row{{"name": "s-transit"}}, free.Rows, "the wait fails while any row holds the transit name")
		for _, op := range ops[4:] {
			require.NotEqual(t, ovsdb.OperationWait, op.Op, "no guard follows an effect")
		}
		inserted := map[string]int{}
		for _, op := range ops {
			if op.Op == ovsdb.OperationInsert {
				inserted[op.Table]++
			}
		}
		require.Equal(t, map[string]int{"Load_Balancer": 1, "Gateway_Chassis": 2, "Logical_Router_Port": 3,
			"Logical_Switch_Port": 3, "Logical_Switch": 1, "Logical_Router_Static_Route": 1}, inserted)

		mutates := map[string][]ovsdb.Mutation{}
		for _, op := range ops {
			if op.Op == ovsdb.OperationMutate {
				mutates[op.Where[0].Value.(ovsdb.UUID).GoUUID] = op.Mutations
			}
		}
		require.Len(t, mutates, 3)
		for _, id := range []string{tenant.UUID, target.UUID} {
			require.Len(t, mutates[id], 1)
			require.Equal(t, "ports", mutates[id][0].Column)
			require.Equal(t, ovsdb.MutateOperationInsert, mutates[id][0].Mutator)
			require.Len(t, mutates[id][0].Value.(ovsdb.OvsSet).GoSet, 1, "a parent gains exactly one element")
		}
		cols := []string{}
		for _, m := range mutates[seed.UUID] {
			require.Equal(t, ovsdb.MutateOperationInsert, m.Mutator)
			cols = append(cols, m.Column)
		}
		require.ElementsMatch(t, []string{"load_balancer", "ports", "static_routes"}, cols)

		last := ops[len(ops)-1]
		require.Equal(t, ovsdb.OperationUpdate, last.Op)
		require.Equal(t, ops[0].Where, last.Where)
		require.Equal(t, ovsdb.Row{"external_ids": ovsdb.OvsMap{GoMap: map[any]any{"k": "new"}}}, last.Row)

		_, err = w.guardedOps(NLBWrite{Router: seed, Stamp: stamp, Effect: effect, Topology: &topo, TenantRouter: tenant})
		require.ErrorContains(t, err, "needs the tenant router and target switch")
	})

	t.Run("refuses an incomplete write before any operation", func(t *testing.T) {
		_, err := w.guardedOps(NLBWrite{Router: NLBRouter{Name: "nlb-svc"}, Stamp: stamp, Effect: effect})
		require.ErrorContains(t, err, "needs the router UUID and a stamp")
		_, err = w.guardedOps(NLBWrite{Router: router, Effect: effect})
		require.ErrorContains(t, err, "needs the router UUID and a stamp")
		other := &NLBLoadBalancer{UUID: "33333333-3333-3333-3333-333333333333"}
		_, err = w.guardedOps(NLBWrite{Router: router, Stamp: stamp, Current: other, Effect: effect})
		require.ErrorContains(t, err, "not attached to the router")
	})
}

// The reads decode the model rows, and a current create then update keep one
// load balancer. Refusal of a changed row is shown only on the lab server.
func TestNLBWriterAppliesAndReads(t *testing.T) {
	w, ctx := connectNLBTestWriter(t)
	seed := &NLBRouter{UUID: "seed", Name: "nlb-svc", ExternalIDs: map[string]string{"gen": "0"}}
	ops, err := w.client.Create(seed)
	require.NoError(t, err)
	res, err := w.client.Transact(ctx, ops...)
	require.NoError(t, err)
	_, err = ovsdb.CheckOperationResults(res, ops)
	require.NoError(t, err)
	routerUUID := res[0].UUID.GoUUID

	missing, err := w.ReadRouter(ctx, "44444444-4444-4444-4444-444444444444")
	require.NoError(t, err)
	require.Nil(t, missing)
	named, err := w.ReadRouters(ctx, "nlb-svc")
	require.NoError(t, err)
	require.Len(t, named, 1)
	require.Equal(t, routerUUID, named[0].UUID)
	require.Equal(t, map[string]string{"gen": "0"}, named[0].ExternalIDs)

	effect := NLBLoadBalancer{Name: "nlb-svc", Vips: map[string]string{"10.0.0.9:80": "10.0.1.4:8080"},
		Protocol: nlbTestTCP(), ExternalIDs: map[string]string{"scope": "s", "digest": "d1"}}
	lbUUID, err := w.Apply(ctx, NLBWrite{Router: named[0], Stamp: map[string]string{"gen": "1"}, Effect: effect})
	require.NoError(t, err)
	require.NotEmpty(t, lbUUID)

	router, err := w.ReadRouter(ctx, routerUUID)
	require.NoError(t, err)
	require.Equal(t, []string{lbUUID}, router.LoadBalancer)
	require.Equal(t, map[string]string{"gen": "1"}, router.ExternalIDs)
	owned, err := w.ReadLoadBalancers(ctx, "scope", "s")
	require.NoError(t, err)
	require.Len(t, owned, 1)
	require.Equal(t, lbUUID, owned[0].UUID)
	require.Equal(t, effect.Vips, owned[0].Vips)
	require.Equal(t, "tcp", *owned[0].Protocol)

	effect.Vips = map[string]string{}
	effect.ExternalIDs = map[string]string{"scope": "s", "digest": "d2"}
	got, err := w.Apply(ctx, NLBWrite{Router: *router, Stamp: map[string]string{"gen": "2"}, Current: &owned[0], Effect: effect})
	require.NoError(t, err)
	require.Equal(t, lbUUID, got)
	owned, err = w.ReadLoadBalancers(ctx, "scope", "s")
	require.NoError(t, err)
	require.Len(t, owned, 1)
	require.Equal(t, lbUUID, owned[0].UUID)
	require.Empty(t, owned[0].Vips)
	require.Equal(t, "d2", owned[0].ExternalIDs["digest"])
	none, err := w.ReadLoadBalancers(ctx, "scope", "other")
	require.NoError(t, err)
	require.Empty(t, none)
}

// A topology write creates the owned graph and attaches it to the witness and
// both parents, and ReadGraph returns exactly the scope's rows.
func TestNLBWriterAppliesAndReadsTopology(t *testing.T) {
	w, ctx := connectNLBTestWriter(t)
	create := func(m model.Model) string {
		ops, err := w.client.Create(m)
		require.NoError(t, err)
		res, err := w.client.Transact(ctx, ops...)
		require.NoError(t, err)
		_, err = ovsdb.CheckOperationResults(res, ops)
		require.NoError(t, err)
		return res[0].UUID.GoUUID
	}
	witness := create(&NLBRouter{Name: "s", ExternalIDs: map[string]string{"gen": "0"}})
	tenantID := create(&NLBRouter{Name: "vpc-r", ExternalIDs: map[string]string{"spinifex:vpc_id": "vpc-1"}})
	targetID := create(&nbdb.LogicalSwitch{Name: "subnet-s", ExternalIDs: map[string]string{"spinifex:subnet_id": "subnet-1"}})
	create(&nbdb.LogicalSwitch{Name: "unrelated", ExternalIDs: map[string]string{"scope": "other"}})

	empty, err := w.ReadGraph(ctx, "scope", "s")
	require.NoError(t, err)
	require.True(t, empty.Empty())
	switches, err := w.ReadSwitches(ctx, "subnet-s")
	require.NoError(t, err)
	require.Len(t, switches, 1)
	require.Equal(t, targetID, switches[0].UUID)

	svc, err := w.ReadRouter(ctx, witness)
	require.NoError(t, err)
	tenant, err := w.ReadRouter(ctx, tenantID)
	require.NoError(t, err)
	topo := nlbTestTopology()
	effect := NLBLoadBalancer{Name: "s", Vips: map[string]string{"10.0.0.9:80": "10.0.1.4:8080"},
		Protocol: nlbTestTCP(), ExternalIDs: map[string]string{"scope": "s"}}
	_, err = w.Apply(ctx, NLBWrite{Router: *svc, Stamp: map[string]string{"gen": "1"}, Effect: effect,
		Topology: &topo, TenantRouter: tenant, TargetSwitch: &switches[0]})
	require.NoError(t, err)

	g, err := w.ReadGraph(ctx, "scope", "s")
	require.NoError(t, err)
	require.Len(t, g.Switches, 1)
	require.Len(t, g.SwitchPorts, 3)
	require.Len(t, g.RouterPorts, 3)
	require.Len(t, g.Gateways, 2)
	require.Len(t, g.StaticRoutes, 1)
	require.Len(t, g.Switches[0].Ports, 2)
	byName := map[string]string{}
	for _, p := range g.RouterPorts {
		byName[p.Name] = p.UUID
	}
	for _, p := range g.SwitchPorts {
		byName[p.Name] = p.UUID
	}

	svc, err = w.ReadRouter(ctx, witness)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{byName["s-svc"], byName["s-tgt"]}, svc.Ports)
	require.Equal(t, []string{g.StaticRoutes[0].UUID}, svc.StaticRoutes)
	require.Len(t, svc.LoadBalancer, 1)
	tenant, err = w.ReadRouter(ctx, tenantID)
	require.NoError(t, err)
	require.Equal(t, []string{byName["s-ten"]}, tenant.Ports)
	switches, err = w.ReadSwitches(ctx, "subnet-s")
	require.NoError(t, err)
	require.Equal(t, []string{byName["lsp-s-tgt"]}, switches[0].Ports)
	other, err := w.ReadGraph(ctx, "scope", "other")
	require.NoError(t, err)
	require.Len(t, other.Switches, 1)
	require.Empty(t, other.Switches[0].Ports)
}
