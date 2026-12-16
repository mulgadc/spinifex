package ovn_test

import (
	"context"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func eniEntryRows(owner, nexthop string) ([]nbdb.LogicalRouterPolicy, []nbdb.LogicalRouterStaticRoute) {
	port := "rtr-subnet-appl"
	ids := map[string]string{ovn.ExternalIDENIRouteVPC: owner, ovn.ExternalIDRole: "eni-entry"}
	noRoute := map[string]string{ovn.ExternalIDENIRouteVPC: owner, ovn.ExternalIDRole: "eni-no-route"}
	policies := []nbdb.LogicalRouterPolicy{{
		Priority: 1250, Match: `outport == "rtr-subnet-appl" && ip4.dst != 10.0.1.0/24`, Action: "drop", ExternalIDs: noRoute,
	}}
	routes := []nbdb.LogicalRouterStaticRoute{{
		IPPrefix: "0.0.0.0/0", Nexthop: nexthop, OutputPort: &port, ExternalIDs: ids,
	}}
	return policies, routes
}

func routesWithPrefix(t *testing.T, cli ovn.Client, ctx context.Context, router, prefix string) []nbdb.LogicalRouterStaticRoute {
	t.Helper()
	routes, err := cli.ListStaticRoutes(ctx, router)
	require.NoError(t, err)
	var out []nbdb.LogicalRouterStaticRoute
	for _, r := range routes {
		if r.IPPrefix == prefix {
			out = append(out, r)
		}
	}
	return out
}

func conformInterfaceRouteEntries(t *testing.T, cli ovn.Client, ctx context.Context) {
	seedRouter(t, cli, ctx, "lr-e")
	// A route of the same prefix that another owner holds must survive every sync.
	other := "tgw-port"
	require.NoError(t, cli.AddStaticRoute(ctx, "lr-e", &nbdb.LogicalRouterStaticRoute{
		IPPrefix: "0.0.0.0/0", Nexthop: "169.254.0.9", OutputPort: &other,
		ExternalIDs: map[string]string{ovn.ExternalIDTGWAttachmentID: "tgw-attach-1"},
	}))

	policies, routes := eniEntryRows("vpc-e", "10.0.1.20")
	require.NoError(t, cli.SyncInterfaceRouteEntries(ctx, "lr-e", "vpc-e", policies, routes))
	require.Len(t, routesWithPrefix(t, cli, ctx, "lr-e", "0.0.0.0/0"), 2)
	_, got := routerRows(t, cli, ctx, "lr-e")
	require.Len(t, policiesOfRole(got, "eni-no-route"), 1)

	// A drifted nexthop is rewritten in place; there is still one owned route.
	policies, routes = eniEntryRows("vpc-e", "10.0.1.30")
	require.NoError(t, cli.SyncInterfaceRouteEntries(ctx, "lr-e", "vpc-e", policies, routes))
	nexthops := map[string]bool{}
	for _, r := range routesWithPrefix(t, cli, ctx, "lr-e", "0.0.0.0/0") {
		nexthops[r.Nexthop] = true
	}
	assert.Equal(t, map[string]bool{"169.254.0.9": true, "10.0.1.30": true}, nexthops)

	// Another owner's sync leaves this owner's rows alone.
	require.NoError(t, cli.SyncInterfaceRouteEntries(ctx, "lr-e", "vpc-other", nil, nil))
	require.Len(t, routesWithPrefix(t, cli, ctx, "lr-e", "0.0.0.0/0"), 2)

	// An empty want removes only the owner's rows.
	require.NoError(t, cli.SyncInterfaceRouteEntries(ctx, "lr-e", "vpc-e", nil, nil))
	left := routesWithPrefix(t, cli, ctx, "lr-e", "0.0.0.0/0")
	require.Len(t, left, 1)
	assert.Equal(t, "169.254.0.9", left[0].Nexthop)
	_, got = routerRows(t, cli, ctx, "lr-e")
	assert.Empty(t, policiesOfRole(got, "eni-no-route"))

	err := cli.SyncInterfaceRouteEntries(ctx, "lr-missing", "vpc-e", policies, routes)
	assert.ErrorIs(t, err, ovn.ErrLogicalRouterNotFound)
}
