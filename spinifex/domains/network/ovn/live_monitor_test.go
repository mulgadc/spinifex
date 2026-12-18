package ovn_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/ovntest"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
)

// requireMonitorSeesWholeTransaction writes one transaction that sets
// Logical_Switch_Port.peer, which nbdb does not model, together with modelled
// columns and rows. The ordinary cache must show all of the modelled changes.
func requireMonitorSeesWholeTransaction(t *testing.T, ctx context.Context, endpoint string, cli *ovn.LiveClient, prefix string) {
	t.Helper()
	clientModel, err := nbdb.FullDatabaseModel()
	require.NoError(t, err)
	raw, err := client.NewOVSDBClient(clientModel, client.WithEndpoint(endpoint))
	require.NoError(t, err)
	require.NoError(t, raw.Connect(ctx))
	t.Cleanup(raw.Close)

	routerName, switchName, portName := prefix+"lr", prefix+"ls", prefix+"lsp"
	require.NoError(t, cli.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: routerName}))
	lr, err := cli.GetLogicalRouter(ctx, routerName)
	require.NoError(t, err)
	require.NoError(t, cli.CreateLogicalSwitch(ctx, &nbdb.LogicalSwitch{Name: switchName}))
	require.NoError(t, cli.CreateLogicalSwitchPort(ctx, switchName, &nbdb.LogicalSwitchPort{Name: portName}))
	lsp, err := cli.GetLogicalSwitchPort(ctx, portName)
	require.NoError(t, err)

	byUUID := func(uuid string) []ovsdb.Condition {
		return []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: uuid}}}
	}
	ops := []ovsdb.Operation{
		{Op: ovsdb.OperationUpdate, Table: "Logical_Switch_Port", Where: byUUID(lsp.UUID), Row: ovsdb.Row{
			"peer":    prefix + "peer",
			"options": ovsdb.OvsMap{GoMap: map[any]any{"requested-chassis": "chassis-a"}},
		}},
		{Op: ovsdb.OperationInsert, Table: "Logical_Switch", Row: ovsdb.Row{"name": prefix + "ls2"}},
		{Op: ovsdb.OperationInsert, Table: "Logical_Router_Static_Route", UUIDName: "route", Row: ovsdb.Row{
			"ip_prefix": "10.99.0.0/24", "nexthop": "10.4.0.1",
		}},
		{Op: ovsdb.OperationMutate, Table: "Logical_Router", Where: byUUID(lr.UUID), Mutations: []ovsdb.Mutation{{
			Column: "static_routes", Mutator: ovsdb.MutateOperationInsert,
			Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: "route"}}},
		}}},
	}
	results, err := raw.Transact(ctx, ops...)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(results, ops)
	}
	require.NoError(t, err)
	routeUUID := results[2].UUID.GoUUID

	require.Eventually(t, func() bool {
		got, err := cli.GetLogicalRouter(ctx, routerName)
		return err == nil && len(got.StaticRoutes) == 1 && got.StaticRoutes[0] == routeUUID
	}, 5*time.Second, 20*time.Millisecond, "the router update of the transaction did not reach the cache")
	gotPort, err := cli.GetLogicalSwitchPort(ctx, portName)
	require.NoError(t, err)
	require.Equal(t, "chassis-a", gotPort.Options["requested-chassis"])
	gotSwitch, err := cli.GetLogicalSwitch(ctx, prefix+"ls2")
	require.NoError(t, err)
	require.NotNil(t, gotSwitch)
	routes, err := cli.ListStaticRoutes(ctx, routerName)
	require.NoError(t, err)
	require.Len(t, routes, 1)
	require.Equal(t, "10.99.0.0/24", routes[0].IPPrefix)
}

// The in-process server of the 25.03 schema holds columns that the 24.03
// model lacks, so CI covers the monitor as well as the lab server does.
func TestLiveClientMonitorKeepsUnmodelledColumnUpdates(t *testing.T) {
	schema := ovntest.ReadSchema(t, filepath.Join("testdata", "ovn-nb-25.03.0.ovsschema"))
	nb := ovntest.StartNBWithSchema(t, schema)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cli := ovn.NewLiveClient(nb.Endpoint)
	require.NoError(t, cli.Connect(ctx))
	t.Cleanup(cli.Close)
	requireMonitorSeesWholeTransaction(t, ctx, nb.Endpoint, cli, "mon-")
}
