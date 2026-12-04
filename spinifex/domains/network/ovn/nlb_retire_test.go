//test:in-package — asserts the unexported retirement composition and reply checks.
package ovn

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
)

func retID(kind byte, n int) string {
	return fmt.Sprintf("%c%07d-0000-0000-0000-000000000000", kind, n)
}

// nlbTestRetire is an unpublished, policed mapping of VIP 10.0.0.9 with its
// owned graph as read and a closed mapped attachment.
func nlbTestRetire() NLBRetire {
	tags := map[string]string{"scope": "s", "alloc": "a1"}
	c := nlbTestClosure()
	topo, pol := nlbTestTopology(), nlbTestPolicy()
	for _, row := range []map[string]string{topo.Transit.ExternalIDs, topo.TenantPort.Port.ExternalIDs, topo.TargetPort.ExternalIDs} {
		maps.Copy(row, tags)
	}
	g := &NLBRetireGraph{Transit: topo.Transit, TenantPort: topo.TenantPort, TargetSwitchName: "subnet-s", TargetPort: topo.TargetPort,
		TargetGroupName: "sg_1"}
	g.Transit.UUID = retID('a', 1)
	g.TenantPort.Port.UUID, g.TenantPort.Gateway.UUID = retID('a', 2), retID('a', 3)
	g.TenantPort.Port.GatewayChassis = []string{g.TenantPort.Gateway.UUID}
	for i, p := range topo.ServicePorts {
		p.Port.UUID = retID('b', i+1)
		if p.Gateway != nil {
			p.Gateway.UUID = retID('c', i+1)
			p.Port.GatewayChassis = []string{p.Gateway.UUID}
		}
		g.ServicePorts = append(g.ServicePorts, p)
	}
	for i, p := range topo.TransitPorts {
		p.UUID = retID('d', i+1)
		g.TransitPorts = append(g.TransitPorts, p)
		g.Transit.Ports = append(g.Transit.Ports, p.UUID)
	}
	for i, rt := range topo.Routes {
		rt.UUID = retID('e', i+1)
		g.Routes = append(g.Routes, rt)
	}
	for i, a := range pol.TransitACLs {
		a.UUID = retID('f', i+1)
		g.TransitACLs = append(g.TransitACLs, a)
		g.Transit.ACLs = append(g.Transit.ACLs, a.UUID)
	}
	g.TargetPort.UUID = retID('a', 4)
	acl, mark, ret := pol.TargetACL, pol.Mark, pol.Return
	acl.UUID, mark.UUID, ret.UUID = retID('a', 5), retID('a', 6), retID('a', 7)
	g.TargetACL, g.Mark, g.Return = &acl, &mark, &ret
	g.TargetSwitch = &NLBSwitch{UUID: retID('a', 8), Name: "subnet-s", Ports: []string{"port-eni-1-uuid", g.TargetPort.UUID},
		QoSRules: []string{mark.UUID}}
	g.TargetGroup = &nbdb.PortGroup{UUID: retID('a', 9), Name: "sg_1", ACLs: []string{"sg-acl", acl.UUID}}

	lb := NLBLoadBalancer{UUID: "22222222-2222-2222-2222-222222222222", Name: "nlb-svc",
		Vips: map[string]string{"10.0.0.9:80": "10.0.1.4:8080"}, Protocol: nlbTestTCP(), ExternalIDs: map[string]string{"scope": "s", "digest": "d"}}
	router := NLBRouter{UUID: "11111111-1111-1111-1111-111111111111", Name: "nlb-svc", LoadBalancer: []string{lb.UUID},
		ExternalIDs: map[string]string{"k": "unpublished"}}
	for _, p := range g.ServicePorts {
		router.Ports = append(router.Ports, p.Port.UUID)
	}
	for _, rt := range g.Routes {
		router.StaticRoutes = append(router.StaticRoutes, rt.UUID)
	}
	return NLBRetire{Router: router, Stamp: map[string]string{"k": "withdrawn"}, Current: &lb, LBTags: map[string]string{"scope": "s"},
		Tags: map[string]string{"scope": "s"}, Graph: g, Prefix: c.Prefix,
		TenantRouter: NLBRouter{UUID: "55555555-5555-5555-5555-555555555555", Name: "vpc-r",
			Ports:        []string{c.MappedRouterPort.UUID, g.TenantPort.Port.UUID},
			StaticRoutes: []string{unpubOther}, Policies: []string{"other-policy", ret.UUID}},
		MappedSwitch: c.MappedSwitch, MappedPort: c.MappedPort, MappedRouterPort: c.MappedRouterPort}
}

// requireHolder checks that op compares that holder alone holds id in column.
func requireHolder(t *testing.T, op ovsdb.Operation, table, column, id, holder string) {
	t.Helper()
	require.Equal(t, ovsdb.Operation{Op: ovsdb.OperationWait, Table: table, Timeout: op.Timeout,
		Where:   []ovsdb.Condition{{Column: column, Function: ovsdb.ConditionIncludes, Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: id}}}}},
		Columns: []string{"_uuid"}, Until: "==", Rows: []ovsdb.Row{{"_uuid": ovsdb.UUID{GoUUID: holder}}}}, op)
	require.Zero(t, *op.Timeout)
}

func TestNLBWriterRetireOps(t *testing.T) {
	w, _ := connectNLBTestWriter(t)

	t.Run("guards the witness, the load balancer, the closure and the owned graph before any effect", func(t *testing.T) {
		r := nlbTestRetire()
		ops, l, counted, err := w.retireOps(r)
		require.NoError(t, err)
		requireWait(t, ops[0], "Logical_Router", r.Router.UUID, append(slices.Clone(witnessCols), "policies", "load_balancer_group")...)
		require.Equal(t, ovsdb.OvsSet{GoSet: []any{}}, ops[0].Rows[0]["load_balancer_group"], "no load balancer group may be attached")
		requireWait(t, ops[1], "Load_Balancer", r.Current.UUID, "name", "vips", "protocol", "health_check", "external_ids")
		require.Equal(t, ovsdb.OvsSet{GoSet: []any{}}, ops[1].Rows[0]["health_check"], "no health check may be collected")
		require.True(t, l.lbGuard)
		require.Equal(t, len(ops)-counted, 2+len(l.parents), "every guard comes before every effect")
		require.Equal(t, []string{"tenant router", "mapped switch", "mapped switch port holder", "mapped switch port",
			"mapped router port holder", "mapped router port", "tenant route", "tenant route"}, l.parents[:8])

		requireWait(t, ops[2], "Logical_Router", r.TenantRouter.UUID, "name", "external_ids", "static_routes")
		requireWait(t, ops[3], "Logical_Switch", r.MappedSwitch.UUID, "name", "external_ids")
		requireHolder(t, ops[4], "Logical_Switch", "ports", r.MappedPort.UUID, r.MappedSwitch.UUID)
		requireHolder(t, ops[6], "Logical_Router", "ports", r.MappedRouterPort.UUID, r.TenantRouter.UUID)
		g := r.Graph
		requireWait(t, ops[10], "Logical_Switch", g.Transit.UUID, "name", "external_ids", "ports", "acls", "qos_rules", "load_balancer",
			"load_balancer_group", "forwarding_groups")
		requireWait(t, ops[11], "Logical_Switch", g.TargetSwitch.UUID, "name", "external_ids")
		requireWait(t, ops[12], "Port_Group", g.TargetGroup.UUID, "name", "external_ids")

		guards := ops[:len(ops)-counted]
		find := func(table, column, id string) ovsdb.Operation {
			i := slices.IndexFunc(guards, func(op ovsdb.Operation) bool {
				if op.Op != ovsdb.OperationWait || len(op.Columns) == 0 || len(op.Where) == 0 {
					return false
				}
				set, isSet := op.Where[0].Value.(ovsdb.OvsSet)
				return isSet && len(set.GoSet) == 1 && op.Table == table && op.Columns[0] == "_uuid" && op.Where[0].Column == column &&
					set.GoSet[0] == ovsdb.UUID{GoUUID: id}
			})
			require.GreaterOrEqual(t, i, 0, "%s.%s holder of %s", table, column, id)
			return guards[i]
		}
		requireHolder(t, find("Logical_Router", "ports", g.TenantPort.Port.UUID), "Logical_Router", "ports", g.TenantPort.Port.UUID, r.TenantRouter.UUID)
		requireHolder(t, find("Logical_Router", "policies", g.Return.UUID), "Logical_Router", "policies", g.Return.UUID, r.TenantRouter.UUID)
		requireHolder(t, find("Logical_Switch", "qos_rules", g.Mark.UUID), "Logical_Switch", "qos_rules", g.Mark.UUID, g.TargetSwitch.UUID)
		requireHolder(t, find("Port_Group", "acls", g.TargetACL.UUID), "Port_Group", "acls", g.TargetACL.UUID, g.TargetGroup.UUID)
		requireHolder(t, find("Logical_Switch", "ports", g.TargetPort.UUID), "Logical_Switch", "ports", g.TargetPort.UUID, g.TargetSwitch.UUID)
		requireHolder(t, find("Logical_Router", "load_balancer", r.Current.UUID), "Logical_Router", "load_balancer", r.Current.UUID, r.Router.UUID)
		for _, p := range g.ServicePorts {
			requireHolder(t, find("Logical_Router", "ports", p.Port.UUID), "Logical_Router", "ports", p.Port.UUID, r.Router.UUID)
		}
		requireHolder(t, find("Logical_Router_Port", "gateway_chassis", g.TenantPort.Gateway.UUID), "Logical_Router_Port", "gateway_chassis",
			g.TenantPort.Gateway.UUID, g.TenantPort.Port.UUID)
		requireHolder(t, find("Logical_Switch", "acls", g.TargetACL.UUID), "Logical_Switch", "acls", g.TargetACL.UUID, "nlb_retire_probe_ls")
		requireHolder(t, find("Logical_Switch", "load_balancer", r.Current.UUID), "Logical_Switch", "load_balancer", r.Current.UUID, "nlb_retire_probe_ls")
		requireHolder(t, find("Port_Group", "ports", g.TargetPort.UUID), "Port_Group", "ports", g.TargetPort.UUID, "nlb_retire_probe_pg")
		requireHolder(t, find("Port_Group", "acls", g.TransitACLs[0].UUID), "Port_Group", "acls", g.TransitACLs[0].UUID, "nlb_retire_probe_pg")
		requireHolder(t, find("Load_Balancer_Group", "load_balancer", r.Current.UUID), "Load_Balancer_Group", "load_balancer", r.Current.UUID,
			"nlb_retire_probe_lbg")

		// Each probe row is inserted, compared as the only holder, and deleted
		// within the guards, so the transaction commits none of them.
		for _, table := range []string{"Logical_Switch", "Port_Group", "Load_Balancer_Group", "Load_Balancer"} {
			var ins, del []int
			for i, op := range guards {
				if op.Table == table && op.Op == ovsdb.OperationInsert {
					ins = append(ins, i)
				}
				if op.Table == table && op.Op == ovsdb.OperationDelete {
					del = append(del, i)
				}
			}
			require.Len(t, ins, 1, table)
			require.Len(t, del, 1, table)
			require.Less(t, ins[0], del[0])
			require.Equal(t, "referrer probe", l.parents[ins[0]-2])
			require.Equal(t, "nlb-retire-probe-"+r.Router.UUID, guards[ins[0]].Row["name"])
		}
		requireScopedLBs(t, guards, r.Current.UUID)
		nat := slices.IndexFunc(guards, func(op ovsdb.Operation) bool { return op.Table == "NAT" })
		require.GreaterOrEqual(t, nat, 0)
		require.Equal(t, string(ovsdb.WaitConditionNotEqual), guards[nat].Until)
		require.Equal(t, []string{"gateway_port"}, guards[nat].Columns, "the NAT guard compares the condition's own column")

		effects := ops[len(ops)-counted:]
		require.Len(t, effects, 7)
		for _, op := range effects {
			require.NotEqual(t, ovsdb.OperationWait, op.Op, "no guard follows an effect")
		}
		uuid := func(op ovsdb.Operation) string { return op.Where[0].Value.(ovsdb.UUID).GoUUID }
		set := func(ids ...string) ovsdb.OvsSet {
			s := ovsdb.OvsSet{}
			for _, id := range ids {
				s.GoSet = append(s.GoSet, ovsdb.UUID{GoUUID: id})
			}
			return s
		}
		require.Equal(t, r.TenantRouter.UUID, uuid(effects[0]))
		require.Equal(t, []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: set(g.TenantPort.Port.UUID)},
			{Column: "policies", Mutator: ovsdb.MutateOperationDelete, Value: set(g.Return.UUID)}}, effects[0].Mutations)
		require.Equal(t, g.TargetSwitch.UUID, uuid(effects[1]))
		require.Equal(t, []ovsdb.Mutation{{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: set(g.TargetPort.UUID)},
			{Column: "qos_rules", Mutator: ovsdb.MutateOperationDelete, Value: set(g.Mark.UUID)}}, effects[1].Mutations)
		require.Equal(t, g.TargetGroup.UUID, uuid(effects[2]))
		require.Equal(t, []ovsdb.Mutation{{Column: "acls", Mutator: ovsdb.MutateOperationDelete, Value: set(g.TargetACL.UUID)}}, effects[2].Mutations)
		require.Equal(t, r.Router.UUID, uuid(effects[3]))
		require.Equal(t, []ovsdb.Mutation{{Column: "load_balancer", Mutator: ovsdb.MutateOperationDelete, Value: set(r.Current.UUID)},
			{Column: "ports", Mutator: ovsdb.MutateOperationDelete, Value: set(r.Router.Ports...)},
			{Column: "static_routes", Mutator: ovsdb.MutateOperationDelete, Value: set(r.Router.StaticRoutes...)}}, effects[3].Mutations)
		require.Equal(t, ovsdb.OperationDelete, effects[4].Op)
		require.Equal(t, "Logical_Switch", effects[4].Table)
		require.Equal(t, g.Transit.UUID, uuid(effects[4]))
		require.Equal(t, ovsdb.OperationDelete, effects[5].Op)
		require.Equal(t, "Load_Balancer", effects[5].Table)
		require.Equal(t, ovsdb.OperationUpdate, effects[6].Op, "the stamp is last")
		require.Equal(t, r.Router.UUID, uuid(effects[6]))
		require.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"k": "withdrawn"}}, effects[6].Row["external_ids"])
		for _, op := range effects {
			require.NotEqual(t, r.MappedSwitch.UUID, uuid(op), "the mapped attachment is not changed")
			require.NotEqual(t, r.MappedPort.UUID, uuid(op), "the mapped attachment is not changed")
		}
	})

	t.Run("a seed router is only stamped, and its closure is still compared", func(t *testing.T) {
		r := nlbTestRetire()
		r.Graph, r.Current, r.Router.LoadBalancer, r.Router.Ports, r.Router.StaticRoutes = nil, nil, nil, nil, nil
		ops, l, counted, err := w.retireOps(r)
		require.NoError(t, err)
		require.Equal(t, nlbLayout{parents: []string{"tenant router", "mapped switch", "mapped switch port holder", "mapped switch port",
			"mapped router port holder", "mapped router port", "tenant route", "tenant route", "referrer probe", "scoped load balancer",
			"referrer probe"}}, l)
		require.Len(t, ops, 13)
		require.Equal(t, 1, counted)
		requireScopedLBs(t, ops[:12])
		require.Equal(t, ovsdb.OperationUpdate, ops[12].Op)
	})

	t.Run("a gone switch is guarded absent by name, and collected children and a group without its ACL by scope tags", func(t *testing.T) {
		r := nlbTestRetire()
		g := r.Graph
		g.TargetSwitch, g.TargetGroup, g.Mark, g.TargetACL = nil, nil, nil, nil
		g.TargetPort.UUID = ""
		ops, l, counted, err := w.retireOps(r)
		require.NoError(t, err)
		require.Equal(t, []string{"transit switch", "target switch", "collected target port", "referrer probe", "collected mark",
			"referrer probe", "referrer probe", "collected target ACL", "referrer probe"}, l.parents[8:17])
		for i, want := range map[int]struct{ table, col, value string }{
			11: {"Logical_Switch", "name", "subnet-s"}, 12: {"Logical_Switch_Port", "name", g.TargetPort.Name},
		} {
			op := ops[i]
			require.Equal(t, want.table, op.Table)
			require.Equal(t, string(ovsdb.WaitConditionNotEqual), op.Until)
			require.Equal(t, []string{want.col}, op.Columns)
			require.Equal(t, ovsdb.Row{want.col: want.value}, op.Rows[0])
			require.Equal(t, []ovsdb.Condition{{Column: want.col, Function: ovsdb.ConditionEqual, Value: want.value}}, op.Where)
		}
		// Each collected child is guarded by a probe row that carries the
		// tags and must be the only tagged row, except the transit ACLs.
		tags := ovsdb.Condition{Column: "external_ids", Function: ovsdb.ConditionIncludes, Value: ovsdb.OvsMap{GoMap: map[any]any{"scope": "s"}}}
		for _, c := range []struct {
			at     int
			table  string
			probe  string
			except []string
		}{{13, "QoS", "nlb_retire_probe_qos", nil}, {16, "ACL", "nlb_retire_probe_acl", []string{retID('f', 1), retID('f', 2)}}} {
			require.Equal(t, ovsdb.OperationInsert, ops[c.at].Op)
			require.Equal(t, c.table, ops[c.at].Table)
			require.Equal(t, c.probe, ops[c.at].UUIDName)
			require.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"scope": "s"}}, ops[c.at].Row["external_ids"])
			where := []ovsdb.Condition{tags}
			for _, id := range c.except {
				where = append(where, ovsdb.Condition{Column: "_uuid", Function: ovsdb.ConditionNotEqual, Value: ovsdb.UUID{GoUUID: id}})
			}
			require.Equal(t, ovsdb.Operation{Op: ovsdb.OperationWait, Table: c.table, Timeout: ops[c.at+1].Timeout, Where: where,
				Columns: []string{"_uuid"}, Until: "==", Rows: []ovsdb.Row{{"_uuid": ovsdb.UUID{GoUUID: c.probe}}}}, ops[c.at+1])
			require.Equal(t, ovsdb.OperationDelete, ops[c.at+2].Op)
			require.Equal(t, c.table, ops[c.at+2].Table)
		}
		// The group keeps its ACL set, so neither its name nor its row is compared.
		for _, op := range ops[:len(ops)-counted] {
			if op.Table == "Port_Group" && op.Op == ovsdb.OperationWait {
				require.NotContains(t, []string{"name", "_uuid"}, op.Where[0].Column)
			}
		}
		effects := ops[len(ops)-counted:]
		require.Len(t, effects, 5, "no detach from a gone parent")
		require.Equal(t, r.TenantRouter.UUID, effects[0].Where[0].Value.(ovsdb.UUID).GoUUID)
		require.Equal(t, r.Router.UUID, effects[1].Where[0].Value.(ovsdb.UUID).GoUUID)
	})

	t.Run("refuses unsafe or incomplete inputs before any operation", func(t *testing.T) {
		for name, tc := range map[string]struct {
			edit func(*NLBRetire)
			want string
		}{
			"no stamp":        {func(r *NLBRetire) { r.Stamp = nil }, "needs the router UUID and a stamp"},
			"unchanged stamp": {func(r *NLBRetire) { r.Stamp = maps.Clone(r.Router.ExternalIDs) }, "stamp does not change"},
			"network prefix":  {func(r *NLBRetire) { r.Prefix = "10.0.0.0/24" }, "is not one IPv4 address"},
			"rport off the tenant": {func(r *NLBRetire) { r.TenantRouter.Ports = []string{r.Graph.TenantPort.Port.UUID} },
				"mapped attachment is not linked"},
			"VIP still answered":   {func(r *NLBRetire) { r.MappedPort.Options[NLBProxyOption] = "10.0.0.9" }, "found the VIP"},
			"service policy":       {func(r *NLBRetire) { r.Router.Policies = []string{"p"} }, "holds a policy"},
			"load balancer group":  {func(r *NLBRetire) { r.Router.LoadBalancerGroup = []string{"g"} }, "holds a load balancer group"},
			"no scope tags":        {func(r *NLBRetire) { r.LBTags = nil }, "needs the scope tags"},
			"graph out of scope":   {func(r *NLBRetire) { r.Tags = map[string]string{"alloc": "a"} }, "within its scope"},
			"unread load balancer": {func(r *NLBRetire) { r.Current = nil }, "needs the attached load balancer"},
			"second load balancer": {func(r *NLBRetire) { r.Router.LoadBalancer = append(r.Router.LoadBalancer, "x") },
				"not the router's only attachment"},
			"untagged load balancer": {func(r *NLBRetire) { r.Current.ExternalIDs = map[string]string{"scope": "other"} }, "ownership tags"},
			"seed with a port":       {func(r *NLBRetire) { r.Graph = nil }, "rows outside an owned graph"},
			"untagged graph":         {func(r *NLBRetire) { r.Tags = nil }, "needs the ownership tags"},
			"foreign tag":            {func(r *NLBRetire) { r.Graph.Routes[0].ExternalIDs = map[string]string{"scope": "t"} }, "ownership tags"},
			"extra service port": {func(r *NLBRetire) { r.Router.Ports = append(r.Router.Ports, "x") },
				"service router holds rows outside the owned graph"},
			"foreign transit port": {func(r *NLBRetire) { r.Graph.Transit.Ports = append(r.Graph.Transit.Ports, "x") },
				"transit switch holds rows outside"},
			"transit load balancer": {func(r *NLBRetire) { r.Graph.Transit.LoadBalancer = []string{"x"} }, "transit switch holds rows outside"},
			"gateway mismatch": {func(r *NLBRetire) { r.Graph.TenantPort.Port.GatewayChassis = nil },
				"exactly its gateway chassis"},
			"tenant port elsewhere": {func(r *NLBRetire) { r.TenantRouter.Ports = []string{r.MappedRouterPort.UUID} },
				"tenant transit port is not held"},
			"renamed target switch": {func(r *NLBRetire) { r.Graph.TargetSwitch.Name = "subnet-x" }, "named target switch"},
			"target port elsewhere": {func(r *NLBRetire) { r.Graph.TargetSwitch.Ports = nil }, "named target switch"},
			"mark elsewhere":        {func(r *NLBRetire) { r.Graph.TargetSwitch.QoSRules = nil }, "mark is not held"},
			"return elsewhere":      {func(r *NLBRetire) { r.TenantRouter.Policies = nil }, "return policy is not held"},
			"moved ACL": {func(r *NLBRetire) { r.Graph.TargetGroupName, r.Graph.TargetGroup.Name = "sg_2", "sg_2" },
				"does not name the target port group"},
			"ACL elsewhere": {func(r *NLBRetire) { r.Graph.TargetGroup.ACLs = nil }, "named target port group"},
			"gone switch with a read port": {func(r *NLBRetire) { r.Graph.TargetSwitch, r.Graph.Mark = nil, nil },
				"gone target switch has a collected port or mark as read"},
			"gone switch with a read mark": {func(r *NLBRetire) { r.Graph.TargetSwitch, r.Graph.TargetPort.UUID = nil, "" },
				"gone target switch has a collected port or mark as read"},
			"gone group with a read ACL": {func(r *NLBRetire) { r.Graph.TargetGroup = nil },
				"target ACL has no target port group as read"},
			"live group without its ACL":   {func(r *NLBRetire) { r.Graph.TargetACL = nil }, "does not name the target port group"},
			"policed without a group name": {func(r *NLBRetire) { r.Graph.TargetGroupName = "" }, "needs the target port group name"},
			"policy rows without transit ACLs": {func(r *NLBRetire) {
				r.Graph.TransitACLs, r.Graph.Transit.ACLs = nil, nil
			}, "policy rows need the transit ACLs"},
		} {
			r := nlbTestRetire()
			tc.edit(&r)
			ops, _, _, err := w.retireOps(r)
			require.ErrorContains(t, err, tc.want, name)
			require.Nil(t, ops, name)
		}
	})
}

func TestNLBWriterRetireResults(t *testing.T) {
	w, _ := connectNLBTestWriter(t)
	ops, l, counted, err := w.retireOps(nlbTestRetire())
	require.NoError(t, err)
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
	at := func(name string) int { return 2 + slices.Index(l.parents, name) }
	short := ok()[:len(ops)-1]
	zero := ok()
	zero[len(ops)-3].Count = 0
	commit := append(ok(), ovsdb.OperationResult{Error: "referential integrity violation"})
	tests := []struct {
		name    string
		results []ovsdb.OperationResult
		want    error
		named   string
	}{
		{"committed", ok(), nil, ""},
		{"witness changed", failAt(0, "timed out"), ErrNLBStaleAuthority, ""},
		{"load balancer changed", failAt(1, "timed out"), ErrNLBEffectDrift, ""},
		{"transit switch changed", failAt(at("transit switch"), "timed out"), ErrNLBParentChanged, "transit switch"},
		{"owned policy has another holder", failAt(at("owned policy holder"), "timed out"), ErrNLBParentChanged, "owned policy holder"},
		{"port group holds an owned row", failAt(at("port group referrer"), "timed out"), ErrNLBParentChanged, "port group referrer"},
		{"probe row refused", failAt(at("referrer probe"), "constraint violation"), ErrNLBWriteRejected, ""},
		{"effect rejected", failAt(len(ops)-counted, "constraint violation"), ErrNLBWriteRejected, ""},
		{"commit refused", commit, ErrNLBWriteRejected, ""},
		{"reply shorter than the transaction", short, ErrNLBWriteUnknown, ""},
		{"a root delete changed no row", zero, ErrNLBWriteUnknown, ""},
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

// requireScopedLBs checks that guards compare, with a probe row, that the only
// load balancers carrying the scope tags are the probe and want.
func requireScopedLBs(t *testing.T, guards []ovsdb.Operation, want ...string) {
	t.Helper()
	i := slices.IndexFunc(guards, func(op ovsdb.Operation) bool {
		return op.Table == "Load_Balancer" && op.Op == ovsdb.OperationInsert
	})
	require.GreaterOrEqual(t, i, 0)
	require.Equal(t, "nlb_retire_probe_lb", guards[i].UUIDName)
	require.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"scope": "s"}}, guards[i].Row["external_ids"])
	where := []ovsdb.Condition{{Column: "external_ids", Function: ovsdb.ConditionIncludes, Value: ovsdb.OvsMap{GoMap: map[any]any{"scope": "s"}}}}
	for _, id := range want {
		where = append(where, ovsdb.Condition{Column: "_uuid", Function: ovsdb.ConditionNotEqual, Value: ovsdb.UUID{GoUUID: id}})
	}
	require.Equal(t, ovsdb.Operation{Op: ovsdb.OperationWait, Table: "Load_Balancer", Timeout: guards[i+1].Timeout, Where: where,
		Columns: []string{"_uuid"}, Until: "==", Rows: []ovsdb.Row{{"_uuid": ovsdb.UUID{GoUUID: "nlb_retire_probe_lb"}}}}, guards[i+1])
	require.Equal(t, ovsdb.OperationDelete, guards[i+2].Op)
	require.Equal(t, "Load_Balancer", guards[i+2].Table)
}
