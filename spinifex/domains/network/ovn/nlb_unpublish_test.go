//test:in-package — asserts the unexported unpublish composition and reply checks.
package ovn

import (
	"errors"
	"maps"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
)

const (
	unpubRoute = "f0000000-0000-0000-0000-000000000002"
	unpubOther = "f0000000-0000-0000-0000-000000000003"
)

// nlbTestUnpublish is a published VIP 10.0.0.9 with its route, a shared
// proxy value, one other tenant route and an attached load balancer.
func nlbTestUnpublish() NLBUnpublish {
	c := nlbTestClosure()
	c.MappedPort.Options[NLBProxyOption] = "10.0.0.77 10.0.0.9 10.0.0.78"
	lb := NLBLoadBalancer{UUID: "22222222-2222-2222-2222-222222222222", Name: "nlb-svc",
		Vips: map[string]string{"10.0.0.9:80": "10.0.1.4:8080"}, Protocol: nlbTestTCP(), ExternalIDs: map[string]string{"scope": "s"}}
	return NLBUnpublish{
		Router: NLBRouter{UUID: "11111111-1111-1111-1111-111111111111", Name: "nlb-svc", LoadBalancer: []string{lb.UUID},
			ExternalIDs: map[string]string{"k": "old"}},
		Stamp:   map[string]string{"k": "unpublished"},
		Current: &lb,
		Prefix:  c.Prefix,
		TenantRouter: NLBRouter{UUID: "55555555-5555-5555-5555-555555555555", Name: "vpc-r",
			Ports: []string{c.MappedRouterPort.UUID}, StaticRoutes: []string{unpubOther, unpubRoute}},
		MappedSwitch:     c.MappedSwitch,
		MappedPort:       c.MappedPort,
		MappedRouterPort: c.MappedRouterPort,
		Route: &nbdb.LogicalRouterStaticRoute{UUID: unpubRoute, IPPrefix: "10.0.0.9/32", Nexthop: "169.254.0.2",
			ExternalIDs: map[string]string{"scope": "s", "role": "vip"}},
	}
}

func requireProxyMutation(t *testing.T, op ovsdb.Operation, old string, rest ...string) {
	t.Helper()
	require.Equal(t, ovsdb.OperationMutate, op.Op)
	require.Equal(t, "Logical_Switch_Port", op.Table)
	want := []ovsdb.Mutation{{Column: "options", Mutator: ovsdb.MutateOperationDelete, Value: ovsdb.OvsMap{GoMap: map[any]any{NLBProxyOption: old}}}}
	for _, r := range rest {
		want = append(want, ovsdb.Mutation{Column: "options", Mutator: ovsdb.MutateOperationInsert, Value: ovsdb.OvsMap{GoMap: map[any]any{NLBProxyOption: r}}})
	}
	require.Equal(t, want, op.Mutations)
}

func TestNLBWriterUnpublishOps(t *testing.T) {
	w, _ := connectNLBTestWriter(t)

	t.Run("guards the witness, the kept load balancer, the attachment, the other routes and the VIP route before any effect", func(t *testing.T) {
		u := nlbTestUnpublish()
		ops, counted, err := w.unpublishOps(u)
		require.NoError(t, err)
		require.Equal(t, nlbLayout{lbGuard: true, parents: []string{"tenant router", "mapped switch", "mapped switch port",
			"mapped router port", "tenant route", "tenant route", "VIP route"}}, unpublishLayout(u))
		requireWait(t, ops[0], "Logical_Router", u.Router.UUID, witnessCols...)
		requireWait(t, ops[1], "Load_Balancer", u.Current.UUID, "vips", "protocol", "external_ids")
		requireWait(t, ops[2], "Logical_Router", u.TenantRouter.UUID, "name", "external_ids", "ports", "policies", "static_routes")
		requireWait(t, ops[3], "Logical_Switch", u.MappedSwitch.UUID, "name", "external_ids", "ports")
		requireWait(t, ops[4], "Logical_Switch_Port", u.MappedPort.UUID, "name", "type", "addresses", "options", "external_ids", "enabled")
		require.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"router-port": "rtr-subnet-m", NLBProxyOption: "10.0.0.77 10.0.0.9 10.0.0.78"}},
			ops[4].Rows[0]["options"], "the guard compares the full options value as read")
		requireWait(t, ops[5], "Logical_Router_Port", u.MappedRouterPort.UUID, "name", "external_ids", "networks")
		for i, prefix := range []string{"10.0.0.9/32", "10.0.0.9"} {
			op := ops[6+i]
			require.Equal(t, string(ovsdb.WaitConditionNotEqual), op.Until, "no other tenant route holds the VIP")
			require.ElementsMatch(t, []ovsdb.Condition{
				{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: unpubOther}},
				{Column: "ip_prefix", Function: ovsdb.ConditionEqual, Value: prefix},
			}, op.Where)
		}
		requireWait(t, ops[8], "Logical_Router_Static_Route", unpubRoute, "ip_prefix", "nexthop", "output_port", "policy", "external_ids")

		effects := ops[9:]
		require.Equal(t, 3, counted)
		require.Len(t, effects, 3, "the route detach, the responder removal and the stamp")
		for _, op := range effects {
			require.NotEqual(t, ovsdb.OperationWait, op.Op, "no guard follows an effect")
			require.NotEqual(t, "Load_Balancer", op.Table, "the load balancer is kept")
		}
		require.Equal(t, ovsdb.OperationMutate, effects[0].Op)
		require.Equal(t, u.TenantRouter.UUID, effects[0].Where[0].Value.(ovsdb.UUID).GoUUID)
		require.Equal(t, []ovsdb.Mutation{{Column: "static_routes", Mutator: ovsdb.MutateOperationDelete,
			Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: unpubRoute}}}}}, effects[0].Mutations)
		requireProxyMutation(t, effects[1], "10.0.0.77 10.0.0.9 10.0.0.78", "10.0.0.77 10.0.0.78")
		require.Equal(t, ovsdb.OperationUpdate, effects[2].Op, "the stamp is last")
		require.Equal(t, "Logical_Router", effects[2].Table)
		require.Equal(t, u.Router.UUID, effects[2].Where[0].Value.(ovsdb.UUID).GoUUID)
		require.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"k": "unpublished"}}, effects[2].Row["external_ids"])
	})

	t.Run("the last proxy token removes the option key", func(t *testing.T) {
		u := nlbTestUnpublish()
		u.MappedPort.Options[NLBProxyOption] = "10.0.0.9"
		ops, _, err := w.unpublishOps(u)
		require.NoError(t, err)
		requireProxyMutation(t, ops[len(ops)-2], "10.0.0.9")
	})

	t.Run("a route-only remainder detaches the route and keeps the proxy value", func(t *testing.T) {
		u := nlbTestUnpublish()
		u.MappedPort.Options[NLBProxyOption] = "10.0.0.77"
		ops, counted, err := w.unpublishOps(u)
		require.NoError(t, err)
		require.Equal(t, 2, counted)
		require.Equal(t, "Logical_Router", ops[len(ops)-2].Table)
		require.Equal(t, ovsdb.OperationMutate, ops[len(ops)-2].Op)
	})

	t.Run("a closed path with no load balancer only stamps, and still guards the closure", func(t *testing.T) {
		u := nlbTestUnpublish()
		u.Route, u.Current, u.Router.LoadBalancer = nil, nil, nil
		u.TenantRouter.StaticRoutes = []string{unpubOther}
		delete(u.MappedPort.Options, NLBProxyOption)
		ops, counted, err := w.unpublishOps(u)
		require.NoError(t, err)
		require.Equal(t, nlbLayout{parents: []string{"tenant router", "mapped switch", "mapped switch port",
			"mapped router port", "tenant route", "tenant route"}}, unpublishLayout(u))
		require.Len(t, ops, 8)
		require.Equal(t, 1, counted)
		requireWait(t, ops[0], "Logical_Router", u.Router.UUID, witnessCols...)
		requireWait(t, ops[1], "Logical_Router", u.TenantRouter.UUID, "name", "external_ids", "ports", "policies", "static_routes")
		require.Equal(t, ovsdb.OperationUpdate, ops[7].Op)
	})

	t.Run("refuses unsafe or incomplete inputs before any operation", func(t *testing.T) {
		for name, tc := range map[string]struct {
			edit func(*NLBUnpublish)
			want string
		}{
			"no stamp":  {func(u *NLBUnpublish) { u.Stamp = nil }, "needs the router UUID and a stamp"},
			"no router": {func(u *NLBUnpublish) { u.Router.UUID = "" }, "needs the router UUID and a stamp"},
			"stamp-only response": {func(u *NLBUnpublish) {
				u.Router.ExternalIDs = map[string]string{"k": "unpublished"}
				u.Route, u.TenantRouter.StaticRoutes = nil, []string{unpubOther}
				u.MappedPort.Options[NLBProxyOption] = "10.0.0.77"
			}, "stamp does not change the router"},
			"unchanged stamp":       {func(u *NLBUnpublish) { u.Stamp = maps.Clone(u.Router.ExternalIDs) }, "stamp does not change the router"},
			"network prefix":        {func(u *NLBUnpublish) { u.Prefix = "10.0.0.0/24" }, "is not one IPv4 address"},
			"bare address":          {func(u *NLBUnpublish) { u.Prefix = "10.0.0.9" }, "is not one IPv4 address"},
			"IPv6":                  {func(u *NLBUnpublish) { u.Prefix = "fd00::9/128" }, "is not one IPv4 address"},
			"no mapped port":        {func(u *NLBUnpublish) { u.MappedPort.UUID = "" }, "needs the tenant router and the mapped"},
			"port off the switch":   {func(u *NLBUnpublish) { u.MappedSwitch.Ports = nil }, "is not linked"},
			"port to another rport": {func(u *NLBUnpublish) { u.MappedPort.Options["router-port"] = "rtr-other" }, "is not linked"},
			"rport off the tenant":  {func(u *NLBUnpublish) { u.TenantRouter.Ports = nil }, "is not linked"},
			"unread load balancer":  {func(u *NLBUnpublish) { u.Current = nil }, "needs the attached load balancer"},
			"detached load balancer": {func(u *NLBUnpublish) { u.Router.LoadBalancer = []string{"other"} },
				"is not the router's only attachment"},
			"route off the tenant":    {func(u *NLBUnpublish) { u.TenantRouter.StaticRoutes = []string{unpubOther} }, "is not the tenant router's route"},
			"route to another prefix": {func(u *NLBUnpublish) { u.Route.IPPrefix = "10.0.0.8/32" }, "is not the tenant router's route"},
			"proxy-only remainder":    {func(u *NLBUnpublish) { u.Route = nil }, "with no owned route"},
			"empty proxy value":       {func(u *NLBUnpublish) { u.MappedPort.Options[NLBProxyOption] = "" }, "is ambiguous"},
			"doubled space":           {func(u *NLBUnpublish) { u.MappedPort.Options[NLBProxyOption] = "10.0.0.77  10.0.0.9" }, "is ambiguous"},
			"duplicate VIP":           {func(u *NLBUnpublish) { u.MappedPort.Options[NLBProxyOption] = "10.0.0.9 10.0.0.9" }, "ambiguous or unsupported"},
			"non-address token":       {func(u *NLBUnpublish) { u.MappedPort.Options[NLBProxyOption] = "10.0.0.9 router" }, "ambiguous or unsupported"},
		} {
			u := nlbTestUnpublish()
			tc.edit(&u)
			ops, _, err := w.unpublishOps(u)
			require.ErrorContains(t, err, tc.want, name)
			require.Nil(t, ops, name)
		}
	})
}

func TestNLBWriterUnpublishResults(t *testing.T) {
	w, _ := connectNLBTestWriter(t)
	u := nlbTestUnpublish()
	ops, counted, err := w.unpublishOps(u)
	require.NoError(t, err)
	l := unpublishLayout(u)
	ok := func() []ovsdb.OperationResult {
		res := make([]ovsdb.OperationResult, len(ops))
		for i := len(ops) - counted; i < len(ops); i++ {
			res[i].Count = 1
		}
		return res
	}
	failAt := func(i int, msg string) []ovsdb.OperationResult {
		res := ok()
		res[i] = ovsdb.OperationResult{Error: msg}
		return res
	}
	short := ok()[:len(ops)-1]
	zero := ok()
	zero[len(ops)-2].Count = 0
	tests := []struct {
		name    string
		results []ovsdb.OperationResult
		want    error
		named   string
	}{
		{"committed", ok(), nil, ""},
		{"witness changed", failAt(0, "timed out"), ErrNLBStaleAuthority, ""},
		{"kept load balancer changed", failAt(1, "timed out"), ErrNLBEffectDrift, ""},
		{"tenant router changed", failAt(2, "timed out"), ErrNLBParentChanged, "tenant router"},
		{"mapped port changed", failAt(4, "timed out"), ErrNLBParentChanged, "mapped switch port"},
		{"another route now holds the VIP", failAt(7, "timed out"), ErrNLBParentChanged, "tenant route"},
		{"VIP route changed", failAt(8, "timed out"), ErrNLBParentChanged, "VIP route"},
		{"effect rejected", failAt(9, "constraint violation"), ErrNLBWriteRejected, ""},
		{"reply shorter than the transaction", short, ErrNLBWriteUnknown, ""},
		{"an effect changed no row", zero, ErrNLBWriteUnknown, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := checkUnpublishResults(tt.results, ops, l, counted)
			if tt.want == nil {
				require.NoError(t, got)
				return
			}
			require.ErrorIs(t, got, tt.want)
			for _, other := range []error{ErrNLBStaleAuthority, ErrNLBEffectDrift, ErrNLBParentChanged, ErrNLBWriteRejected, ErrNLBWriteUnknown} {
				if !errors.Is(other, tt.want) {
					require.NotErrorIs(t, got, other)
				}
			}
			if tt.named != "" {
				require.Equal(t, ErrNLBParentChanged.Error()+": "+tt.named, got.Error())
			}
		})
	}
}

// Unpublish against the embedded server detaches the route, removes only the
// VIP token and stamps the router, and keeps the load balancer and other rows.
func TestNLBWriterUnpublishApplies(t *testing.T) {
	w, ctx := connectNLBTestWriter(t)
	for _, tc := range []struct {
		name, proxy string
		want        map[string]string
	}{
		{"shared proxy value", "10.0.0.77 10.0.0.9", map[string]string{"router-port": "rtr-subnet-m", "keep": "1", NLBProxyOption: "10.0.0.77"}},
		{"last proxy token", "10.0.0.9", map[string]string{"router-port": "rtr-subnet-m", "keep": "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pre := "u-" + tc.name[:4] + "-"
			lb := &NLBLoadBalancer{UUID: "lb", Name: pre + "lb", Vips: map[string]string{"10.0.0.9:80": "10.0.1.4:8080"}, Protocol: nlbTestTCP(),
				ExternalIDs: map[string]string{"scope": pre}}
			svc := &NLBRouter{UUID: "svc", Name: pre + "svc", LoadBalancer: []string{"lb"}, ExternalIDs: map[string]string{"k": "old"}}
			route := &nbdb.LogicalRouterStaticRoute{UUID: "route", IPPrefix: "10.0.0.9/32", Nexthop: "169.254.0.2", ExternalIDs: map[string]string{"scope": pre}}
			other := &nbdb.LogicalRouterStaticRoute{UUID: "other", IPPrefix: "192.0.2.0/24", Nexthop: "10.0.0.254"}
			lrp := &nbdb.LogicalRouterPort{UUID: "lrp", Name: pre + "rtr-subnet-m", MAC: "0a:00:00:00:00:01", Networks: []string{"10.0.0.1/24"}}
			ten := &NLBRouter{UUID: "ten", Name: pre + "vpc", Ports: []string{"lrp"}, StaticRoutes: []string{"route", "other"}}
			lsp := &nbdb.LogicalSwitchPort{UUID: "lsp", Name: pre + "rtr-port", Type: "router", Addresses: []string{"router"},
				Options: map[string]string{"router-port": pre + "rtr-subnet-m", "keep": "1", NLBProxyOption: tc.proxy}}
			sw := &NLBSwitch{UUID: "sw", Name: pre + "subnet", Ports: []string{"lsp"}}
			var ops []ovsdb.Operation
			for _, m := range []any{lb, svc, route, other, lrp, ten, lsp, sw} {
				c, err := w.client.Create(m)
				require.NoError(t, err)
				ops = append(ops, c...)
			}
			res, err := w.client.Transact(ctx, ops...)
			require.NoError(t, err)
			_, err = ovsdb.CheckOperationResults(res, ops)
			require.NoError(t, err)
			id := func(i int) string { return res[i].UUID.GoUUID }

			read := func(name string) NLBRouter {
				rs, err := w.ReadRouters(ctx, name)
				require.NoError(t, err)
				require.Len(t, rs, 1)
				return rs[0]
			}
			lbs, err := w.ReadLoadBalancers(ctx, "scope", pre)
			require.NoError(t, err)
			require.Len(t, lbs, 1)
			ports, err := w.ReadSwitchPorts(ctx, pre+"rtr-port")
			require.NoError(t, err)
			rports, err := w.ReadRouterPorts(ctx, pre+"rtr-subnet-m")
			require.NoError(t, err)
			sws, err := w.ReadSwitches(ctx, pre+"subnet")
			require.NoError(t, err)
			routes, err := w.ReadStaticRoutes(ctx, "10.0.0.9/32")
			require.NoError(t, err)
			var vip nbdb.LogicalRouterStaticRoute
			for _, r := range routes {
				if r.UUID == id(2) {
					vip = r
				}
			}
			u := NLBUnpublish{Router: read(pre + "svc"), Stamp: map[string]string{"k": "unpublished"}, Current: &lbs[0], Prefix: "10.0.0.9/32",
				TenantRouter: read(pre + "vpc"), MappedSwitch: sws[0], MappedPort: ports[0], MappedRouterPort: rports[0], Route: &vip}
			require.NoError(t, w.Unpublish(ctx, u))

			got := read(pre + "vpc")
			require.Equal(t, []string{id(3)}, got.StaticRoutes, "only the VIP route is detached")
			after, err := w.ReadSwitchPorts(ctx, pre+"rtr-port")
			require.NoError(t, err)
			want := tc.want
			want["router-port"] = pre + "rtr-subnet-m"
			require.Equal(t, want, after[0].Options)
			stamped := read(pre + "svc")
			require.Equal(t, map[string]string{"k": "unpublished"}, stamped.ExternalIDs)
			require.Equal(t, []string{id(0)}, stamped.LoadBalancer, "the load balancer stays attached")
			kept, err := w.ReadLoadBalancers(ctx, "scope", pre)
			require.NoError(t, err)
			require.Equal(t, lbs, kept, "the translation row is unchanged")
		})
	}
}
