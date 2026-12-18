package ovn_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/stretchr/testify/require"
)

// monitorLabEnv names a lab OVN Northbound server of release 25.03 or later.
const monitorLabEnv = "SPINIFEX_OVN_LAB_NB"

// A real ovsdb-server sends every server column of a monitored table unless
// the monitor names the columns.
func TestLiveClientLabMonitorKeepsUnmodelledColumnUpdates(t *testing.T) {
	endpoint := os.Getenv(monitorLabEnv)
	if endpoint == "" {
		t.Skip(monitorLabEnv + " names a lab OVN Northbound server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cli := ovn.NewLiveClient(endpoint)
	require.NoError(t, cli.Connect(ctx))
	t.Cleanup(cli.Close)
	requireMonitorSeesWholeTransaction(t, ctx, endpoint, cli, "mon-"+time.Now().Format("150405.000000")+"-")
}
