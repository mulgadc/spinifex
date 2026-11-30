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

	"github.com/ovn-kubernetes/libovsdb/database/inmemory"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/ovn-kubernetes/libovsdb/server"
	"github.com/stretchr/testify/require"
)

// nlbTestSchema has only the columns of the two tables that the NLB model maps,
// with the column types of the OVN Northbound schema.
const nlbTestSchema = `{
  "name": "OVN_Northbound",
  "version": "7.3.0",
  "tables": {
    "Logical_Router": {
      "columns": {
        "name": {"type": "string"},
        "load_balancer": {"type": {"key": {"type": "uuid", "refTable": "Load_Balancer", "refType": "weak"},
          "min": 0, "max": "unlimited"}},
        "external_ids": {"type": {"key": "string", "value": "string", "min": 0, "max": "unlimited"}}
      },
      "isRoot": true
    },
    "Load_Balancer": {
      "columns": {
        "name": {"type": "string"},
        "vips": {"type": {"key": "string", "value": "string", "min": 0, "max": "unlimited"}},
        "protocol": {"type": {"key": {"type": "string", "enum": ["set", ["tcp", "udp", "sctp"]]}, "min": 0, "max": 1}},
        "external_ids": {"type": {"key": "string", "value": "string", "min": 0, "max": "unlimited"}}
      },
      "isRoot": true
    }
  }
}`

// startNLBTestNB serves nlbTestSchema from libovsdb's in-memory server. That
// server does not qualify wait timeouts; only the lab server tests do.
func startNLBTestNB(t *testing.T) string {
	t.Helper()
	clientModel, err := NLBDatabaseModel()
	require.NoError(t, err)
	var schema ovsdb.DatabaseSchema
	require.NoError(t, json.Unmarshal([]byte(nlbTestSchema), &schema))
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
		requireWait(t, ops[0], "Logical_Router", router.UUID, "name", "external_ids", "load_balancer")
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
		requireWait(t, ops[0], "Logical_Router", router.UUID, "name", "external_ids", "load_balancer")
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

// The reads decode the two-table rows, and a current create then update keep
// one load balancer. Refusal of a changed row is shown only on the lab server.
func TestNLBWriterAppliesAndReadsOnTheTwoTableModel(t *testing.T) {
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
