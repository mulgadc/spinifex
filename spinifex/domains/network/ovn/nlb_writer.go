package ovn

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// Guarded NLB write outcomes. Each one leaves the pass incomplete; the next
// pass reads the router and the load balancer again before it writes.
var (
	// ErrNLBStaleAuthority: the router witness no longer matches the prepared row.
	ErrNLBStaleAuthority = errors.New("ovn: NLB router witness changed after it was read")
	// ErrNLBEffectDrift: the owned load balancer no longer matches the prepared row.
	ErrNLBEffectDrift = errors.New("ovn: owned NLB load balancer changed after it was read")
	// ErrNLBParentChanged: a shared row the write attaches to or depends on no
	// longer matches the prepared row. The error names the row.
	ErrNLBParentChanged = errors.New("ovn: NLB shared parent changed after it was read")
	// ErrNLBNameTaken: another row took the name of an owned row that the
	// write creates.
	ErrNLBNameTaken = errors.New("ovn: NLB owned row name is taken")
	// ErrNLBWriteRejected: the server refused an operation other than a guard.
	ErrNLBWriteRejected = errors.New("ovn: NLB write rejected")
	// ErrNLBWriteUnknown: no complete reply arrived, so the write may have committed.
	ErrNLBWriteUnknown = errors.New("ovn: NLB write outcome unknown")
)

// NLBRouter is the guarded writer's view of a Logical_Router. The service
// router is the witness, and the tenant router is a shared parent.
type NLBRouter struct {
	UUID              string            `ovsdb:"_uuid"`
	Name              string            `ovsdb:"name"`
	LoadBalancer      []string          `ovsdb:"load_balancer"`
	LoadBalancerGroup []string          `ovsdb:"load_balancer_group"`
	Ports             []string          `ovsdb:"ports"`
	StaticRoutes      []string          `ovsdb:"static_routes"`
	Policies          []string          `ovsdb:"policies"`
	ExternalIDs       map[string]string `ovsdb:"external_ids"`
}

// NLBLoadBalancer is the guarded writer's view of a Load_Balancer.
type NLBLoadBalancer struct {
	UUID        string            `ovsdb:"_uuid"`
	Name        string            `ovsdb:"name"`
	Vips        map[string]string `ovsdb:"vips"`
	Protocol    *string           `ovsdb:"protocol"`
	ExternalIDs map[string]string `ovsdb:"external_ids"`
}

// NLBDatabaseModel is the model of the guarded NLB writer. It is separate
// from nbdb.FullDatabaseModel, so ordinary clients keep their schema.
func NLBDatabaseModel() (model.ClientDBModel, error) {
	return model.NewClientDBModel("OVN_Northbound", map[string]model.Model{
		"Logical_Router":              &NLBRouter{},
		"Load_Balancer":               &NLBLoadBalancer{},
		"Logical_Switch":              &NLBSwitch{},
		"ACL":                         &NLBACL{},
		"QoS":                         &NLBQoS{},
		"Port_Group":                  &nbdb.PortGroup{},
		"Logical_Router_Policy":       &nbdb.LogicalRouterPolicy{},
		"Logical_Switch_Port":         &nbdb.LogicalSwitchPort{},
		"Logical_Router_Port":         &nbdb.LogicalRouterPort{},
		"Logical_Router_Static_Route": &nbdb.LogicalRouterStaticRoute{},
		"Gateway_Chassis":             &nbdb.GatewayChassis{},
		"Load_Balancer_Group":         &NLBLoadBalancerGroup{},
		"NAT":                         &NLBNAT{},
	})
}

// NLBRouterPort is an owned router port and its one gateway chassis, if any.
type NLBRouterPort struct {
	Port    nbdb.LogicalRouterPort
	Gateway *nbdb.GatewayChassis
}

// NLBTopology is the closed service topology of one mapping: a transit switch
// between the tenant and service routers, and the service router's port on
// the target switch. Rows carry no UUIDs or references; Apply links them.
type NLBTopology struct {
	Transit NLBSwitch
	// TransitPorts are the transit switch's router-type ports.
	TransitPorts []nbdb.LogicalSwitchPort
	// TenantPort joins the tenant router to the transit switch.
	TenantPort NLBRouterPort
	// ServicePorts are the service router's transit and target ports.
	ServicePorts []NLBRouterPort
	// TargetPort is the target switch's router-type port to the service router.
	TargetPort nbdb.LogicalSwitchPort
	// Routes are the service router's static routes.
	Routes []nbdb.LogicalRouterStaticRoute
}

// NLBGraph is every row of the owned topology tables that a scope tags.
type NLBGraph struct {
	Switches     []NLBSwitch
	SwitchPorts  []nbdb.LogicalSwitchPort
	RouterPorts  []nbdb.LogicalRouterPort
	Gateways     []nbdb.GatewayChassis
	StaticRoutes []nbdb.LogicalRouterStaticRoute
	ACLs         []NLBACL
	QoS          []NLBQoS
	Policies     []nbdb.LogicalRouterPolicy
}

// Empty reports a graph with no rows.
func (g NLBGraph) Empty() bool {
	return g.TopologyEmpty() && g.PolicyEmpty()
}

// TopologyEmpty reports a graph with no topology rows.
func (g NLBGraph) TopologyEmpty() bool {
	return len(g.Switches)+len(g.SwitchPorts)+len(g.RouterPorts)+len(g.Gateways)+len(g.StaticRoutes) == 0
}

// PolicyEmpty reports a graph with no policy rows.
func (g NLBGraph) PolicyEmpty() bool {
	return len(g.ACLs)+len(g.QoS)+len(g.Policies) == 0
}

// NLBWrite is one prepared guarded write. Router and Current are the rows as
// read; the transaction aborts when either changed before it commits.
type NLBWrite struct {
	Router NLBRouter
	// Stamp replaces the router's external IDs in the same transaction.
	Stamp map[string]string
	// Current is the owned load balancer to update, or nil to create Effect.
	Current *NLBLoadBalancer
	// Effect is the wanted name, VIPs, protocol and external IDs.
	Effect NLBLoadBalancer
	// Topology, when set, is created with the write. TenantRouter and
	// TargetSwitch are then its shared parents as read, compared in the transaction.
	Topology     *NLBTopology
	TenantRouter *NLBRouter
	TargetSwitch *NLBSwitch
	// Policy, when set, is created with the write. TargetGroup, TargetPort and
	// ReturnPort are the target's port group, its ENI port and the tenant router's
	// target subnet port as read; Transit is the transit switch as read when the
	// write does not create it. Each is compared in the transaction.
	Policy      *NLBPolicy
	TargetGroup *nbdb.PortGroup
	TargetPort  *nbdb.LogicalSwitchPort
	ReturnPort  *nbdb.LogicalRouterPort
	Transit     *NLBSwitch
	// Closed is the closed VIP's mapped attachment as read. A topology or
	// policy write needs it and compares it with the tenant router's routes.
	Closed *NLBVIPClosure
	// Publish, when set, publishes the VIP of the realized topology and policy.
	// The policy parents above are then compared as read, Transit included.
	Publish *NLBPublish
}

// NLBWriter sends guarded NLB writes over its own Northbound connection.
type NLBWriter struct {
	client  client.Client
	dbModel model.DatabaseModel
}

// ConnectNLBWriter opens a connection with the NLB model and no monitor. It
// fails when the server schema lacks Load_Balancer or the router's load_balancer.
func ConnectNLBWriter(ctx context.Context, endpoint string) (*NLBWriter, error) {
	clientModel, err := NLBDatabaseModel()
	if err != nil {
		return nil, fmt.Errorf("NLB database model: %w", err)
	}
	c, err := client.NewOVSDBClient(clientModel, client.WithEndpoint(endpoint))
	if err != nil {
		return nil, fmt.Errorf("NLB OVSDB client: %w", err)
	}
	if err := c.Connect(ctx); err != nil {
		return nil, fmt.Errorf("connect NLB writer to %s: %w", endpoint, err)
	}
	dbModel, errs := model.NewDatabaseModel(c.Schema(), clientModel)
	if len(errs) > 0 {
		c.Close()
		return nil, fmt.Errorf("NLB database model: %w", errors.Join(errs...))
	}
	return &NLBWriter{client: c, dbModel: dbModel}, nil
}

// Close ends the writer's connection.
func (w *NLBWriter) Close() { w.client.Close() }

// ReadRouter returns the router with uuid from the server, or nil when the
// server has no such row.
func (w *NLBWriter) ReadRouter(ctx context.Context, uuid string) (*NLBRouter, error) {
	rows, err := w.selectRows(ctx, "Logical_Router",
		ovsdb.Condition{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: uuid}})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	r := &NLBRouter{}
	if err := w.decode("Logical_Router", rows[0], r); err != nil {
		return nil, err
	}
	return r, nil
}

// ReadRouters returns, from the server, every router named name. Router names
// have no unique index, so a caller must handle more than one row.
func (w *NLBWriter) ReadRouters(ctx context.Context, name string) ([]NLBRouter, error) {
	rows, err := w.selectRows(ctx, "Logical_Router",
		ovsdb.Condition{Column: "name", Function: ovsdb.ConditionEqual, Value: name})
	if err != nil {
		return nil, err
	}
	out := make([]NLBRouter, len(rows))
	for i, row := range rows {
		if err := w.decode("Logical_Router", row, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ReadLoadBalancers returns, from the server, every load balancer whose
// external IDs map key to value.
func (w *NLBWriter) ReadLoadBalancers(ctx context.Context, key, value string) ([]NLBLoadBalancer, error) {
	rows, err := w.selectRows(ctx, "Load_Balancer", ovsdb.Condition{
		Column:   "external_ids",
		Function: ovsdb.ConditionIncludes,
		Value:    ovsdb.OvsMap{GoMap: map[any]any{key: value}},
	})
	if err != nil {
		return nil, err
	}
	out := make([]NLBLoadBalancer, len(rows))
	for i, row := range rows {
		if err := w.decode("Load_Balancer", row, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ReadSwitches returns, from the server, every switch named name.
func (w *NLBWriter) ReadSwitches(ctx context.Context, name string) ([]NLBSwitch, error) {
	return readAll[NLBSwitch](ctx, w, "Logical_Switch",
		ovsdb.Condition{Column: "name", Function: ovsdb.ConditionEqual, Value: name})
}

// ReadGraph returns, from the server, every owned topology row whose external
// IDs map key to value.
func (w *NLBWriter) ReadGraph(ctx context.Context, key, value string) (NLBGraph, error) {
	cond := ovsdb.Condition{
		Column:   "external_ids",
		Function: ovsdb.ConditionIncludes,
		Value:    ovsdb.OvsMap{GoMap: map[any]any{key: value}},
	}
	var g NLBGraph
	var err error
	if g.Switches, err = readAll[NLBSwitch](ctx, w, "Logical_Switch", cond); err != nil {
		return NLBGraph{}, err
	}
	if g.SwitchPorts, err = readAll[nbdb.LogicalSwitchPort](ctx, w, "Logical_Switch_Port", cond); err != nil {
		return NLBGraph{}, err
	}
	if g.RouterPorts, err = readAll[nbdb.LogicalRouterPort](ctx, w, "Logical_Router_Port", cond); err != nil {
		return NLBGraph{}, err
	}
	if g.Gateways, err = readAll[nbdb.GatewayChassis](ctx, w, "Gateway_Chassis", cond); err != nil {
		return NLBGraph{}, err
	}
	if g.StaticRoutes, err = readAll[nbdb.LogicalRouterStaticRoute](ctx, w, "Logical_Router_Static_Route", cond); err != nil {
		return NLBGraph{}, err
	}
	if g.ACLs, err = readAll[NLBACL](ctx, w, "ACL", cond); err != nil {
		return NLBGraph{}, err
	}
	if g.QoS, err = readAll[NLBQoS](ctx, w, "QoS", cond); err != nil {
		return NLBGraph{}, err
	}
	if g.Policies, err = readAll[nbdb.LogicalRouterPolicy](ctx, w, "Logical_Router_Policy", cond); err != nil {
		return NLBGraph{}, err
	}
	return g, nil
}

// ReadSwitchPorts returns, from the server, every switch port named name.
func (w *NLBWriter) ReadSwitchPorts(ctx context.Context, name string) ([]nbdb.LogicalSwitchPort, error) {
	return readAll[nbdb.LogicalSwitchPort](ctx, w, "Logical_Switch_Port",
		ovsdb.Condition{Column: "name", Function: ovsdb.ConditionEqual, Value: name})
}

// ReadRouterPorts returns, from the server, every router port named name.
func (w *NLBWriter) ReadRouterPorts(ctx context.Context, name string) ([]nbdb.LogicalRouterPort, error) {
	return readAll[nbdb.LogicalRouterPort](ctx, w, "Logical_Router_Port",
		ovsdb.Condition{Column: "name", Function: ovsdb.ConditionEqual, Value: name})
}

// ReadPortGroups returns, from the server, every port group named name.
func (w *NLBWriter) ReadPortGroups(ctx context.Context, name string) ([]nbdb.PortGroup, error) {
	return readAll[nbdb.PortGroup](ctx, w, "Port_Group",
		ovsdb.Condition{Column: "name", Function: ovsdb.ConditionEqual, Value: name})
}

func readAll[T any](ctx context.Context, w *NLBWriter, table string, cond ovsdb.Condition) ([]T, error) {
	rows, err := w.selectRows(ctx, table, cond)
	if err != nil {
		return nil, err
	}
	out := make([]T, len(rows))
	for i, row := range rows {
		if err := w.decode(table, row, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (w *NLBWriter) selectRows(ctx context.Context, table string, cond ovsdb.Condition) ([]ovsdb.Row, error) {
	op := ovsdb.Operation{Op: ovsdb.OperationSelect, Table: table, Where: []ovsdb.Condition{cond}}
	results, err := w.client.Transact(ctx, op)
	if err == nil {
		_, err = ovsdb.CheckOperationResults(results, []ovsdb.Operation{op})
	}
	if err != nil {
		return nil, fmt.Errorf("select %s: %w", table, err)
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("select %s: empty reply", table)
	}
	return results[0].Rows, nil
}

func (w *NLBWriter) decode(table string, row ovsdb.Row, out model.Model) error {
	info, err := w.dbModel.NewModelInfo(out)
	if err != nil {
		return fmt.Errorf("decode %s: %w", table, err)
	}
	if err := w.dbModel.Mapper.GetRowDataWithUUID(&row, info); err != nil {
		return fmt.Errorf("decode %s: %w", table, err)
	}
	return nil
}

// Apply sends wr as one transaction and returns the owned load balancer's
// UUID. A refused or unconfirmed write returns one of the ErrNLB errors.
func (w *NLBWriter) Apply(ctx context.Context, wr NLBWrite) (string, error) {
	ops, err := w.guardedOps(wr)
	if err != nil {
		return "", err
	}
	results, err := w.client.Transact(ctx, ops...)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrNLBWriteUnknown, err)
	}
	if err := classifyNLBResults(results, ops, guardLayout(wr)); err != nil {
		return "", err
	}
	if wr.Current != nil {
		return wr.Current.UUID, nil
	}
	i := slices.IndexFunc(ops, func(op ovsdb.Operation) bool { return op.Op == ovsdb.OperationInsert })
	if i < 0 || results[i].UUID.GoUUID == "" {
		return "", fmt.Errorf("%w: insert returned no UUID", ErrNLBWriteUnknown)
	}
	return results[i].UUID.GoUUID, nil
}

// nlbEffectNamedUUID names the inserted load balancer inside its transaction.
const nlbEffectNamedUUID = "nlb_effect"

// nlbLayout gives the guard positions of a compiled write: operation 0 is the
// router witness, then the owned load balancer on an update, then the named
// shared or adopted rows the write depends on, then the absence of each new name.
type nlbLayout struct {
	lbGuard bool
	parents []string
	absent  int
}

func guardLayout(wr NLBWrite) nlbLayout {
	l := nlbLayout{lbGuard: wr.Current != nil}
	policed := wr.Policy != nil || wr.Publish != nil
	if wr.Topology != nil || policed {
		l.parents = []string{"tenant router", "target switch"}
	}
	if policed {
		l.parents = append(l.parents, "target port group", "target port", "tenant return port")
		if wr.Topology == nil {
			l.parents = append(l.parents, "transit switch")
		}
	}
	if wr.Publish != nil || wr.Closed != nil {
		l.parents = append(l.parents, "mapped switch", "mapped switch port", "mapped router port")
		for range 2 * len(wr.TenantRouter.StaticRoutes) {
			l.parents = append(l.parents, "tenant route")
		}
	}
	if wr.Publish != nil {
		for range wr.Publish.rows() {
			l.parents = append(l.parents, "installed policy")
		}
	}
	if wr.Topology != nil {
		l.absent = 1
	}
	return l
}

func checkNLBWrite(wr NLBWrite) error {
	policed := wr.Policy != nil || wr.Publish != nil
	switch {
	case wr.Router.UUID == "" || len(wr.Stamp) == 0:
		return errors.New("ovn: NLB write needs the router UUID and a stamp")
	case (wr.Topology != nil || policed) && (wr.TenantRouter == nil || wr.TenantRouter.UUID == "" ||
		wr.TargetSwitch == nil || wr.TargetSwitch.UUID == ""):
		return errors.New("ovn: NLB topology or policy write needs the tenant router and target switch as read")
	case policed && (wr.TargetGroup == nil || wr.TargetGroup.UUID == "" || wr.TargetPort == nil ||
		wr.TargetPort.UUID == "" || wr.ReturnPort == nil || wr.ReturnPort.UUID == ""):
		return errors.New("ovn: NLB policy write needs the target port group, target port and tenant return port as read")
	case policed && wr.Topology == nil && (wr.Transit == nil || wr.Transit.UUID == ""):
		return errors.New("ovn: NLB policy write needs the transit switch as read")
	}
	if p := wr.Publish; p != nil {
		switch {
		case wr.Topology != nil || wr.Policy != nil || wr.Current == nil:
			return errors.New("ovn: NLB publication needs the realized load balancer, topology and policy")
		case p.MappedSwitch.UUID == "" || p.MappedPort.UUID == "" || p.MappedRouterPort.UUID == "" || p.Proxy == "" || p.Route.IPPrefix == "" || p.rows() == 0:
			return errors.New("ovn: NLB publication needs the mapped switch, router ports and installed policy as read, a route and a responder")
		}
	}
	switch c := wr.Closed; {
	case (wr.Topology != nil || wr.Policy != nil) != (c != nil):
		return errors.New("ovn: NLB topology or policy write needs the closed VIP's mapped attachment as read, and only it")
	case c != nil && (c.Prefix == "" || c.MappedSwitch.UUID == "" || c.MappedPort.UUID == "" || c.MappedRouterPort.UUID == ""):
		return errors.New("ovn: NLB closed VIP needs the route prefix and the mapped switch and router ports as read")
	}
	return nil
}

// guardedOps compiles wr. Every guard comes before every effect, and the
// router stamp is the last operation.
func (w *NLBWriter) guardedOps(wr NLBWrite) ([]ovsdb.Operation, error) {
	if err := checkNLBWrite(wr); err != nil {
		return nil, err
	}
	immediate := 0
	router := cloneNLBRouter(wr.Router)
	ops, err := w.client.Where(router).Wait(ovsdb.WaitConditionEqual, &immediate, router,
		&router.Name, &router.ExternalIDs, &router.LoadBalancer, &router.Ports, &router.StaticRoutes)
	if err != nil {
		return nil, fmt.Errorf("NLB router guard: %w", err)
	}

	effect := wr.Effect
	var effects []ovsdb.Operation
	var attach []model.Mutation
	if wr.Current != nil {
		if !slices.Contains(wr.Router.LoadBalancer, wr.Current.UUID) {
			return nil, errors.New("ovn: NLB update target is not attached to the router")
		}
		cur := *wr.Current
		guard, err := w.client.Where(&cur).Wait(ovsdb.WaitConditionEqual, &immediate, &cur,
			&cur.Vips, &cur.Protocol, &cur.ExternalIDs)
		if err != nil {
			return nil, fmt.Errorf("NLB load balancer guard: %w", err)
		}
		effect.UUID = cur.UUID
		update, err := w.client.Where(&effect).Update(&effect, &effect.Vips, &effect.Protocol, &effect.ExternalIDs)
		if err != nil {
			return nil, fmt.Errorf("NLB load balancer update: %w", err)
		}
		ops = append(ops, guard...)
		effects = append(effects, update...)
	} else {
		effect.UUID = nlbEffectNamedUUID
		create, err := w.client.Create(&effect)
		if err != nil {
			return nil, fmt.Errorf("NLB load balancer insert: %w", err)
		}
		effects = append(effects, create...)
		attach = append(attach, model.Mutation{
			Field: &router.LoadBalancer, Mutator: ovsdb.MutateOperationInsert, Value: []string{nlbEffectNamedUUID},
		})
	}

	guards, err := w.sharedGuards(wr, &immediate)
	if err != nil {
		return nil, err
	}
	ops = append(ops, guards...)
	var transitACLs []string
	if wr.Policy != nil {
		created, ids, err := w.policyOps(*wr.Policy, wr.TenantRouter, wr.TargetSwitch, wr.TargetGroup, wr.Transit, wr.Topology != nil)
		if err != nil {
			return nil, err
		}
		effects = append(effects, created...)
		transitACLs = ids
	}
	if wr.Topology != nil {
		created, mutations, err := w.topologyOps(router, *wr.Topology, wr.TenantRouter, wr.TargetSwitch, transitACLs)
		if err != nil {
			return nil, err
		}
		effects = append(effects, created...)
		attach = append(attach, mutations...)
	}
	if wr.Publish != nil {
		published, err := w.publishOps(*wr.Publish, wr.TenantRouter)
		if err != nil {
			return nil, err
		}
		effects = append(effects, published...)
	}
	if len(attach) > 0 {
		m, err := w.client.Where(router).Mutate(router, attach...)
		if err != nil {
			return nil, fmt.Errorf("NLB router attach: %w", err)
		}
		effects = append(effects, m...)
	}

	stamped := &NLBRouter{UUID: wr.Router.UUID, ExternalIDs: maps.Clone(wr.Stamp)}
	stamp, err := w.client.Where(stamped).Update(stamped, &stamped.ExternalIDs)
	if err != nil {
		return nil, fmt.Errorf("NLB router stamp: %w", err)
	}
	ops = append(ops, effects...)
	return append(ops, stamp...), nil
}

// sharedGuards compares, in guardLayout order, each row the write attaches to
// or depends on and, for a new topology, the absence of the transit name.
// A publication or a closed VIP also compares the tenant router's static routes.
func (w *NLBWriter) sharedGuards(wr NLBWrite, immediate *int) ([]ovsdb.Operation, error) {
	if wr.Topology == nil && wr.Policy == nil && wr.Publish == nil {
		return nil, nil
	}
	var guards []ovsdb.Operation
	wait, waitNone := w.waiters(immediate, &guards)
	ten := cloneNLBRouter(*wr.TenantRouter)
	tenantCols := []any{&ten.Name, &ten.ExternalIDs, &ten.Ports, &ten.Policies}
	if wr.Publish != nil || wr.Closed != nil {
		tenantCols = append(tenantCols, &ten.StaticRoutes)
	}
	if err := wait("tenant router", ten, tenantCols...); err != nil {
		return nil, err
	}
	sw := cloneNLBSwitch(*wr.TargetSwitch)
	if err := wait("target switch", sw, &sw.Name, &sw.ExternalIDs, &sw.Ports, &sw.QoSRules); err != nil {
		return nil, err
	}
	if wr.Policy != nil || wr.Publish != nil {
		pg := &nbdb.PortGroup{UUID: wr.TargetGroup.UUID, Name: wr.TargetGroup.Name, Ports: slices.Clone(wr.TargetGroup.Ports),
			ACLs: slices.Clone(wr.TargetGroup.ACLs), ExternalIDs: maps.Clone(wr.TargetGroup.ExternalIDs)}
		if err := wait("target port group", pg, &pg.Name, &pg.ExternalIDs, &pg.Ports, &pg.ACLs); err != nil {
			return nil, err
		}
		tp := cloneLSP(*wr.TargetPort)
		if err := wait("target port", tp, &tp.Name, &tp.Type, &tp.ExternalIDs, &tp.Addresses, &tp.Enabled); err != nil {
			return nil, err
		}
		rp := &nbdb.LogicalRouterPort{UUID: wr.ReturnPort.UUID, Name: wr.ReturnPort.Name, Networks: slices.Clone(wr.ReturnPort.Networks),
			ExternalIDs: maps.Clone(wr.ReturnPort.ExternalIDs)}
		if err := wait("tenant return port", rp, &rp.Name, &rp.ExternalIDs, &rp.Networks); err != nil {
			return nil, err
		}
		if wr.Topology == nil {
			ts := cloneNLBSwitch(*wr.Transit)
			if err := wait("transit switch", ts, &ts.Name, &ts.ExternalIDs, &ts.Ports, &ts.ACLs); err != nil {
				return nil, err
			}
		}
	}
	if wr.Closed != nil {
		if err := closureGuards(*wr.Closed, wr.TenantRouter, "", wait, waitNone); err != nil {
			return nil, err
		}
	}
	if wr.Publish != nil {
		if err := w.publishGuards(*wr.Publish, wr.TenantRouter, wait, waitNone); err != nil {
			return nil, err
		}
	}
	if wr.Topology != nil {
		// No unique index covers switch names, so the transit name must be free at commit.
		name := wr.Topology.Transit.Name
		free := &NLBSwitch{Name: name}
		if err := waitNone("transit name", free, &free.Name, model.Condition{Field: &free.Name, Function: ovsdb.ConditionEqual, Value: name}); err != nil {
			return nil, err
		}
	}
	return guards, nil
}

// waiters gives the guard builders that append to guards. wait compares the
// fields of row as given; waitNone compares that no row matches conds with the
// value of field in row.
func (w *NLBWriter) waiters(immediate *int, guards *[]ovsdb.Operation) (func(string, model.Model, ...any) error,
	func(string, model.Model, any, ...model.Condition) error) {
	wait := func(what string, row model.Model, fields ...any) error {
		g, err := w.client.Where(row).Wait(ovsdb.WaitConditionEqual, immediate, row, fields...)
		if err != nil {
			return fmt.Errorf("NLB %s guard: %w", what, err)
		}
		*guards = append(*guards, g...)
		return nil
	}
	waitNone := func(what string, row model.Model, field any, conds ...model.Condition) error {
		g, err := w.client.WhereAll(row, conds...).Wait(ovsdb.WaitConditionNotEqual, immediate, row, field)
		if err != nil {
			return fmt.Errorf("NLB %s guard: %w", what, err)
		}
		*guards = append(*guards, g...)
		return nil
	}
	return wait, waitNone
}

func cloneLSP(p nbdb.LogicalSwitchPort) *nbdb.LogicalSwitchPort {
	return &nbdb.LogicalSwitchPort{UUID: p.UUID, Name: p.Name, Type: p.Type, Addresses: slices.Clone(p.Addresses),
		Enabled: clonePtr(p.Enabled), ExternalIDs: maps.Clone(p.ExternalIDs)}
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneNLBRouter(r NLBRouter) *NLBRouter {
	return &NLBRouter{
		UUID:              r.UUID,
		Name:              r.Name,
		LoadBalancer:      slices.Clone(r.LoadBalancer),
		LoadBalancerGroup: slices.Clone(r.LoadBalancerGroup),
		Ports:             slices.Clone(r.Ports),
		StaticRoutes:      slices.Clone(r.StaticRoutes),
		Policies:          slices.Clone(r.Policies),
		ExternalIDs:       maps.Clone(r.ExternalIDs),
	}
}

// topologyOps compiles the closed topology: the owned rows linked by named
// UUIDs, one exact element insert into each parent, and the witness mutations
// that attach the service router's rows. transitACLs go on the new transit switch.
func (w *NLBWriter) topologyOps(witness *NLBRouter, t NLBTopology, tenant *NLBRouter, target *NLBSwitch,
	transitACLs []string) (created []ovsdb.Operation, attach []model.Mutation, err error) {
	ten := &NLBRouter{UUID: tenant.UUID}
	sw := &NLBSwitch{UUID: target.UUID}
	n := 0
	named := func(kind string) string {
		n++
		return fmt.Sprintf("nlb_%s_%d", kind, n)
	}
	create := func(m model.Model) error {
		ops, err := w.client.Create(m)
		if err != nil {
			return fmt.Errorf("NLB topology insert: %w", err)
		}
		created = append(created, ops...)
		return nil
	}
	routerPort := func(p NLBRouterPort) (string, error) {
		port := p.Port
		port.UUID, port.GatewayChassis = named("lrp"), nil
		if p.Gateway != nil {
			gc := *p.Gateway
			gc.UUID = named("gc")
			if err := create(&gc); err != nil {
				return "", err
			}
			port.GatewayChassis = []string{gc.UUID}
		}
		return port.UUID, create(&port)
	}
	switchPort := func(p nbdb.LogicalSwitchPort) (string, error) {
		p.UUID = named("lsp")
		return p.UUID, create(&p)
	}
	tenantPort, err := routerPort(t.TenantPort)
	if err != nil {
		return nil, nil, err
	}
	var servicePorts []string
	for _, p := range t.ServicePorts {
		id, err := routerPort(p)
		if err != nil {
			return nil, nil, err
		}
		servicePorts = append(servicePorts, id)
	}
	transit := t.Transit
	transit.UUID, transit.Ports, transit.ACLs = named("ls"), nil, transitACLs
	for _, p := range t.TransitPorts {
		id, err := switchPort(p)
		if err != nil {
			return nil, nil, err
		}
		transit.Ports = append(transit.Ports, id)
	}
	if err := create(&transit); err != nil {
		return nil, nil, err
	}
	targetPort, err := switchPort(t.TargetPort)
	if err != nil {
		return nil, nil, err
	}
	var routes []string
	for _, r := range t.Routes {
		r.UUID = named("route")
		if err := create(&r); err != nil {
			return nil, nil, err
		}
		routes = append(routes, r.UUID)
	}

	m, err := w.client.Where(ten).Mutate(ten, model.Mutation{
		Field: &ten.Ports, Mutator: ovsdb.MutateOperationInsert, Value: []string{tenantPort}})
	if err != nil {
		return nil, nil, fmt.Errorf("NLB tenant router attach: %w", err)
	}
	created = append(created, m...)
	m, err = w.client.Where(sw).Mutate(sw, model.Mutation{
		Field: &sw.Ports, Mutator: ovsdb.MutateOperationInsert, Value: []string{targetPort}})
	if err != nil {
		return nil, nil, fmt.Errorf("NLB target switch attach: %w", err)
	}
	created = append(created, m...)
	attach = []model.Mutation{
		{Field: &witness.Ports, Mutator: ovsdb.MutateOperationInsert, Value: servicePorts},
		{Field: &witness.StaticRoutes, Mutator: ovsdb.MutateOperationInsert, Value: routes},
	}
	return created, attach, nil
}

// classifyNLBResults maps a transaction reply to a guarded write outcome by
// the index of the first failed result, never by the operation's type alone.
func classifyNLBResults(results []ovsdb.OperationResult, ops []ovsdb.Operation, l nlbLayout) error {
	lb, parents := 0, len(l.parents)
	if l.lbGuard {
		lb = 1
	}
	for i, r := range results {
		if r.Error == "" {
			continue
		}
		wait := r.Error == waitTimedOutError
		switch {
		case i == 0 && wait:
			return ErrNLBStaleAuthority
		case l.lbGuard && i == 1 && wait:
			return ErrNLBEffectDrift
		case i > lb && i <= lb+parents && wait:
			return fmt.Errorf("%w: %s", ErrNLBParentChanged, l.parents[i-lb-1])
		case i > lb+parents && i <= lb+parents+l.absent && wait:
			return ErrNLBNameTaken
		case i >= len(ops):
			return fmt.Errorf("%w: commit: %s: %s", ErrNLBWriteRejected, r.Error, r.Details)
		default:
			return fmt.Errorf("%w: %s on %s at index %d: %s: %s",
				ErrNLBWriteRejected, ops[i].Op, ops[i].Table, i, r.Error, r.Details)
		}
	}
	if len(results) < len(ops) {
		return fmt.Errorf("%w: %d results for %d operations", ErrNLBWriteUnknown, len(results), len(ops))
	}
	return nil
}
