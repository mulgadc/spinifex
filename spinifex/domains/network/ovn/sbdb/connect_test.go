package sbdb_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/ovntest"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/sbdb"
)

// serviceMonitorColumns names the model columns, so the server sends no column
// that a newer schema adds and the model lacks.
func serviceMonitorColumns(t *testing.T) []string {
	t.Helper()
	dbModel, err := sbdb.FullDatabaseModel()
	require.NoError(t, err)
	var columns []string
	for f := range dbModel.Types()[sbdb.ServiceMonitorTable].Elem().Fields() {
		if c := f.Tag.Get("ovsdb"); c != "" && c != "_uuid" {
			columns = append(columns, c)
		}
	}
	slices.Sort(columns)
	return columns
}

// The model connects to the Southbound server of each supported OVN release
// and reads the Service_Monitor rows that ovn-northd writes there.
func TestSBModelReadsServiceMonitorOnSupportedSchemas(t *testing.T) {
	for _, file := range []string{"ovn-sb-24.03.6.ovsschema", "ovn-sb-25.03.0.ovsschema", "ovn-sb-26.03.3.ovsschema"} {
		t.Run(file, func(t *testing.T) {
			schema := ovntest.ReadSchema(t, filepath.Join("..", "testdata", file))
			srv := ovntest.StartSBWithSchema(t, schema)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			t.Cleanup(cancel)

			dbModel, err := sbdb.FullDatabaseModel()
			require.NoError(t, err)
			cli, err := client.NewOVSDBClient(dbModel, client.WithEndpoint(srv.Endpoint))
			require.NoError(t, err)
			require.NoError(t, cli.Connect(ctx))
			t.Cleanup(cli.Close)
			monitor := cli.NewMonitor()
			monitor.Tables = []client.TableMonitor{{Table: sbdb.ServiceMonitorTable, Fields: serviceMonitorColumns(t)}}
			_, err = cli.Monitor(ctx, monitor)
			require.NoError(t, err)

			row := ovsdb.Row{
				"ip": "10.0.1.20", "port": 8080, "logical_port": "eni-target",
				"protocol": ovsdb.OvsSet{GoSet: []any{"tcp"}}, "status": ovsdb.OvsSet{GoSet: []any{"online"}},
				"src_ip": "10.0.1.2", "src_mac": "0a:00:00:00:00:01", "chassis_name": "host-a",
			}
			if _, ok := schema.Tables[sbdb.ServiceMonitorTable].Columns["type"]; ok {
				row["type"] = ovsdb.OvsSet{GoSet: []any{"load-balancer"}}
			}
			ops := []ovsdb.Operation{{Op: ovsdb.OperationInsert, Table: sbdb.ServiceMonitorTable, Row: row}}
			results, err := cli.Transact(ctx, ops...)
			if err == nil {
				_, err = ovsdb.CheckOperationResults(results, ops)
			}
			require.NoError(t, err)

			var got []sbdb.ServiceMonitor
			require.Eventually(t, func() bool {
				got = nil
				return cli.List(ctx, &got) == nil && len(got) == 1
			}, 5*time.Second, 10*time.Millisecond)
			assert.Equal(t, "10.0.1.20", got[0].IP)
			assert.Equal(t, 8080, got[0].Port)
			assert.Equal(t, "eni-target", got[0].LogicalPort)
			require.NotNil(t, got[0].Status)
			assert.Equal(t, sbdb.ServiceMonitorStatusOnline, *got[0].Status)
		})
	}
}
