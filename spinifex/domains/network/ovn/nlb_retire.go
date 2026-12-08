package ovn

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// NLBLoadBalancerGroup is the guarded writer's view of a Load_Balancer_Group.
// Its load_balancer reference is weak, so a load balancer delete clears it.
type NLBLoadBalancerGroup struct {
	UUID         string   `ovsdb:"_uuid"`
	Name         string   `ovsdb:"name"`
	LoadBalancer []string `ovsdb:"load_balancer"`
}

// NLBNAT is the guarded writer's view of a NAT rule. Its gateway_port
// reference is weak, so a router port collection clears it.
type NLBNAT struct {
	UUID        string  `ovsdb:"_uuid"`
	GatewayPort *string `ovsdb:"gateway_port"`
}

// NLBRetireGraph is the owned graph of one unpublished mapping as read, with
// the shared parent that holds each owned row.
type NLBRetireGraph struct {
	// Transit is the owned transit switch. It holds TransitPorts and, when the
	// policy is installed, TransitACLs. The retirement deletes it.
	Transit      NLBSwitch
	TransitPorts []nbdb.LogicalSwitchPort
	TransitACLs  []NLBACL
	// TenantPort is held by the tenant router. ServicePorts and Routes are
	// held by the service router.
	TenantPort   NLBRouterPort
	ServicePorts []NLBRouterPort
	Routes       []nbdb.LogicalRouterStaticRoute
	// TargetSwitch is the switch named TargetSwitchName as read, which holds
	// TargetPort and Mark. When it is nil, the switch is gone: no switch with
	// that name, no port named TargetPort.Name and no scoped QoS row remains.
	TargetSwitchName string
	TargetSwitch     *NLBSwitch
	TargetPort       nbdb.LogicalSwitchPort
	Mark             *NLBQoS
	// TargetGroup is the port group named TargetGroupName as read, which holds
	// TargetACL. When both are nil, no scoped ACL other than TransitACLs
	// remains, and the group is not compared because nothing in it changes.
	TargetGroupName string
	TargetGroup     *nbdb.PortGroup
	TargetACL       *NLBACL
	// Return is the return policy held by the tenant router.
	Return *nbdb.LogicalRouterPolicy
}

// policed reports an installed policy.
func (g *NLBRetireGraph) policed() bool { return len(g.TransitACLs) > 0 }

// NLBRetire removes the owned rows of one unpublished mapping and stamps the
// service router, which stays. The closed VIP attachment is compared and kept.
type NLBRetire struct {
	// Router is the service router as read, and Stamp replaces its external
	// IDs last. Every prepared row is compared at the receiver.
	Router NLBRouter
	Stamp  map[string]string
	// Current is the load balancer attached to Router as read, or nil.
	Current *NLBLoadBalancer
	// LBTags are the scope external IDs that Current and every owned row carry,
	// and the filter for the scoped rows that must be absent. Tags are the
	// ownership external IDs of each owned row of Graph.
	LBTags map[string]string
	Tags   map[string]string
	// Graph is the owned graph, or nil when the router holds no topology.
	Graph *NLBRetireGraph
	// Prefix is the VIP's /32 prefix, which no tenant route may hold.
	Prefix           string
	TenantRouter     NLBRouter
	MappedSwitch     NLBSwitch
	MappedPort       nbdb.LogicalSwitchPort
	MappedRouterPort nbdb.LogicalRouterPort
}

// nlbRetireProbe prefixes the temporary rows that hold each owned UUID in
// the columns where no other row may hold it.
const nlbRetireProbe = "nlb_retire_probe"

func hasTags(ids, tags map[string]string) bool {
	for k, v := range tags {
		if got, ok := ids[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func sameIDs(got []string, want ...string) bool {
	return slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want)))
}

// checkNLBRetire validates r before any operation is built.
func checkNLBRetire(r NLBRetire) error {
	prefix, err := netip.ParsePrefix(r.Prefix)
	switch {
	case r.Router.UUID == "" || len(r.Stamp) == 0:
		return errors.New("ovn: NLB retirement needs the router UUID and a stamp")
	case maps.Equal(r.Stamp, r.Router.ExternalIDs):
		return errors.New("ovn: NLB retirement stamp does not change the router as read")
	case err != nil || !prefix.Addr().Is4() || prefix.Bits() != 32 || prefix.String() != r.Prefix:
		return fmt.Errorf("ovn: NLB retirement prefix %q is not one IPv4 address", r.Prefix)
	case r.TenantRouter.UUID == "" || r.MappedSwitch.UUID == "" || r.MappedPort.UUID == "" || r.MappedRouterPort.UUID == "":
		return errors.New("ovn: NLB retirement needs the tenant router and the mapped switch and router ports as read")
	case !slices.Contains(r.MappedSwitch.Ports, r.MappedPort.UUID) || r.MappedPort.Type != "router" ||
		r.MappedPort.Options["router-port"] != r.MappedRouterPort.Name || !slices.Contains(r.TenantRouter.Ports, r.MappedRouterPort.UUID):
		return errors.New("ovn: NLB retirement mapped attachment is not linked to the tenant router")
	case len(r.Router.Policies) != 0:
		return errors.New("ovn: NLB retirement service router holds a policy")
	case len(r.Router.LoadBalancerGroup) != 0:
		return errors.New("ovn: NLB retirement service router holds a load balancer group")
	case len(r.LBTags) == 0:
		return errors.New("ovn: NLB retirement needs the scope tags")
	case r.Current == nil && len(r.Router.LoadBalancer) > 0:
		return errors.New("ovn: NLB retirement needs the attached load balancer as read")
	case r.Current != nil && (r.Current.UUID == "" || !slices.Equal(r.Router.LoadBalancer, []string{r.Current.UUID})):
		return errors.New("ovn: NLB retirement load balancer is not the router's only attachment")
	case r.Current != nil && !hasTags(r.Current.ExternalIDs, r.LBTags):
		return errors.New("ovn: NLB retirement load balancer does not carry the ownership tags")
	case r.Graph == nil && (len(r.Router.Ports) != 0 || len(r.Router.StaticRoutes) != 0):
		return errors.New("ovn: NLB retirement service router holds rows outside an owned graph")
	case r.Graph != nil && r.Current == nil:
		return errors.New("ovn: NLB retirement owned topology needs its load balancer")
	}
	_, _, found, err := proxyWithout(r.MappedPort.Options, prefix.Addr())
	switch {
	case err != nil:
		return err
	case found:
		return errors.New("ovn: NLB retirement found the VIP in the proxy value")
	case r.Graph != nil:
		return checkNLBRetireGraph(r)
	}
	return nil
}

func checkNLBRetireGraph(r NLBRetire) error {
	g := r.Graph
	if len(r.Tags) == 0 || !hasTags(r.Tags, r.LBTags) {
		return errors.New("ovn: NLB retirement needs the ownership tags of the owned graph within its scope")
	}
	tagged := []map[string]string{g.Transit.ExternalIDs, g.TenantPort.Port.ExternalIDs}
	routerPort := func(p NLBRouterPort) error {
		want := []string{}
		if p.Gateway != nil {
			want = append(want, p.Gateway.UUID)
			tagged = append(tagged, p.Gateway.ExternalIDs)
		}
		if p.Port.UUID == "" || slices.Contains(want, "") || !sameIDs(p.Port.GatewayChassis, want...) {
			return errors.New("ovn: NLB retirement router port does not hold exactly its gateway chassis as read")
		}
		return nil
	}
	if err := routerPort(g.TenantPort); err != nil {
		return err
	}
	var ports, routes, transitPorts, transitACLs []string
	for _, p := range g.ServicePorts {
		if err := routerPort(p); err != nil {
			return err
		}
		ports = append(ports, p.Port.UUID)
		tagged = append(tagged, p.Port.ExternalIDs)
	}
	for _, rt := range g.Routes {
		routes = append(routes, rt.UUID)
		tagged = append(tagged, rt.ExternalIDs)
	}
	for _, p := range g.TransitPorts {
		transitPorts = append(transitPorts, p.UUID)
		tagged = append(tagged, p.ExternalIDs)
	}
	for _, a := range g.TransitACLs {
		transitACLs = append(transitACLs, a.UUID)
		tagged = append(tagged, a.ExternalIDs)
	}
	switch {
	case g.Transit.UUID == "" || slices.Contains(ports, "") || slices.Contains(routes, "") ||
		slices.Contains(transitPorts, "") || slices.Contains(transitACLs, ""):
		return errors.New("ovn: NLB retirement owned row has no UUID")
	case !slices.Contains(r.TenantRouter.Ports, g.TenantPort.Port.UUID):
		return errors.New("ovn: NLB retirement tenant transit port is not held by the tenant router")
	case !sameIDs(r.Router.Ports, ports...) || !sameIDs(r.Router.StaticRoutes, routes...):
		return errors.New("ovn: NLB retirement service router holds rows outside the owned graph")
	case len(transitPorts) == 0 || !sameIDs(g.Transit.Ports, transitPorts...) || !sameIDs(g.Transit.ACLs, transitACLs...) ||
		len(g.Transit.QoSRules) != 0 || len(g.Transit.LoadBalancer) != 0:
		return errors.New("ovn: NLB retirement transit switch holds rows outside the owned graph")
	case g.TargetSwitchName == "" || g.TargetPort.Name == "":
		return errors.New("ovn: NLB retirement needs the target switch and target port names")
	}
	policed := g.policed()
	if sw := g.TargetSwitch; sw != nil {
		tagged = append(tagged, g.TargetPort.ExternalIDs)
		switch {
		case sw.UUID == "" || sw.Name != g.TargetSwitchName || g.TargetPort.UUID == "" || !slices.Contains(sw.Ports, g.TargetPort.UUID):
			return errors.New("ovn: NLB retirement target port is not held by the named target switch")
		case policed && (g.Mark == nil || g.Mark.UUID == "" || !slices.Contains(sw.QoSRules, g.Mark.UUID)):
			return errors.New("ovn: NLB retirement mark is not held by the target switch")
		}
	} else if g.TargetPort.UUID != "" || g.Mark != nil {
		return errors.New("ovn: NLB retirement with a gone target switch has a collected port or mark as read")
	}
	if !policed {
		if g.Mark != nil || g.TargetACL != nil || g.Return != nil || g.TargetGroup != nil || g.TargetGroupName != "" {
			return errors.New("ovn: NLB retirement policy rows need the transit ACLs")
		}
		return checkNLBRetireTags(r, tagged)
	}
	if g.Mark != nil {
		tagged = append(tagged, g.Mark.ExternalIDs)
	}
	switch {
	case g.Return == nil || g.Return.UUID == "" || !slices.Contains(r.TenantRouter.Policies, g.Return.UUID):
		return errors.New("ovn: NLB retirement return policy is not held by the tenant router")
	case g.TargetGroupName == "":
		return errors.New("ovn: NLB retirement needs the target port group name")
	}
	tagged = append(tagged, g.Return.ExternalIDs)
	if pg := g.TargetGroup; pg != nil {
		switch {
		case g.TargetACL == nil || !strings.HasPrefix(g.TargetACL.Match, "outport == @"+g.TargetGroupName+" "):
			return errors.New("ovn: NLB retirement target ACL does not name the target port group")
		case pg.UUID == "" || pg.Name != g.TargetGroupName || g.TargetACL.UUID == "" || !slices.Contains(pg.ACLs, g.TargetACL.UUID):
			return errors.New("ovn: NLB retirement target ACL is not held by the named target port group")
		}
		tagged = append(tagged, g.TargetACL.ExternalIDs)
	} else if g.TargetACL != nil {
		return errors.New("ovn: NLB retirement target ACL has no target port group as read")
	}
	return checkNLBRetireTags(r, tagged)
}

func checkNLBRetireTags(r NLBRetire, tagged []map[string]string) error {
	for _, ids := range tagged {
		if !hasTags(ids, r.Tags) {
			return errors.New("ovn: NLB retirement owned row does not carry the ownership tags")
		}
	}
	return nil
}

// retireGuards collects guard operations with the name that a failed wait at
// each position reports.
type retireGuards struct {
	w         *NLBWriter
	immediate int
	ops       []ovsdb.Operation
	names     []string
}

func (g *retireGuards) add(what string, ops ...ovsdb.Operation) {
	g.ops = append(g.ops, ops...)
	for range ops {
		g.names = append(g.names, what)
	}
}

// equal compares fields of row, and that each column in empty holds no reference.
func (g *retireGuards) equal(what string, row model.Model, empty []string, fields ...any) error {
	ops, err := g.w.client.Where(row).Wait(ovsdb.WaitConditionEqual, &g.immediate, row, fields...)
	if err != nil {
		return fmt.Errorf("NLB %s guard: %w", what, err)
	}
	for _, col := range empty {
		ops[0].Columns = append(ops[0].Columns, col)
		ops[0].Rows[0][col] = ovsdb.OvsSet{GoSet: []any{}}
	}
	g.add(what, ops...)
	return nil
}

// none compares that no row matches conds, each of which fixes field.
func (g *retireGuards) none(what string, row model.Model, field any, conds ...model.Condition) error {
	ops, err := g.w.client.WhereAll(row, conds...).Wait(ovsdb.WaitConditionNotEqual, &g.immediate, row, field)
	if err != nil {
		return fmt.Errorf("NLB %s guard: %w", what, err)
	}
	g.add(what, ops...)
	return nil
}

// holder compares that holder is the only row of table whose column holds id.
func (g *retireGuards) holder(what, table, column, id, holder string) {
	g.add(what, ovsdb.Operation{Op: ovsdb.OperationWait, Table: table, Timeout: &g.immediate,
		Where: []ovsdb.Condition{{Column: column, Function: ovsdb.ConditionIncludes,
			Value: ovsdb.OvsSet{GoSet: []any{ovsdb.UUID{GoUUID: id}}}}},
		Columns: []string{"_uuid"}, Until: string(ovsdb.WaitConditionEqual),
		Rows: []ovsdb.Row{{"_uuid": ovsdb.UUID{GoUUID: holder}}}})
}

// untagged compares that no row of the probe's table other than except
// carries tags. A wait cannot compare an empty row set, so the probe row
// carries them, it must be the only such row, and it is then deleted.
func (g *retireGuards) untagged(what string, probe model.Model, named string, tags map[string]string, except []string) error {
	ins, err := g.w.client.Create(probe)
	if err != nil {
		return fmt.Errorf("NLB %s probe: %w", what, err)
	}
	g.add("referrer probe", ins...)
	m := map[any]any{}
	for k, v := range tags {
		m[k] = v
	}
	where := []ovsdb.Condition{{Column: "external_ids", Function: ovsdb.ConditionIncludes, Value: ovsdb.OvsMap{GoMap: m}}}
	for _, id := range except {
		where = append(where, ovsdb.Condition{Column: "_uuid", Function: ovsdb.ConditionNotEqual, Value: ovsdb.UUID{GoUUID: id}})
	}
	g.add(what, ovsdb.Operation{Op: ovsdb.OperationWait, Table: ins[0].Table, Timeout: &g.immediate, Where: where,
		Columns: []string{"_uuid"}, Until: string(ovsdb.WaitConditionEqual), Rows: []ovsdb.Row{{"_uuid": ovsdb.UUID{GoUUID: named}}}})
	del, err := g.w.client.Where(probe).Delete()
	if err != nil {
		return fmt.Errorf("NLB %s probe: %w", what, err)
	}
	g.add("referrer probe", del...)
	return nil
}

func probeName(r NLBRetire) string { return "nlb-retire-probe-" + r.Router.UUID }

// probeColumn is one column of a probe row and the owned UUIDs it holds.
type probeColumn struct {
	column string
	ids    []string
}

// unheld compares that no row of the probe's table holds the given UUIDs. A
// wait cannot compare an empty row set, so the probe row holds them, each
// holder set must be only that row, and the probe is then deleted.
func (g *retireGuards) unheld(what string, probe model.Model, named string, cols ...probeColumn) error {
	n := 0
	for _, c := range cols {
		n += len(c.ids)
	}
	if n == 0 {
		return nil
	}
	ins, err := g.w.client.Create(probe)
	if err != nil {
		return fmt.Errorf("NLB %s probe: %w", what, err)
	}
	g.add("referrer probe", ins...)
	for _, c := range cols {
		for _, id := range c.ids {
			g.holder(what, ins[0].Table, c.column, id, named)
		}
	}
	del, err := g.w.client.Where(probe).Delete()
	if err != nil {
		return fmt.Errorf("NLB %s probe: %w", what, err)
	}
	g.add("referrer probe", del...)
	return nil
}

func cloneNLBACL(a NLBACL) *NLBACL {
	return &NLBACL{UUID: a.UUID, Direction: a.Direction, Priority: a.Priority, Match: a.Match, Action: a.Action,
		Label: a.Label, Tier: a.Tier, Options: maps.Clone(a.Options), ExternalIDs: maps.Clone(a.ExternalIDs)}
}

// closure compares the kept VIP closure: the tenant router's identity and
// route set, the mapped attachment, and that no tenant route holds the VIP.
func (g *retireGuards) closure(r NLBRetire) error {
	ten := &NLBRouter{UUID: r.TenantRouter.UUID, Name: r.TenantRouter.Name, StaticRoutes: slices.Clone(r.TenantRouter.StaticRoutes),
		ExternalIDs: maps.Clone(r.TenantRouter.ExternalIDs)}
	if err := g.equal("tenant router", ten, nil, &ten.Name, &ten.ExternalIDs, &ten.StaticRoutes); err != nil {
		return err
	}
	sw := &NLBSwitch{UUID: r.MappedSwitch.UUID, Name: r.MappedSwitch.Name, ExternalIDs: maps.Clone(r.MappedSwitch.ExternalIDs)}
	if err := g.equal("mapped switch", sw, nil, &sw.Name, &sw.ExternalIDs); err != nil {
		return err
	}
	g.holder("mapped switch port holder", "Logical_Switch", "ports", r.MappedPort.UUID, sw.UUID)
	lsp := cloneLSP(r.MappedPort)
	lsp.Options = maps.Clone(r.MappedPort.Options)
	if err := g.equal("mapped switch port", lsp, nil, &lsp.Name, &lsp.Type, &lsp.Addresses, &lsp.Options, &lsp.ExternalIDs, &lsp.Enabled); err != nil {
		return err
	}
	g.holder("mapped router port holder", "Logical_Router", "ports", r.MappedRouterPort.UUID, ten.UUID)
	lrp := &nbdb.LogicalRouterPort{UUID: r.MappedRouterPort.UUID, Name: r.MappedRouterPort.Name,
		Networks: slices.Clone(r.MappedRouterPort.Networks), ExternalIDs: maps.Clone(r.MappedRouterPort.ExternalIDs)}
	if err := g.equal("mapped router port", lrp, nil, &lrp.Name, &lrp.ExternalIDs, &lrp.Networks); err != nil {
		return err
	}
	c := NLBVIPClosure{Prefix: r.Prefix}
	for _, id := range r.TenantRouter.StaticRoutes {
		for _, prefix := range c.vipPrefixes() {
			rt := &nbdb.LogicalRouterStaticRoute{UUID: id, IPPrefix: prefix}
			if err := g.none("tenant route", rt, &rt.IPPrefix,
				model.Condition{Field: &rt.UUID, Function: ovsdb.ConditionEqual, Value: id},
				model.Condition{Field: &rt.IPPrefix, Function: ovsdb.ConditionEqual, Value: prefix}); err != nil {
				return err
			}
		}
	}
	return nil
}

// routerPort compares an owned router port, its gateway chassis and that
// parent alone holds it, with no NAT rule on it.
func (g *retireGuards) routerPort(p NLBRouterPort, parent string) error {
	lrp := &nbdb.LogicalRouterPort{UUID: p.Port.UUID, Name: p.Port.Name, MAC: p.Port.MAC, Networks: slices.Clone(p.Port.Networks),
		GatewayChassis: slices.Clone(p.Port.GatewayChassis), Peer: clonePtr(p.Port.Peer), Options: maps.Clone(p.Port.Options),
		ExternalIDs: maps.Clone(p.Port.ExternalIDs)}
	if err := g.equal("owned router port", lrp, []string{"ha_chassis_group"}, &lrp.Name, &lrp.MAC, &lrp.Networks,
		&lrp.GatewayChassis, &lrp.Peer, &lrp.Options, &lrp.ExternalIDs); err != nil {
		return err
	}
	g.holder("owned router port holder", "Logical_Router", "ports", p.Port.UUID, parent)
	nat := &NLBNAT{GatewayPort: &lrp.UUID}
	if err := g.none("owned router port holder", nat, &nat.GatewayPort,
		model.Condition{Field: &nat.GatewayPort, Function: ovsdb.ConditionEqual, Value: &lrp.UUID}); err != nil {
		return err
	}
	if gc := p.Gateway; gc != nil {
		row := &nbdb.GatewayChassis{UUID: gc.UUID, Name: gc.Name, ChassisName: gc.ChassisName, Priority: gc.Priority,
			Options: maps.Clone(gc.Options), ExternalIDs: maps.Clone(gc.ExternalIDs)}
		if err := g.equal("owned gateway chassis", row, nil, &row.Name, &row.ChassisName, &row.Priority, &row.Options, &row.ExternalIDs); err != nil {
			return err
		}
		g.holder("owned gateway chassis holder", "Logical_Router_Port", "gateway_chassis", gc.UUID, p.Port.UUID)
	}
	return nil
}

// switchPort compares an owned switch port and that parent alone holds it.
func (g *retireGuards) switchPort(p nbdb.LogicalSwitchPort, parent string) error {
	lsp := cloneLSP(p)
	lsp.Options = maps.Clone(p.Options)
	if err := g.equal("owned switch port", lsp, []string{"ha_chassis_group"}, &lsp.Name, &lsp.Type, &lsp.Addresses,
		&lsp.Options, &lsp.Enabled, &lsp.ExternalIDs); err != nil {
		return err
	}
	g.holder("owned switch port holder", "Logical_Switch", "ports", p.UUID, parent)
	return nil
}

// graph compares the shared target parents, each owned row with the one
// row that holds it, and the absence of every other referrer.
func (g *retireGuards) graph(r NLBRetire) (retireRefs, error) {
	gr := r.Graph
	ts := cloneNLBSwitch(gr.Transit)
	if err := g.equal("transit switch", ts, []string{"load_balancer_group", "forwarding_groups"}, &ts.Name, &ts.ExternalIDs,
		&ts.Ports, &ts.ACLs, &ts.QoSRules, &ts.LoadBalancer); err != nil {
		return retireRefs{}, err
	}
	if sw := gr.TargetSwitch; sw != nil {
		t := &NLBSwitch{UUID: sw.UUID, Name: sw.Name, ExternalIDs: maps.Clone(sw.ExternalIDs)}
		if err := g.equal("target switch", t, nil, &t.Name, &t.ExternalIDs); err != nil {
			return retireRefs{}, err
		}
	} else {
		gone := &NLBSwitch{Name: gr.TargetSwitchName}
		if err := g.none("target switch", gone, &gone.Name,
			model.Condition{Field: &gone.Name, Function: ovsdb.ConditionEqual, Value: gone.Name}); err != nil {
			return retireRefs{}, err
		}
		port := &nbdb.LogicalSwitchPort{Name: gr.TargetPort.Name}
		if err := g.none("collected target port", port, &port.Name,
			model.Condition{Field: &port.Name, Function: ovsdb.ConditionEqual, Value: port.Name}); err != nil {
			return retireRefs{}, err
		}
		// The mark is the only owned QoS row, so no row may carry the tags.
		q := &NLBQoS{UUID: nlbRetireProbe + "_qos", Direction: "from-lport", Match: probeName(r), ExternalIDs: maps.Clone(r.Tags)}
		if err := g.untagged("collected mark", q, q.UUID, r.LBTags, nil); err != nil {
			return retireRefs{}, err
		}
	}
	if gr.policed() {
		if pg := gr.TargetGroup; pg != nil {
			row := &nbdb.PortGroup{UUID: pg.UUID, Name: pg.Name, ExternalIDs: maps.Clone(pg.ExternalIDs)}
			if err := g.equal("target port group", row, nil, &row.Name, &row.ExternalIDs); err != nil {
				return retireRefs{}, err
			}
		} else {
			// Only the transit ACLs may still carry the scope tags.
			a := &NLBACL{UUID: nlbRetireProbe + "_acl", Direction: "to-lport", Match: probeName(r), Action: "drop",
				ExternalIDs: maps.Clone(r.Tags)}
			var transit []string
			for _, t := range gr.TransitACLs {
				transit = append(transit, t.UUID)
			}
			if err := g.untagged("collected target ACL", a, a.UUID, r.LBTags, transit); err != nil {
				return retireRefs{}, err
			}
		}
	}

	if err := g.routerPort(gr.TenantPort, r.TenantRouter.UUID); err != nil {
		return retireRefs{}, err
	}
	for _, p := range gr.ServicePorts {
		if err := g.routerPort(p, r.Router.UUID); err != nil {
			return retireRefs{}, err
		}
	}
	owned := []string{}
	for _, p := range gr.TransitPorts {
		if err := g.switchPort(p, gr.Transit.UUID); err != nil {
			return retireRefs{}, err
		}
		owned = append(owned, p.UUID)
	}
	if gr.TargetSwitch != nil {
		if err := g.switchPort(gr.TargetPort, gr.TargetSwitch.UUID); err != nil {
			return retireRefs{}, err
		}
		owned = append(owned, gr.TargetPort.UUID)
	}
	for _, rt := range gr.Routes {
		row := &nbdb.LogicalRouterStaticRoute{UUID: rt.UUID, IPPrefix: rt.IPPrefix, Nexthop: rt.Nexthop,
			OutputPort: clonePtr(rt.OutputPort), Policy: clonePtr(rt.Policy), ExternalIDs: maps.Clone(rt.ExternalIDs)}
		if err := g.equal("owned route", row, nil, &row.IPPrefix, &row.Nexthop, &row.OutputPort, &row.Policy, &row.ExternalIDs); err != nil {
			return retireRefs{}, err
		}
		g.holder("owned route holder", "Logical_Router", "static_routes", rt.UUID, r.Router.UUID)
	}
	acl := func(a NLBACL) error {
		row := cloneNLBACL(a)
		return g.equal("owned ACL", row, nil, &row.Direction, &row.Priority, &row.Match, &row.Action, &row.Label, &row.Tier,
			&row.Options, &row.ExternalIDs)
	}
	var transitACLs []string
	for _, a := range gr.TransitACLs {
		if err := acl(a); err != nil {
			return retireRefs{}, err
		}
		g.holder("owned ACL holder", "Logical_Switch", "acls", a.UUID, gr.Transit.UUID)
		transitACLs = append(transitACLs, a.UUID)
	}
	var switchACLs []string
	if gr.TargetGroup != nil {
		if err := acl(*gr.TargetACL); err != nil {
			return retireRefs{}, err
		}
		g.holder("owned ACL holder", "Port_Group", "acls", gr.TargetACL.UUID, gr.TargetGroup.UUID)
		switchACLs = append(switchACLs, gr.TargetACL.UUID)
	}
	if gr.TargetSwitch != nil && gr.Mark != nil {
		q := gr.Mark
		row := &NLBQoS{UUID: q.UUID, Direction: q.Direction, Priority: q.Priority, Match: q.Match, Action: maps.Clone(q.Action),
			Bandwidth: maps.Clone(q.Bandwidth), ExternalIDs: maps.Clone(q.ExternalIDs)}
		if err := g.equal("owned QoS", row, nil, &row.Direction, &row.Priority, &row.Match, &row.Action, &row.Bandwidth, &row.ExternalIDs); err != nil {
			return retireRefs{}, err
		}
		g.holder("owned QoS holder", "Logical_Switch", "qos_rules", q.UUID, gr.TargetSwitch.UUID)
	}
	if p := gr.Return; p != nil {
		row := &nbdb.LogicalRouterPolicy{UUID: p.UUID, Priority: p.Priority, Match: p.Match, Action: p.Action,
			Nexthop: clonePtr(p.Nexthop), Nexthops: slices.Clone(p.Nexthops), Options: maps.Clone(p.Options), ExternalIDs: maps.Clone(p.ExternalIDs)}
		if err := g.equal("owned policy", row, nil, &row.Priority, &row.Match, &row.Action, &row.Nexthop, &row.Nexthops,
			&row.Options, &row.ExternalIDs); err != nil {
			return retireRefs{}, err
		}
		g.holder("owned policy holder", "Logical_Router", "policies", p.UUID, r.TenantRouter.UUID)
	}

	return retireRefs{ports: owned, transitACLs: transitACLs, switchACLs: switchACLs}, nil
}

// retireRefs are the owned UUIDs that no port group, and no switch other
// than the transit switch, may hold.
type retireRefs struct {
	ports, transitACLs, switchACLs []string
}

// referrers compares that only the service router holds the load balancer and
// no other scoped one exists, and that no port group or other switch holds an
// owned port or ACL that the graph does not place there.
func (g *retireGuards) referrers(r NLBRetire, refs retireRefs) error {
	var lbs []string
	if r.Current != nil {
		lbs = []string{r.Current.UUID}
		g.holder("load balancer holder", "Logical_Router", "load_balancer", r.Current.UUID, r.Router.UUID)
	}
	name := probeName(r)
	sw := &NLBSwitch{UUID: nlbRetireProbe + "_ls", Name: name, LoadBalancer: lbs, ACLs: refs.switchACLs}
	if err := g.unheld("switch referrer", sw, sw.UUID, probeColumn{"load_balancer", lbs}, probeColumn{"acls", refs.switchACLs}); err != nil {
		return err
	}
	pg := &nbdb.PortGroup{UUID: nlbRetireProbe + "_pg", Name: name, Ports: refs.ports, ACLs: refs.transitACLs}
	if err := g.unheld("port group referrer", pg, pg.UUID, probeColumn{"ports", refs.ports}, probeColumn{"acls", refs.transitACLs}); err != nil {
		return err
	}
	grp := &NLBLoadBalancerGroup{UUID: nlbRetireProbe + "_lbg", Name: name, LoadBalancer: lbs}
	if err := g.unheld("load balancer group referrer", grp, grp.UUID, probeColumn{"load_balancer", lbs}); err != nil {
		return err
	}
	lb := &NLBLoadBalancer{UUID: nlbRetireProbe + "_lb", Name: name, ExternalIDs: maps.Clone(r.LBTags)}
	return g.untagged("scoped load balancer", lb, lb.UUID, r.LBTags, lbs)
}

// retireOps compiles r: the witness, the load balancer, every named guard,
// then the detaches, the root deletes and the stamp. counted is the number
// of trailing operations that each change exactly one row.
func (w *NLBWriter) retireOps(r NLBRetire) (ops []ovsdb.Operation, l nlbLayout, counted int, err error) {
	if err := checkNLBRetire(r); err != nil {
		return nil, nlbLayout{}, 0, err
	}
	g := &retireGuards{w: w}
	router := cloneNLBRouter(r.Router)
	if err := g.equal("router", router, []string{"load_balancer_group"}, &router.Name, &router.ExternalIDs, &router.LoadBalancer, &router.Ports,
		&router.StaticRoutes, &router.Policies); err != nil {
		return nil, nlbLayout{}, 0, err
	}
	if r.Current != nil {
		cur := *r.Current
		cur.Vips, cur.ExternalIDs = maps.Clone(cur.Vips), maps.Clone(cur.ExternalIDs)
		if err := g.equal("load balancer", &cur, []string{"health_check"}, &cur.Name, &cur.Vips, &cur.Protocol, &cur.ExternalIDs); err != nil {
			return nil, nlbLayout{}, 0, err
		}
	}
	head := len(g.ops)
	if err := g.closure(r); err != nil {
		return nil, nlbLayout{}, 0, err
	}
	var refs retireRefs
	if r.Graph != nil {
		if refs, err = g.graph(r); err != nil {
			return nil, nlbLayout{}, 0, err
		}
	}
	if err := g.referrers(r, refs); err != nil {
		return nil, nlbLayout{}, 0, err
	}
	l = nlbLayout{lbGuard: r.Current != nil, parents: g.names[head:]}

	var effects []ovsdb.Operation
	mutate := func(what string, row model.Model, ms ...model.Mutation) error {
		m, err := w.client.Where(row).Mutate(row, ms...)
		if err != nil {
			return fmt.Errorf("NLB %s detach: %w", what, err)
		}
		effects = append(effects, m...)
		return nil
	}
	del := func(what string, row model.Model) error {
		d, err := w.client.Where(row).Delete()
		if err != nil {
			return fmt.Errorf("NLB %s delete: %w", what, err)
		}
		effects = append(effects, d...)
		return nil
	}
	svc := &NLBRouter{UUID: r.Router.UUID}
	var detach []model.Mutation
	if r.Current != nil {
		detach = append(detach, model.Mutation{Field: &svc.LoadBalancer, Mutator: ovsdb.MutateOperationDelete, Value: []string{r.Current.UUID}})
	}
	if gr := r.Graph; gr != nil {
		ten := &NLBRouter{UUID: r.TenantRouter.UUID}
		tm := []model.Mutation{{Field: &ten.Ports, Mutator: ovsdb.MutateOperationDelete, Value: []string{gr.TenantPort.Port.UUID}}}
		if gr.Return != nil {
			tm = append(tm, model.Mutation{Field: &ten.Policies, Mutator: ovsdb.MutateOperationDelete, Value: []string{gr.Return.UUID}})
		}
		if err := mutate("tenant router", ten, tm...); err != nil {
			return nil, nlbLayout{}, 0, err
		}
		if gr.TargetSwitch != nil {
			sw := &NLBSwitch{UUID: gr.TargetSwitch.UUID}
			sm := []model.Mutation{{Field: &sw.Ports, Mutator: ovsdb.MutateOperationDelete, Value: []string{gr.TargetPort.UUID}}}
			if gr.Mark != nil {
				sm = append(sm, model.Mutation{Field: &sw.QoSRules, Mutator: ovsdb.MutateOperationDelete, Value: []string{gr.Mark.UUID}})
			}
			if err := mutate("target switch", sw, sm...); err != nil {
				return nil, nlbLayout{}, 0, err
			}
		}
		if gr.TargetGroup != nil {
			pg := &nbdb.PortGroup{UUID: gr.TargetGroup.UUID}
			if err := mutate("target port group", pg, model.Mutation{Field: &pg.ACLs, Mutator: ovsdb.MutateOperationDelete,
				Value: []string{gr.TargetACL.UUID}}); err != nil {
				return nil, nlbLayout{}, 0, err
			}
		}
		detach = append(detach, model.Mutation{Field: &svc.Ports, Mutator: ovsdb.MutateOperationDelete, Value: slices.Clone(r.Router.Ports)})
		if len(r.Router.StaticRoutes) > 0 {
			detach = append(detach, model.Mutation{Field: &svc.StaticRoutes, Mutator: ovsdb.MutateOperationDelete,
				Value: slices.Clone(r.Router.StaticRoutes)})
		}
	}
	if len(detach) > 0 {
		if err := mutate("service router", svc, detach...); err != nil {
			return nil, nlbLayout{}, 0, err
		}
	}
	if r.Graph != nil {
		if err := del("transit switch", &NLBSwitch{UUID: r.Graph.Transit.UUID}); err != nil {
			return nil, nlbLayout{}, 0, err
		}
	}
	if r.Current != nil {
		if err := del("load balancer", &NLBLoadBalancer{UUID: r.Current.UUID}); err != nil {
			return nil, nlbLayout{}, 0, err
		}
	}
	stamped := &NLBRouter{UUID: r.Router.UUID, ExternalIDs: maps.Clone(r.Stamp)}
	stamp, err := w.client.Where(stamped).Update(stamped, &stamped.ExternalIDs)
	if err != nil {
		return nil, nlbLayout{}, 0, fmt.Errorf("NLB router stamp: %w", err)
	}
	effects = append(effects, stamp...)
	return append(g.ops, effects...), l, len(effects), nil
}

// Retire sends r as one transaction. A refused or unconfirmed write returns
// one of the ErrNLB errors, and a reply whose effects did not each change one
// row is ErrNLBWriteUnknown.
func (w *NLBWriter) Retire(ctx context.Context, r NLBRetire) error {
	ops, l, counted, err := w.retireOps(r)
	if err != nil {
		return err
	}
	results, err := w.client.Transact(ctx, ops...)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNLBWriteUnknown, err)
	}
	return checkUnpublishResults(results, ops, l, counted)
}
