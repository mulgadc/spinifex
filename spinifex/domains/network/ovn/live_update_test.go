package ovn

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/ovntest"
)

// A whole-row port update from a stale copy must not write back the columns
// that OVN daemons own, such as the hosting chassis that northd records.
func TestPortUpdateKeepsDaemonOwnedColumns(t *testing.T) {
	nb := ovntest.StartNB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cli := NewLiveClient(nb.Endpoint)
	require.NoError(t, cli.Connect(ctx))
	t.Cleanup(cli.Close)

	require.NoError(t, cli.CreateLogicalRouter(ctx, &nbdb.LogicalRouter{Name: "lr-upd"}))
	require.NoError(t, cli.CreateLogicalRouterPort(ctx, "lr-upd", &nbdb.LogicalRouterPort{
		Name: "lrp-upd", MAC: "02:00:00:00:00:10", Networks: []string{"192.0.2.1/24"},
	}))
	require.NoError(t, cli.CreateLogicalSwitch(ctx, &nbdb.LogicalSwitch{Name: "ls-upd"}))
	require.NoError(t, cli.CreateLogicalSwitchPort(ctx, "ls-upd", &nbdb.LogicalSwitchPort{
		Name: "lsp-upd", Addresses: []string{"dynamic"},
	}))

	staleLRP, err := cli.GetLogicalRouterPort(ctx, "lrp-upd")
	require.NoError(t, err)
	staleLSP, err := cli.GetLogicalSwitchPort(ctx, "lsp-upd")
	require.NoError(t, err)

	daemonLRP := nbdb.LogicalRouterPort{UUID: staleLRP.UUID, Status: map[string]string{"hosting-chassis": "chassis-b"}}
	lrpOps, err := cli.client.Where(&daemonLRP).Update(&daemonLRP, &daemonLRP.Status)
	require.NoError(t, err)
	daemonAddr := "02:00:00:00:00:20 192.0.2.20"
	daemonLSP := nbdb.LogicalSwitchPort{UUID: staleLSP.UUID, DynamicAddresses: &daemonAddr}
	lspOps, err := cli.client.Where(&daemonLSP).Update(&daemonLSP, &daemonLSP.DynamicAddresses)
	require.NoError(t, err)
	require.NoError(t, cli.transactOps(ctx, append(lrpOps, lspOps...)))

	staleAddr := "02:00:00:00:00:21 192.0.2.21"
	staleLRP.Status = map[string]string{"hosting-chassis": "chassis-a"}
	staleLRP.Options = map[string]string{"gateway_mtu": "1400"}
	staleLSP.DynamicAddresses = &staleAddr
	staleLSP.Options = map[string]string{"nat-addresses": "router"}
	parent, tag := "lsp-parent", 7
	staleLSP.ParentName, staleLSP.TagRequest = &parent, &tag
	require.NoError(t, cli.UpdateLogicalRouterPort(ctx, staleLRP))
	require.NoError(t, cli.UpdateLogicalSwitchPort(ctx, staleLSP))

	require.Eventually(t, func() bool {
		lrp, err := cli.GetLogicalRouterPort(ctx, "lrp-upd")
		if err != nil || lrp.Options["gateway_mtu"] != "1400" {
			return false
		}
		lsp, err := cli.GetLogicalSwitchPort(ctx, "lsp-upd")
		return err == nil && lsp.Options["nat-addresses"] == "router"
	}, 5*time.Second, 20*time.Millisecond, "the port updates did not reach the cache")
	lrp, err := cli.GetLogicalRouterPort(ctx, "lrp-upd")
	require.NoError(t, err)
	require.Equal(t, "chassis-b", lrp.Status["hosting-chassis"])
	lsp, err := cli.GetLogicalSwitchPort(ctx, "lsp-upd")
	require.NoError(t, err)
	require.NotNil(t, lsp.DynamicAddresses)
	require.Equal(t, daemonAddr, *lsp.DynamicAddresses)
	require.NotNil(t, lsp.ParentName)
	require.Equal(t, parent, *lsp.ParentName)
	require.NotNil(t, lsp.TagRequest)
	require.Equal(t, tag, *lsp.TagRequest)
}
