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

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/database/inmemory"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/ovn-kubernetes/libovsdb/server"
	"github.com/stretchr/testify/require"
)

// startNLBTestNB serves the pinned OVN 24.03.6 Northbound schema from libovsdb's
// in-memory server. That server does not qualify wait timeouts; only the lab
// server tests do.
func startNLBTestNB(t *testing.T) string {
	t.Helper()
	clientModel, err := NLBDatabaseModel()
	require.NoError(t, err)
	raw, err := os.ReadFile(filepath.Join("testdata", "ovn-nb-24.03.6.ovsschema"))
	require.NoError(t, err)
	var schema ovsdb.DatabaseSchema
	require.NoError(t, json.Unmarshal(raw, &schema))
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

// witnessCols are the service router columns that each write compares.
var witnessCols = []string{"name", "external_ids", "load_balancer", "ports", "static_routes"}

// nlbTestTopology is a closed topology with one return route.
// nlbTestPolicy is the policy of nlbTestTopology in the lab's rule shapes.
func nlbTestPolicy() NLBPolicy {
	tags := map[string]string{"scope": "s"}
	ten := `inport == "lsp-s-ten" && ip4.dst == 10.0.0.9`
	return NLBPolicy{
		TransitACLs: []NLBACL{
			{Direction: "from-lport", Priority: 1000, Match: ten, Action: "drop", ExternalIDs: tags},
			{Direction: "from-lport", Priority: 1100, Match: ten + " && ip4.src == 10.0.0.0/24 && tcp && tcp.dst == 80", Action: "allow", ExternalIDs: tags},
		},
		TargetACL: NLBACL{Direction: "to-lport", Priority: 1000, Action: "allow-related", Label: 1, ExternalIDs: tags,
			Match: `outport == @sg_1 && inport == "lsp-s-tgt" && ip4.dst == 10.0.1.4 && tcp && tcp.dst == 8080`},
		Mark: NLBQoS{Direction: "from-lport", Priority: 100, Action: map[string]int{"mark": 1}, ExternalIDs: tags,
			Match: `inport == "port-eni-1" && ct.est && ct.rpl && ct_label.label == 1`},
		Return: nbdb.LogicalRouterPolicy{Priority: 100, Action: "reroute", Nexthops: []string{"169.254.0.2"}, ExternalIDs: tags,
			Match: `inport == "rtr-subnet-1" && pkt.mark == 1`},
	}
}

func nlbTestTopology() NLBTopology {
	tags := map[string]string{"scope": "s"}
	gc := func(port string) *nbdb.GatewayChassis {
		return &nbdb.GatewayChassis{Name: port + "-ch1", ChassisName: "ch1", Priority: 20, ExternalIDs: tags}
	}
	rp := func(name, net string, gw bool) NLBRouterPort {
		p := NLBRouterPort{Port: nbdb.LogicalRouterPort{Name: name, MAC: "0a:00:00:00:00:01", Networks: []string{net}, ExternalIDs: tags}}
		if gw {
			p.Gateway = gc(name)
		}
		return p
	}
	sp := func(rp string) nbdb.LogicalSwitchPort {
		return nbdb.LogicalSwitchPort{Name: "lsp-" + rp, Type: "router", Addresses: []string{"router"},
			Options: map[string]string{"router-port": rp}, ExternalIDs: tags}
	}
	return NLBTopology{
		Transit:      NLBSwitch{Name: "s-transit", ExternalIDs: tags},
		TransitPorts: []nbdb.LogicalSwitchPort{sp("s-ten"), sp("s-svc")},
		TenantPort:   rp("s-ten", "169.254.0.1/30", true),
		ServicePorts: []NLBRouterPort{rp("s-svc", "169.254.0.2/30", true), rp("s-tgt", "10.0.1.250/24", false)},
		TargetPort:   sp("s-tgt"),
		Routes:       []nbdb.LogicalRouterStaticRoute{{IPPrefix: "10.0.0.0/24", Nexthop: "169.254.0.1", ExternalIDs: tags}},
	}
}

// nlbTestClosure is the closed attachment of VIP 10.0.0.9 on mapped subnet m,
// whose port answers ARP for another address.
func nlbTestClosure() *NLBVIPClosure {
	ids := map[string]string{"spinifex:subnet_id": "subnet-m"}
	return &NLBVIPClosure{Prefix: "10.0.0.9/32",
		MappedSwitch: NLBSwitch{UUID: "e0000000-0000-0000-0000-000000000002", Name: "subnet-subnet-m",
			Ports: []string{"e0000000-0000-0000-0000-000000000001"}, ExternalIDs: ids},
		MappedPort: nbdb.LogicalSwitchPort{UUID: "e0000000-0000-0000-0000-000000000001", Name: "rtr-port-subnet-m", Type: "router",
			Addresses: []string{"router"}, Options: map[string]string{"router-port": "rtr-subnet-m", NLBProxyOption: "10.0.0.77"}, ExternalIDs: ids},
		MappedRouterPort: nbdb.LogicalRouterPort{UUID: "f0000000-0000-0000-0000-000000000001", Name: "rtr-subnet-m",
			Networks: []string{"10.0.0.1/24"}, ExternalIDs: ids},
	}
}

// requireClosureGuards checks that ops, from index i, compare the closed
// attachment c and that no route of tenant holds the VIP in either form.
func requireClosureGuards(t *testing.T, ops []ovsdb.Operation, i int, c *NLBVIPClosure, tenant *NLBRouter) {
	t.Helper()
	requireWait(t, ops[i], "Logical_Switch", c.MappedSwitch.UUID, "name", "external_ids", "ports")
	requireWait(t, ops[i+1], "Logical_Switch_Port", c.MappedPort.UUID, "name", "type", "addresses", "options", "external_ids", "enabled")
	require.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"router-port": "rtr-subnet-m", NLBProxyOption: "10.0.0.77"}}, ops[i+1].Rows[0]["options"])
	requireWait(t, ops[i+2], "Logical_Router_Port", c.MappedRouterPort.UUID, "name", "external_ids", "networks")
	n := i + 3
	for _, id := range tenant.StaticRoutes {
		for _, prefix := range []string{"10.0.0.9/32", "10.0.0.9"} {
			op := ops[n]
			n++
			require.Equal(t, "Logical_Router_Static_Route", op.Table)
			require.Equal(t, string(ovsdb.WaitConditionNotEqual), op.Until, "no tenant route holds the VIP")
			require.ElementsMatch(t, []ovsdb.Condition{
				{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: id}},
				{Column: "ip_prefix", Function: ovsdb.ConditionEqual, Value: prefix},
			}, op.Where)
			require.Zero(t, *op.Timeout)
		}
	}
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
		requireWait(t, ops[0], "Logical_Router", router.UUID, witnessCols...)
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
		requireWait(t, ops[0], "Logical_Router", router.UUID, witnessCols...)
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

	t.Run("topology guards both parents before any effect and attaches exact elements", func(t *testing.T) {
		seed := router
		seed.LoadBalancer = nil
		tenant := &NLBRouter{UUID: "55555555-5555-5555-5555-555555555555", Name: "vpc-r", Ports: []string{"66666666-6666-6666-6666-666666666666"},
			StaticRoutes: []string{"f0000000-0000-0000-0000-000000000002"}, ExternalIDs: map[string]string{"spinifex:vpc_id": "vpc-1"}}
		target := &NLBSwitch{UUID: "77777777-7777-7777-7777-777777777777", Name: "subnet-s", Ports: []string{"88888888-8888-8888-8888-888888888888"},
			ExternalIDs: map[string]string{"spinifex:subnet_id": "subnet-1"}}
		topo := nlbTestTopology()
		closed := nlbTestClosure()
		wr := NLBWrite{Router: seed, Stamp: stamp, Effect: effect, Topology: &topo, TenantRouter: tenant, TargetSwitch: target, Closed: closed}
		ops, err := w.guardedOps(wr)
		require.NoError(t, err)
		require.Equal(t, nlbLayout{parents: []string{"tenant router", "target switch", "mapped switch", "mapped switch port",
			"mapped router port", "tenant route", "tenant route"}, absent: 1}, guardLayout(wr))

		requireWait(t, ops[0], "Logical_Router", seed.UUID, witnessCols...)
		requireWait(t, ops[1], "Logical_Router", tenant.UUID, "name", "external_ids", "ports", "policies", "static_routes")
		requireWait(t, ops[2], "Logical_Switch", target.UUID, "name", "external_ids", "ports", "qos_rules")
		requireClosureGuards(t, ops, 3, closed, tenant)
		free := ops[8]
		require.Equal(t, ovsdb.OperationWait, free.Op)
		require.Equal(t, "Logical_Switch", free.Table)
		require.Equal(t, []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: "s-transit"}}, free.Where)
		require.Equal(t, string(ovsdb.WaitConditionNotEqual), free.Until)
		require.NotNil(t, free.Timeout)
		require.Zero(t, *free.Timeout)
		require.Equal(t, []string{"name"}, free.Columns)
		require.Equal(t, []ovsdb.Row{{"name": "s-transit"}}, free.Rows, "the wait fails while any row holds the transit name")
		for _, op := range ops[9:] {
			require.NotEqual(t, ovsdb.OperationWait, op.Op, "no guard follows an effect")
		}
		inserted := map[string]int{}
		for _, op := range ops {
			if op.Op == ovsdb.OperationInsert {
				inserted[op.Table]++
			}
		}
		require.Equal(t, map[string]int{"Load_Balancer": 1, "Gateway_Chassis": 2, "Logical_Router_Port": 3,
			"Logical_Switch_Port": 3, "Logical_Switch": 1, "Logical_Router_Static_Route": 1}, inserted)

		mutates := map[string][]ovsdb.Mutation{}
		for _, op := range ops {
			if op.Op == ovsdb.OperationMutate {
				mutates[op.Where[0].Value.(ovsdb.UUID).GoUUID] = op.Mutations
			}
		}
		require.Len(t, mutates, 3, "the closed attachment and the tenant routes are compared, never changed")
		for _, id := range []string{tenant.UUID, target.UUID} {
			require.Len(t, mutates[id], 1)
			require.Equal(t, "ports", mutates[id][0].Column)
			require.Equal(t, ovsdb.MutateOperationInsert, mutates[id][0].Mutator)
			require.Len(t, mutates[id][0].Value.(ovsdb.OvsSet).GoSet, 1, "a parent gains exactly one element")
		}
		cols := []string{}
		for _, m := range mutates[seed.UUID] {
			require.Equal(t, ovsdb.MutateOperationInsert, m.Mutator)
			cols = append(cols, m.Column)
		}
		require.ElementsMatch(t, []string{"load_balancer", "ports", "static_routes"}, cols)

		last := ops[len(ops)-1]
		require.Equal(t, ovsdb.OperationUpdate, last.Op)
		require.Equal(t, ops[0].Where, last.Where)
		require.Equal(t, ovsdb.Row{"external_ids": ovsdb.OvsMap{GoMap: map[any]any{"k": "new"}}}, last.Row)

		_, err = w.guardedOps(NLBWrite{Router: seed, Stamp: stamp, Effect: effect, Topology: &topo, TenantRouter: tenant, Closed: closed})
		require.ErrorContains(t, err, "needs the tenant router and target switch")
		_, err = w.guardedOps(NLBWrite{Router: seed, Stamp: stamp, Effect: effect, Topology: &topo, TenantRouter: tenant, TargetSwitch: target})
		require.ErrorContains(t, err, "needs the closed VIP's mapped attachment")
		_, err = w.guardedOps(NLBWrite{Router: seed, Stamp: stamp, Effect: effect, Closed: closed})
		require.ErrorContains(t, err, "needs the closed VIP's mapped attachment", "a load balancer write carries no closure")
		for name, edit := range map[string]func(*NLBVIPClosure){
			"prefix":             func(c *NLBVIPClosure) { c.Prefix = "" },
			"mapped switch":      func(c *NLBVIPClosure) { c.MappedSwitch.UUID = "" },
			"mapped port":        func(c *NLBVIPClosure) { c.MappedPort.UUID = "" },
			"mapped router port": func(c *NLBVIPClosure) { c.MappedRouterPort.UUID = "" },
		} {
			c := *nlbTestClosure()
			edit(&c)
			wr := wr
			wr.Closed = &c
			_, err = w.guardedOps(wr)
			require.ErrorContains(t, err, "closed VIP needs the route prefix", name)
		}
	})

	tenant := &NLBRouter{UUID: "55555555-5555-5555-5555-555555555555", Name: "vpc-r", Ports: []string{"66666666-6666-6666-6666-666666666666"},
		Policies: []string{"99999999-9999-9999-9999-999999999999"}, ExternalIDs: map[string]string{"spinifex:vpc_id": "vpc-1"}}
	target := &NLBSwitch{UUID: "77777777-7777-7777-7777-777777777777", Name: "subnet-s", Ports: []string{"88888888-8888-8888-8888-888888888888"},
		QoSRules: []string{"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"}, ExternalIDs: map[string]string{"spinifex:subnet_id": "subnet-1"}}
	group := &nbdb.PortGroup{UUID: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", Name: "sg_1",
		Ports: []string{"88888888-8888-8888-8888-888888888888"}, ACLs: []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"}}
	targetPort := &nbdb.LogicalSwitchPort{UUID: "88888888-8888-8888-8888-888888888888", Name: "port-eni-1",
		Addresses: []string{"0a:00:00:00:00:04 10.0.1.4"}, ExternalIDs: map[string]string{"spinifex:eni_id": "eni-1"}}
	returnPort := &nbdb.LogicalRouterPort{UUID: "66666666-6666-6666-6666-666666666666", Name: "rtr-subnet-1",
		Networks: []string{"10.0.1.1/24"}, ExternalIDs: map[string]string{"spinifex:subnet_id": "subnet-1"}}
	targetPortCols := []string{"name", "type", "external_ids", "addresses", "enabled"}
	returnPortCols := []string{"name", "external_ids", "networks"}
	policyNames := []string{"tenant router", "target switch", "target port group", "target port", "tenant return port"}
	closedNames := []string{"mapped switch", "mapped switch port", "mapped router port"}
	// mutationsOf groups the mutations of ops by the UUID of the row they change.
	mutationsOf := func(ops []ovsdb.Operation) map[string][]ovsdb.Mutation {
		out := map[string][]ovsdb.Mutation{}
		for _, op := range ops {
			if op.Op == ovsdb.OperationMutate {
				id := op.Where[0].Value.(ovsdb.UUID).GoUUID
				out[id] = append(out[id], op.Mutations...)
			}
		}
		return out
	}
	requireInsert := func(t *testing.T, m []ovsdb.Mutation, col string, n int) {
		t.Helper()
		i := slices.IndexFunc(m, func(m ovsdb.Mutation) bool { return m.Column == col })
		require.GreaterOrEqual(t, i, 0, "a %s mutation", col)
		require.Equal(t, ovsdb.MutateOperationInsert, m[i].Mutator)
		require.Len(t, m[i].Value.(ovsdb.OvsSet).GoSet, n, "%s gains exactly %d elements", col, n)
	}

	t.Run("policy with a new topology guards every shared row and creates the transit with its rules", func(t *testing.T) {
		seed := router
		seed.LoadBalancer = nil
		topo, policy := nlbTestTopology(), nlbTestPolicy()
		closed := nlbTestClosure()
		wr := NLBWrite{Router: seed, Stamp: stamp, Effect: effect, Topology: &topo, TenantRouter: tenant, TargetSwitch: target,
			Policy: &policy, TargetGroup: group, TargetPort: targetPort, ReturnPort: returnPort, Closed: closed}
		ops, err := w.guardedOps(wr)
		require.NoError(t, err)
		require.Equal(t, nlbLayout{parents: append(slices.Clone(policyNames), closedNames...), absent: 1}, guardLayout(wr))
		requireWait(t, ops[1], "Logical_Router", tenant.UUID, "name", "external_ids", "ports", "policies", "static_routes")
		requireWait(t, ops[2], "Logical_Switch", target.UUID, "name", "external_ids", "ports", "qos_rules")
		requireWait(t, ops[3], "Port_Group", group.UUID, "name", "external_ids", "ports", "acls")
		requireWait(t, ops[4], "Logical_Switch_Port", targetPort.UUID, targetPortCols...)
		requireWait(t, ops[5], "Logical_Router_Port", returnPort.UUID, returnPortCols...)
		requireClosureGuards(t, ops, 6, closed, tenant)
		require.Equal(t, string(ovsdb.WaitConditionNotEqual), ops[9].Until, "the transit name guard is last")
		for _, op := range ops[10:] {
			require.NotEqual(t, ovsdb.OperationWait, op.Op, "no guard follows an effect")
		}
		inserted := map[string]int{}
		var transit ovsdb.Operation
		for _, op := range ops {
			if op.Op == ovsdb.OperationInsert {
				inserted[op.Table]++
				if op.Table == "Logical_Switch" {
					transit = op
				}
			}
		}
		require.Equal(t, map[string]int{"Load_Balancer": 1, "Gateway_Chassis": 2, "Logical_Router_Port": 3,
			"Logical_Switch_Port": 3, "Logical_Switch": 1, "Logical_Router_Static_Route": 1,
			"ACL": 3, "QoS": 1, "Logical_Router_Policy": 1}, inserted)
		require.Len(t, transit.Row["acls"].(ovsdb.OvsSet).GoSet, 2, "the new transit switch holds both transit rules")

		m := mutationsOf(ops)
		requireInsert(t, m[group.UUID], "acls", 1)
		requireInsert(t, m[target.UUID], "qos_rules", 1)
		requireInsert(t, m[target.UUID], "ports", 1)
		requireInsert(t, m[tenant.UUID], "policies", 1)
		requireInsert(t, m[tenant.UUID], "ports", 1)
		require.Len(t, m, 4, "the witness, tenant router, target switch and port group")
	})

	t.Run("policy on an adopted topology guards the transit switch and attaches its rules", func(t *testing.T) {
		policy := nlbTestPolicy()
		transit := &NLBSwitch{UUID: "dddddddd-dddd-dddd-dddd-dddddddddddd", Name: "s-transit",
			Ports: []string{"eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"}, ExternalIDs: map[string]string{"scope": "s"}}
		cur := NLBLoadBalancer{UUID: router.LoadBalancer[0], Name: "s", Vips: effect.Vips, Protocol: nlbTestTCP()}
		closed := nlbTestClosure()
		wr := NLBWrite{Router: router, Stamp: stamp, Current: &cur, Effect: effect, TenantRouter: tenant, TargetSwitch: target,
			Policy: &policy, TargetGroup: group, TargetPort: targetPort, ReturnPort: returnPort, Transit: transit, Closed: closed}
		ops, err := w.guardedOps(wr)
		require.NoError(t, err)
		require.Equal(t, nlbLayout{lbGuard: true, parents: append(append(slices.Clone(policyNames), "transit switch"), closedNames...)}, guardLayout(wr))
		requireWait(t, ops[2], "Logical_Router", tenant.UUID, "name", "external_ids", "ports", "policies", "static_routes")
		requireWait(t, ops[3], "Logical_Switch", target.UUID, "name", "external_ids", "ports", "qos_rules")
		requireWait(t, ops[4], "Port_Group", group.UUID, "name", "external_ids", "ports", "acls")
		requireWait(t, ops[5], "Logical_Switch_Port", targetPort.UUID, targetPortCols...)
		requireWait(t, ops[6], "Logical_Router_Port", returnPort.UUID, returnPortCols...)
		requireWait(t, ops[7], "Logical_Switch", transit.UUID, "name", "external_ids", "ports", "acls")
		requireClosureGuards(t, ops, 8, closed, tenant)
		for _, op := range ops[11:] {
			require.NotEqual(t, ovsdb.OperationWait, op.Op, "no guard follows an effect")
		}
		m := mutationsOf(ops)
		requireInsert(t, m[transit.UUID], "acls", 2)
		require.Len(t, m[transit.UUID], 1)
		require.Equal(t, []ovsdb.Mutation{m[tenant.UUID][0]}, m[tenant.UUID], "the tenant router gains only the return policy")
		requireInsert(t, m[tenant.UUID], "policies", 1)
		require.Len(t, m[target.UUID], 1)
		requireInsert(t, m[target.UUID], "qos_rules", 1)
		require.NotContains(t, m, router.UUID, "an adopted topology does not change the witness's references")
	})

	t.Run("refuses a policy write without its shared rows as read", func(t *testing.T) {
		policy := nlbTestPolicy()
		_, err := w.guardedOps(NLBWrite{Router: router, Stamp: stamp, Effect: effect, Policy: &policy})
		require.ErrorContains(t, err, "needs the tenant router and target switch")
		_, err = w.guardedOps(NLBWrite{Router: router, Stamp: stamp, Effect: effect, Policy: &policy,
			TenantRouter: tenant, TargetSwitch: target})
		require.ErrorContains(t, err, "needs the target port group, target port and tenant return port")
		_, err = w.guardedOps(NLBWrite{Router: router, Stamp: stamp, Effect: effect, Policy: &policy,
			TenantRouter: tenant, TargetSwitch: target, TargetGroup: group, TargetPort: targetPort})
		require.ErrorContains(t, err, "needs the target port group, target port and tenant return port")
		_, err = w.guardedOps(NLBWrite{Router: router, Stamp: stamp, Effect: effect, Policy: &policy,
			TenantRouter: tenant, TargetSwitch: target, TargetGroup: group, ReturnPort: returnPort})
		require.ErrorContains(t, err, "needs the target port group, target port and tenant return port")
		_, err = w.guardedOps(NLBWrite{Router: router, Stamp: stamp, Effect: effect, Policy: &policy,
			TenantRouter: tenant, TargetSwitch: target, TargetGroup: group, TargetPort: targetPort, ReturnPort: returnPort})
		require.ErrorContains(t, err, "needs the transit switch")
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

// The reads decode the model rows, and a current create then update keep one
// load balancer. Refusal of a changed row is shown only on the lab server.
func TestNLBWriterAppliesAndReads(t *testing.T) {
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

// A topology write creates the owned graph and attaches it to the witness and
// both parents, and ReadGraph returns exactly the scope's rows.
func TestNLBWriterAppliesAndReadsTopology(t *testing.T) {
	w, ctx := connectNLBTestWriter(t)
	create := func(m model.Model) string {
		ops, err := w.client.Create(m)
		require.NoError(t, err)
		res, err := w.client.Transact(ctx, ops...)
		require.NoError(t, err)
		_, err = ovsdb.CheckOperationResults(res, ops)
		require.NoError(t, err)
		return res[0].UUID.GoUUID
	}
	witness := create(&NLBRouter{Name: "s", ExternalIDs: map[string]string{"gen": "0"}})
	tenantID := create(&NLBRouter{Name: "vpc-r", ExternalIDs: map[string]string{"spinifex:vpc_id": "vpc-1"}})
	targetID := create(&NLBSwitch{Name: "subnet-s", ExternalIDs: map[string]string{"spinifex:subnet_id": "subnet-1"}})
	create(&NLBSwitch{Name: "unrelated", ExternalIDs: map[string]string{"scope": "other"}})
	// The closed VIP's mapped attachment, which each write compares and keeps.
	// Each port is created with the row that holds it, so it is not collected.
	withParent := func(child, parent model.Model) (string, string) {
		ops, err := w.client.Create(child)
		require.NoError(t, err)
		held, err := w.client.Create(parent)
		require.NoError(t, err)
		ops = append(ops, held...)
		res, err := w.client.Transact(ctx, ops...)
		require.NoError(t, err)
		_, err = ovsdb.CheckOperationResults(res, ops)
		require.NoError(t, err)
		return res[0].UUID.GoUUID, res[1].UUID.GoUUID
	}
	closed := nlbTestClosure()
	closed.MappedPort.UUID, closed.MappedSwitch.UUID = "mapped_port", "mapped_switch"
	closed.MappedSwitch.Ports = []string{"mapped_port"}
	closed.MappedPort.UUID, closed.MappedSwitch.UUID = withParent(&closed.MappedPort, &closed.MappedSwitch)
	closed.MappedSwitch.Ports = []string{closed.MappedPort.UUID}
	closed.MappedRouterPort.UUID = "mapped_rport"
	closed.MappedRouterPort.UUID, _ = withParent(&closed.MappedRouterPort, &NLBRouter{Name: "vpc-m", Ports: []string{"mapped_rport"}})

	empty, err := w.ReadGraph(ctx, "scope", "s")
	require.NoError(t, err)
	require.True(t, empty.Empty())
	switches, err := w.ReadSwitches(ctx, "subnet-s")
	require.NoError(t, err)
	require.Len(t, switches, 1)
	require.Equal(t, targetID, switches[0].UUID)

	svc, err := w.ReadRouter(ctx, witness)
	require.NoError(t, err)
	tenant, err := w.ReadRouter(ctx, tenantID)
	require.NoError(t, err)
	topo := nlbTestTopology()
	effect := NLBLoadBalancer{Name: "s", Vips: map[string]string{"10.0.0.9:80": "10.0.1.4:8080"},
		Protocol: nlbTestTCP(), ExternalIDs: map[string]string{"scope": "s"}}
	_, err = w.Apply(ctx, NLBWrite{Router: *svc, Stamp: map[string]string{"gen": "1"}, Effect: effect,
		Topology: &topo, TenantRouter: tenant, TargetSwitch: &switches[0], Closed: closed})
	require.NoError(t, err)

	g, err := w.ReadGraph(ctx, "scope", "s")
	require.NoError(t, err)
	require.Len(t, g.Switches, 1)
	require.Len(t, g.SwitchPorts, 3)
	require.Len(t, g.RouterPorts, 3)
	require.Len(t, g.Gateways, 2)
	require.Len(t, g.StaticRoutes, 1)
	require.Len(t, g.Switches[0].Ports, 2)
	byName := map[string]string{}
	for _, p := range g.RouterPorts {
		byName[p.Name] = p.UUID
	}
	for _, p := range g.SwitchPorts {
		byName[p.Name] = p.UUID
	}

	svc, err = w.ReadRouter(ctx, witness)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{byName["s-svc"], byName["s-tgt"]}, svc.Ports)
	require.Equal(t, []string{g.StaticRoutes[0].UUID}, svc.StaticRoutes)
	require.Len(t, svc.LoadBalancer, 1)
	tenant, err = w.ReadRouter(ctx, tenantID)
	require.NoError(t, err)
	require.Equal(t, []string{byName["s-ten"]}, tenant.Ports)
	switches, err = w.ReadSwitches(ctx, "subnet-s")
	require.NoError(t, err)
	require.Equal(t, []string{byName["lsp-s-tgt"]}, switches[0].Ports)
	other, err := w.ReadGraph(ctx, "scope", "other")
	require.NoError(t, err)
	require.Len(t, other.Switches, 1)
	require.Empty(t, other.Switches[0].Ports)

	// A later write adopts the topology and attaches the policy to its rows.
	groupID := create(&nbdb.PortGroup{Name: "sg_1", Ports: []string{byName["lsp-s-tgt"]}})
	groups, err := w.ReadPortGroups(ctx, "sg_1")
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, groupID, groups[0].UUID)
	ports, err := w.ReadSwitchPorts(ctx, "lsp-s-tgt")
	require.NoError(t, err)
	require.Len(t, ports, 1)
	rports, err := w.ReadRouterPorts(ctx, "s-ten")
	require.NoError(t, err)
	require.Len(t, rports, 1)
	require.Equal(t, byName["s-ten"], rports[0].UUID)
	svc, err = w.ReadRouter(ctx, witness)
	require.NoError(t, err)
	cur := NLBLoadBalancer{UUID: svc.LoadBalancer[0], Name: "s", Vips: effect.Vips, Protocol: nlbTestTCP(), ExternalIDs: effect.ExternalIDs}
	policy := nlbTestPolicy()
	_, err = w.Apply(ctx, NLBWrite{Router: *svc, Stamp: map[string]string{"gen": "2"}, Current: &cur, Effect: effect,
		TenantRouter: tenant, TargetSwitch: &switches[0], Policy: &policy, TargetGroup: &groups[0],
		TargetPort: &ports[0], ReturnPort: &rports[0], Transit: &g.Switches[0], Closed: closed})
	require.NoError(t, err)

	g, err = w.ReadGraph(ctx, "scope", "s")
	require.NoError(t, err)
	require.Len(t, g.ACLs, 3)
	require.Len(t, g.QoS, 1)
	require.Len(t, g.Policies, 1)
	require.Equal(t, map[string]int{"mark": 1}, g.QoS[0].Action)
	require.Equal(t, []string{"169.254.0.2"}, g.Policies[0].Nexthops)
	acl := map[string]NLBACL{}
	for _, a := range g.ACLs {
		acl[a.Action] = a
	}
	require.Equal(t, 1, acl["allow-related"].Label, "the service ingress carries the reply label")
	require.ElementsMatch(t, []string{acl["drop"].UUID, acl["allow"].UUID}, g.Switches[0].ACLs)
	groups, err = w.ReadPortGroups(ctx, "sg_1")
	require.NoError(t, err)
	require.Equal(t, []string{acl["allow-related"].UUID}, groups[0].ACLs)
	switches, err = w.ReadSwitches(ctx, "subnet-s")
	require.NoError(t, err)
	require.Equal(t, []string{g.QoS[0].UUID}, switches[0].QoSRules)
	tenant, err = w.ReadRouter(ctx, tenantID)
	require.NoError(t, err)
	require.Equal(t, []string{g.Policies[0].UUID}, tenant.Policies)
	require.Equal(t, []string{byName["s-ten"]}, tenant.Ports, "the tenant router keeps its transit port")
	require.Empty(t, tenant.StaticRoutes, "the closure adds no tenant route")
	mapped, err := w.ReadSwitchPorts(ctx, closed.MappedPort.Name)
	require.NoError(t, err)
	require.Len(t, mapped, 1)
	require.Equal(t, closed.MappedPort.Options, mapped[0].Options, "the closure keeps the proxy value")
}
