//test:in-package — asserts the unexported guardedOps composition of a publication.
package ovn

import (
	"slices"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
)

func TestNLBWriterGuardedOps_Publication(t *testing.T) {
	w, _ := connectNLBTestWriter(t)
	router := NLBRouter{UUID: "11111111-1111-1111-1111-111111111111", Name: "nlb-svc",
		LoadBalancer: []string{"22222222-2222-2222-2222-222222222222"}, ExternalIDs: map[string]string{"k": "old"}}
	effect := NLBLoadBalancer{Name: "nlb-svc", Vips: map[string]string{"10.0.0.9:80": "10.0.1.4:8080"},
		Protocol: nlbTestTCP(), ExternalIDs: map[string]string{"scope": "s", "digest": "d1"}}
	cur := effect
	cur.UUID = router.LoadBalancer[0]
	tenant := &NLBRouter{UUID: "55555555-5555-5555-5555-555555555555", Name: "vpc-r",
		Ports:        []string{"66666666-6666-6666-6666-666666666666", "f0000000-0000-0000-0000-000000000001"},
		StaticRoutes: []string{"f0000000-0000-0000-0000-000000000002"}, Policies: []string{"99999999-9999-9999-9999-999999999999"}}
	target := &NLBSwitch{UUID: "77777777-7777-7777-7777-777777777777", Name: "subnet-s"}
	group := &nbdb.PortGroup{UUID: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", Name: "sg_1"}
	targetPort := &nbdb.LogicalSwitchPort{UUID: "88888888-8888-8888-8888-888888888888", Name: "port-eni-1"}
	returnPort := &nbdb.LogicalRouterPort{UUID: "66666666-6666-6666-6666-666666666666", Name: "rtr-subnet-1"}
	transit := &NLBSwitch{UUID: "dddddddd-dddd-dddd-dddd-dddddddddddd", Name: "s-transit"}
	policy := nlbTestPolicy()
	acls := append(slices.Clone(policy.TransitACLs), policy.TargetACL)
	for i := range acls {
		acls[i].UUID = "a000000" + string(rune('1'+i)) + "-0000-0000-0000-000000000000"
	}
	qos := policy.Mark
	qos.UUID = "b0000000-0000-0000-0000-000000000000"
	ret := policy.Return
	ret.UUID = "c0000000-0000-0000-0000-000000000000"
	mappedSwitch := NLBSwitch{UUID: "e0000000-0000-0000-0000-000000000002", Name: "subnet-subnet-m",
		Ports: []string{"e0000000-0000-0000-0000-000000000001"}, ExternalIDs: map[string]string{"spinifex:subnet_id": "subnet-m"}}
	mapped := nbdb.LogicalSwitchPort{UUID: "e0000000-0000-0000-0000-000000000001", Name: "rtr-port-subnet-m", Type: "router",
		Addresses: []string{"router"}, Options: map[string]string{"router-port": "rtr-subnet-m", NLBProxyOption: "10.0.0.77"},
		ExternalIDs: map[string]string{"spinifex:subnet_id": "subnet-m"}}
	mappedRouter := nbdb.LogicalRouterPort{UUID: "f0000000-0000-0000-0000-000000000001", Name: "rtr-subnet-m",
		Networks: []string{"10.0.0.1/24"}, ExternalIDs: map[string]string{"spinifex:subnet_id": "subnet-m"}}
	route := nbdb.LogicalRouterStaticRoute{IPPrefix: "10.0.0.9/32", Nexthop: "169.254.0.2", ExternalIDs: map[string]string{"scope": "s"}}
	write := func(p NLBPublish) NLBWrite {
		return NLBWrite{Router: router, Stamp: map[string]string{"k": "new"}, Current: &cur, Effect: effect, TenantRouter: tenant,
			TargetSwitch: target, TargetGroup: group, TargetPort: targetPort, ReturnPort: returnPort, Transit: transit, Publish: &p}
	}
	publish := NLBPublish{Route: route, MappedSwitch: mappedSwitch, MappedPort: mapped, Proxy: "10.0.0.77 10.0.0.9", MappedRouterPort: mappedRouter,
		ACLs: acls, QoS: []NLBQoS{qos}, Policies: []nbdb.LogicalRouterPolicy{ret}}

	t.Run("guards the policy parents, the mapped rows, the tenant routes and each installed policy row before the publication", func(t *testing.T) {
		wr := write(publish)
		ops, err := w.guardedOps(wr)
		require.NoError(t, err)
		require.Equal(t, nlbLayout{lbGuard: true, parents: []string{"tenant router", "target switch", "target port group", "target port",
			"tenant return port", "transit switch", "mapped switch", "mapped switch port", "mapped router port", "tenant route", "tenant route",
			"installed policy", "installed policy", "installed policy", "installed policy", "installed policy"}}, guardLayout(wr))
		requireWait(t, ops[0], "Logical_Router", router.UUID, witnessCols...)
		requireWait(t, ops[2], "Logical_Router", tenant.UUID, "name", "external_ids", "ports", "policies", "static_routes")
		requireWait(t, ops[7], "Logical_Switch", transit.UUID, "name", "external_ids", "ports", "acls")
		requireWait(t, ops[8], "Logical_Switch", mappedSwitch.UUID, "name", "external_ids", "ports")
		requireWait(t, ops[9], "Logical_Switch_Port", mapped.UUID, "name", "type", "addresses", "options", "external_ids", "enabled")
		require.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"router-port": "rtr-subnet-m", NLBProxyOption: "10.0.0.77"}}, ops[9].Rows[0]["options"])
		requireWait(t, ops[10], "Logical_Router_Port", mappedRouter.UUID, "name", "external_ids", "networks")
		for i, prefix := range []string{"10.0.0.9/32", "10.0.0.9"} {
			op := ops[11+i]
			require.Equal(t, ovsdb.OperationWait, op.Op)
			require.Equal(t, "Logical_Router_Static_Route", op.Table)
			require.Equal(t, string(ovsdb.WaitConditionNotEqual), op.Until, "no tenant route holds the VIP")
			require.ElementsMatch(t, []ovsdb.Condition{
				{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: tenant.StaticRoutes[0]}},
				{Column: "ip_prefix", Function: ovsdb.ConditionEqual, Value: prefix},
			}, op.Where)
			require.Equal(t, []string{"ip_prefix"}, op.Columns)
			require.Equal(t, []ovsdb.Row{{"ip_prefix": prefix}}, op.Rows)
			require.Zero(t, *op.Timeout)
		}
		aclCols := []string{"direction", "priority", "match", "action", "label", "tier", "options", "external_ids"}
		for i, a := range acls {
			requireWait(t, ops[13+i], "ACL", a.UUID, aclCols...)
			require.Equal(t, 0, ops[13+i].Rows[0]["tier"], "the guard requires tier 0")
			require.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{}}, ops[13+i].Rows[0]["options"], "the guard requires no options")
		}
		requireWait(t, ops[16], "QoS", qos.UUID, "direction", "priority", "match", "action", "bandwidth", "external_ids")
		require.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{}}, ops[16].Rows[0]["bandwidth"], "the guard requires no bandwidth limit")
		requireWait(t, ops[17], "Logical_Router_Policy", ret.UUID, "priority", "match", "action", "nexthop", "nexthops", "options", "external_ids")

		effects := ops[18:]
		for _, op := range effects {
			require.NotEqual(t, ovsdb.OperationWait, op.Op, "no guard follows an effect")
		}
		require.Len(t, effects, 5, "the load balancer update, the route, its attachment, the responder and the stamp")
		require.Equal(t, ovsdb.OperationUpdate, effects[0].Op)
		require.Equal(t, "Load_Balancer", effects[0].Table)
		require.Equal(t, ovsdb.OperationInsert, effects[1].Op)
		require.Equal(t, "Logical_Router_Static_Route", effects[1].Table)
		require.Equal(t, "10.0.0.9/32", effects[1].Row["ip_prefix"])
		require.Equal(t, "169.254.0.2", effects[1].Row["nexthop"])
		require.Equal(t, ovsdb.OperationMutate, effects[2].Op)
		require.Equal(t, tenant.UUID, effects[2].Where[0].Value.(ovsdb.UUID).GoUUID)
		require.Equal(t, []ovsdb.Mutation{{Column: "static_routes", Mutator: ovsdb.MutateOperationInsert,
			Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: nlbVIPRouteNamedUUID}}}}}, effects[2].Mutations)
		require.Equal(t, ovsdb.OperationMutate, effects[3].Op)
		require.Equal(t, mapped.UUID, effects[3].Where[0].Value.(ovsdb.UUID).GoUUID)
		require.Equal(t, []ovsdb.Mutation{
			{Column: "options", Mutator: ovsdb.MutateOperationDelete, Value: ovsdb.OvsMap{GoMap: map[any]any{NLBProxyOption: "10.0.0.77"}}},
			{Column: "options", Mutator: ovsdb.MutateOperationInsert, Value: ovsdb.OvsMap{GoMap: map[any]any{NLBProxyOption: "10.0.0.77 10.0.0.9"}}},
		}, effects[3].Mutations, "only the exact proxy entry is replaced")
		require.Equal(t, ovsdb.OperationUpdate, effects[4].Op, "the stamp is last")
		require.Equal(t, "Logical_Router", effects[4].Table)
	})

	t.Run("a port without a proxy entry gains one", func(t *testing.T) {
		p := publish
		p.MappedPort.Options = map[string]string{"router-port": "rtr-subnet-m"}
		p.Proxy = "10.0.0.9"
		ops, err := w.guardedOps(write(p))
		require.NoError(t, err)
		responder := ops[len(ops)-2]
		require.Equal(t, []ovsdb.Mutation{
			{Column: "options", Mutator: ovsdb.MutateOperationInsert, Value: ovsdb.OvsMap{GoMap: map[any]any{NLBProxyOption: "10.0.0.9"}}},
		}, responder.Mutations)
	})

	t.Run("refuses a publication without the realized effect or its rows as read", func(t *testing.T) {
		topo := nlbTestTopology()
		wr := write(publish)
		wr.Topology = &topo
		_, err := w.guardedOps(wr)
		require.ErrorContains(t, err, "needs the realized load balancer, topology and policy")
		wr = write(publish)
		wr.Policy = &policy
		_, err = w.guardedOps(wr)
		require.ErrorContains(t, err, "needs the realized load balancer, topology and policy")
		wr = write(publish)
		wr.Current = nil
		_, err = w.guardedOps(wr)
		require.ErrorContains(t, err, "needs the realized load balancer, topology and policy")
		for name, edit := range map[string]func(*NLBPublish){
			"mapped switch":      func(p *NLBPublish) { p.MappedSwitch.UUID = "" },
			"mapped port":        func(p *NLBPublish) { p.MappedPort.UUID = "" },
			"mapped router port": func(p *NLBPublish) { p.MappedRouterPort.UUID = "" },
			"responder":          func(p *NLBPublish) { p.Proxy = "" },
			"route":              func(p *NLBPublish) { p.Route.IPPrefix = "" },
			"policy rows":        func(p *NLBPublish) { p.ACLs, p.QoS, p.Policies = nil, nil, nil },
		} {
			p := publish
			edit(&p)
			_, err := w.guardedOps(write(p))
			require.ErrorContains(t, err, "needs the mapped switch, router ports and installed policy", name)
		}
		wr = write(publish)
		wr.Transit = nil
		_, err = w.guardedOps(wr)
		require.ErrorContains(t, err, "needs the transit switch")
	})
}
