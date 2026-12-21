package ovn_test

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/ovntest"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/sbdb"
)

// insertSBRows runs ops on the Southbound server through a raw client.
func insertSBRows(t *testing.T, endpoint string, ops []ovsdb.Operation) {
	t.Helper()
	dbModel, err := sbdb.FullDatabaseModel()
	require.NoError(t, err)
	raw, err := client.NewOVSDBClient(dbModel, client.WithEndpoint(endpoint))
	require.NoError(t, err)
	require.NoError(t, raw.Connect(t.Context()))
	t.Cleanup(raw.Close)
	results, err := raw.Transact(t.Context(), ops...)
	require.NoError(t, err)
	_, err = ovsdb.CheckOperationResults(results, ops)
	require.NoError(t, err)
}

func TestSBClientReadsServiceMonitorsOnSupportedSchemas(t *testing.T) {
	for _, file := range []string{"ovn-sb-24.03.6.ovsschema", "ovn-sb-26.03.3.ovsschema"} {
		t.Run(file, func(t *testing.T) {
			schema := ovntest.ReadSchema(t, filepath.Join("testdata", file))
			srv := ovntest.StartSBWithSchema(t, schema)
			cli := ovn.NewSBClient(srv.Endpoint)
			require.False(t, cli.Connected())
			_, err := cli.ServiceMonitors(t.Context())
			require.Error(t, err)

			var changes atomic.Int32
			cli.SetOnChange(func() { changes.Add(1) })
			require.NoError(t, cli.Connect(t.Context()))
			t.Cleanup(cli.Close)
			require.True(t, cli.Connected())

			row := ovsdb.Row{
				"ip": "10.0.1.20", "port": 8080, "logical_port": "eni-target",
				"protocol": ovsdb.OvsSet{GoSet: []any{"tcp"}}, "status": ovsdb.OvsSet{GoSet: []any{"offline"}},
				"src_ip": "10.0.1.2", "src_mac": "0a:00:00:00:00:01", "chassis_name": "host-a",
			}
			if _, ok := schema.Tables[sbdb.ServiceMonitorTable].Columns["type"]; ok {
				row["type"] = ovsdb.OvsSet{GoSet: []any{"load-balancer"}}
			}
			ops := []ovsdb.Operation{{Op: ovsdb.OperationInsert, Table: sbdb.ServiceMonitorTable, Row: row}}
			insertSBRows(t, srv.Endpoint, ops)

			var got []sbdb.ServiceMonitor
			require.Eventually(t, func() bool {
				got, err = cli.ServiceMonitors(t.Context())
				return err == nil && len(got) == 1
			}, 5*time.Second, 10*time.Millisecond)
			assert.Equal(t, "10.0.1.20", got[0].IP)
			require.NotNil(t, got[0].Status)
			assert.Equal(t, sbdb.ServiceMonitorStatusOffline, *got[0].Status)
			require.Eventually(t, func() bool { return changes.Load() > 0 }, 5*time.Second, 10*time.Millisecond)
		})
	}
}
