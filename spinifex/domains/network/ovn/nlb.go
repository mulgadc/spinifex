package ovn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// NLBApplyResult counts what one ApplyNLBIntents call changed.
type NLBApplyResult struct {
	Created  int
	Updated  int
	Pruned   int
	Switches int // switches that gained or lost the group
	ARPPorts int // router ports whose arp_proxy answer changed
	ACLs     int // VIP filter ACLs added or removed, summed over the switches
	// ProbePorts counts probe ports created, changed or removed.
	ProbePorts int
	// ReplyRows counts reply marks and reply allows added or removed.
	ReplyRows int
}

// nlbOpsHook lets a test see the operations of an apply before they run.
var nlbOpsHook func([]ovsdb.Operation)

// NLBGroupName is the name of the load balancer group of one VPC.
func NLBGroupName(vpcID string) string { return "nlb-" + vpcID }

// NLBGatewayGroupName is the name of the load balancer group that the VPC
// router holds. Only public rows are in it, and no switch holds it.
func NLBGatewayGroupName(vpcID string) string { return "nlb-" + vpcID + "-gw" }

// The topology package owns these names and imports this package, so they
// are kept here too. A test holds them equal.
const externalSwitchShared = "ext-shared"

func vpcRouterName(vpcID string) string { return "vpc-" + vpcID }

// neighborResponderAll makes the router answer ARP for a public VIP that is
// in no router subnet.
var neighborResponderAll = map[string]string{"neighbor_responder": "all"}

// NLBRowName is the name of a load balancer row of one NLB. A sticky row
// carries the listeners that keep a client on one target by source address.
func NLBRowName(lbID, protocol string, sticky bool) string {
	if sticky {
		return "nlb-" + lbID + "-" + protocol + "-sticky"
	}
	return "nlb-" + lbID + "-" + protocol
}

// NLBPublicRowName is the name of the router row that serves the public VIP of
// the listeners of a row.
func NLBPublicRowName(lbID, protocol string, sticky bool) string {
	return NLBRowName(lbID, protocol, sticky) + "-pub"
}

type nlbRow struct {
	name       string
	lbID       string
	protocol   string
	vips       map[string]string
	selection  []string
	externalID map[string]string
	options    map[string]string
	// public marks a row of the gateway group. It serves the public VIPs.
	public bool
	// monitor marks a row that only holds native health checks. It serves
	// nothing and is no member of the load balancer group.
	monitor bool
	ipPorts map[string]string
	// checks holds the options of the health check of each VIP key.
	checks map[string]map[string]string
}

// ApplyNLBIntents makes the Northbound load balancer rows of one VPC match
// intents in one transaction. It writes only rows that carry the NLB owner key.
// A foreign row of an NLB row name makes it fail before it writes anything.
func (c *LiveClient) ApplyNLBIntents(ctx context.Context, vpcID string, intents []networkv1.NLBIntent) (NLBApplyResult, error) {
	var res NLBApplyResult
	var rows []nbdb.LoadBalancer
	if err := c.client.List(ctx, &rows); err != nil {
		return res, fmt.Errorf("list load balancers: %w", err)
	}
	var groups, gwGroups []nbdb.LoadBalancerGroup
	if err := c.client.WhereCache(func(g *nbdb.LoadBalancerGroup) bool { return g.Name == NLBGroupName(vpcID) }).List(ctx, &groups); err != nil {
		return res, fmt.Errorf("list load balancer groups: %w", err)
	}
	if err := c.client.WhereCache(func(g *nbdb.LoadBalancerGroup) bool { return g.Name == NLBGatewayGroupName(vpcID) }).List(ctx, &gwGroups); err != nil {
		return res, fmt.Errorf("list load balancer groups: %w", err)
	}
	var switches []nbdb.LogicalSwitch
	if err := c.client.List(ctx, &switches); err != nil {
		return res, fmt.Errorf("list logical switches: %w", err)
	}
	var routers []nbdb.LogicalRouter
	if err := c.client.List(ctx, &routers); err != nil {
		return res, fmt.Errorf("list logical routers: %w", err)
	}
	subnetPorts, err := c.subnetRouterPorts(ctx, vpcID, switches)
	if err != nil {
		return res, err
	}
	targetPorts, err := c.nlbPortIndex(ctx, vpcID, switches)
	if err != nil {
		return res, err
	}
	hcs, err := c.listHealthChecks(ctx)
	if err != nil {
		return res, err
	}
	want, err := buildNLBRows(vpcID, intents, targetPorts)
	if err != nil {
		return res, err
	}

	byName := make(map[string][]*nbdb.LoadBalancer)
	for i := range rows {
		byName[rows[i].Name] = append(byName[rows[i].Name], &rows[i])
	}
	var ops []ovsdb.Operation
	var inserts, updates []ovsdb.Operation
	keep := make(map[string]bool) // UUIDs of rows that stay
	var members []string          // group members, as UUIDs or named UUIDs
	var gwMembers []string        // gateway group members, the same way
	addMember := func(w *nlbRow, uuid string) {
		switch {
		case w.monitor:
		case w.public:
			gwMembers = append(gwMembers, uuid)
		default:
			members = append(members, uuid)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(want)) {
		w := want[name]
		found := byName[name]
		if len(found) > 1 {
			return res, fmt.Errorf("load balancer name %s is held by %d rows", name, len(found))
		}
		if len(found) == 0 {
			hcRefs, hcOps, err := c.healthInserts(w)
			if err != nil {
				return res, err
			}
			row := nbdb.LoadBalancer{
				UUID:            namedUUID("nlb_", name),
				Name:            name,
				Protocol:        &w.protocol,
				Vips:            w.vips,
				SelectionFields: w.selection,
				ExternalIDs:     w.externalID,
				Options:         w.options,
				HealthCheck:     hcRefs,
				IPPortMappings:  w.ipPorts,
			}
			op, err := c.client.Create(&row)
			if err != nil {
				return res, fmt.Errorf("create load balancer %s ops: %w", name, err)
			}
			inserts = append(inserts, hcOps...)
			inserts = append(inserts, op...)
			addMember(w, row.UUID)
			res.Created++
			continue
		}
		cur := found[0]
		if owner := cur.ExternalIDs[ExternalIDNLBID]; owner != w.lbID || cur.ExternalIDs[ExternalIDVPCID] != vpcID {
			return res, fmt.Errorf("load balancer %s exists and is not owned by NLB %s of VPC %s", name, w.lbID, vpcID)
		}
		keep[cur.UUID] = true
		addMember(w, cur.UUID)
		if sameNLBRow(cur, w, hcs) {
			continue
		}
		upd := nbdb.LoadBalancer{UUID: cur.UUID, Protocol: &w.protocol, Vips: w.vips, SelectionFields: w.selection, ExternalIDs: w.externalID, Options: w.options}
		fields := []any{&upd.Protocol, &upd.Vips, &upd.SelectionFields, &upd.ExternalIDs, &upd.Options}
		if w.monitor {
			var hcOps []ovsdb.Operation
			if upd.HealthCheck, hcOps, err = c.healthInserts(w); err != nil {
				return res, err
			}
			inserts = append(inserts, hcOps...)
			upd.IPPortMappings = w.ipPorts
			fields = append(fields, &upd.HealthCheck, &upd.IPPortMappings)
		}
		op, err := c.client.Where(&upd).Update(&upd, fields...)
		if err != nil {
			return res, fmt.Errorf("update load balancer %s ops: %w", name, err)
		}
		updates = append(updates, op...)
		res.Updated++
	}

	// Prune the rows of this VPC that no intent produces now.
	var pruneOps []ovsdb.Operation
	for i := range rows {
		r := &rows[i]
		if keep[r.UUID] || r.ExternalIDs[ExternalIDNLBID] == "" || r.ExternalIDs[ExternalIDVPCID] != vpcID {
			continue
		}
		if _, wanted := want[r.Name]; wanted {
			continue
		}
		op, err := c.client.Where(r).Delete()
		if err != nil {
			return res, fmt.Errorf("delete load balancer %s ops: %w", r.Name, err)
		}
		pruneOps = append(pruneOps, op...)
		res.Pruned++
	}

	var group, gwGroup *nbdb.LoadBalancerGroup
	if len(groups) > 0 {
		group = &groups[0]
	}
	if len(gwGroups) > 0 {
		gwGroup = &gwGroups[0]
	}
	for _, g := range []*nbdb.LoadBalancerGroup{group, gwGroup} {
		if err := groupOwned(g, rows, vpcID); err != nil {
			return res, err
		}
	}

	serving, public := 0, 0
	for _, w := range want {
		switch {
		case w.monitor:
		case w.public:
			public++
		default:
			serving++
		}
	}
	var groupOps, switchOps, groupDeleteOps []ovsdb.Operation
	if serving == 0 {
		if group != nil {
			for i := range switches {
				if !slices.Contains(switches[i].LoadBalancerGroup, group.UUID) {
					continue
				}
				op, err := c.groupMutation(&switches[i], group.UUID, ovsdb.MutateOperationDelete)
				if err != nil {
					return res, err
				}
				switchOps = append(switchOps, op...)
				res.Switches++
			}
			op, err := c.client.Where(group).Delete()
			if err != nil {
				return res, fmt.Errorf("delete load balancer group ops: %w", err)
			}
			groupDeleteOps = op
		}
	} else {
		groupUUID := ""
		if group == nil {
			g := nbdb.LoadBalancerGroup{UUID: namedUUID("nlbg_", vpcID), Name: NLBGroupName(vpcID), LoadBalancer: members}
			op, err := c.client.Create(&g)
			if err != nil {
				return res, fmt.Errorf("create load balancer group ops: %w", err)
			}
			groupOps = op
			groupUUID = g.UUID
		} else {
			groupUUID = group.UUID
			if !sameSet(group.LoadBalancer, members) {
				upd := nbdb.LoadBalancerGroup{UUID: group.UUID, LoadBalancer: members}
				op, err := c.client.Where(&upd).Update(&upd, &upd.LoadBalancer)
				if err != nil {
					return res, fmt.Errorf("update load balancer group ops: %w", err)
				}
				groupOps = op
			}
		}
		for i := range switches {
			ls := &switches[i]
			has := slices.Contains(ls.LoadBalancerGroup, groupUUID)
			isVPC := isVPCSubnetSwitch(ls, vpcID)
			var mutator ovsdb.Mutator
			switch {
			case isVPC && !has:
				mutator = ovsdb.MutateOperationInsert
			case !isVPC && has:
				mutator = ovsdb.MutateOperationDelete
			default:
				continue
			}
			op, err := c.groupMutation(ls, groupUUID, mutator)
			if err != nil {
				return res, err
			}
			switchOps = append(switchOps, op...)
			res.Switches++
		}
	}

	if public > 0 && !hasSwitch(switches, externalSwitchShared) {
		return res, fmt.Errorf("external switch %s of the public VIPs is not found", externalSwitchShared)
	}
	gwOps, routerOps, gwDeleteOps, err := c.gatewayGroupOps(vpcID, gwGroup, gwMembers, public > 0, routers, switches, &res)
	if err != nil {
		return res, err
	}
	groupOps = append(groupOps, gwOps...)
	switchOps = append(switchOps, routerOps...)
	groupDeleteOps = append(groupDeleteOps, gwDeleteOps...)

	arpOps, arpChanged, err := arpProxyOps(c, subnetPorts, nlbARPAnswers(vpcID, intents))
	if err != nil {
		return res, err
	}
	res.ARPPorts = arpChanged

	pgs, sets, err := c.nlbFilterInputs(ctx)
	if err != nil {
		return res, err
	}
	filterAdd, filterRemove, filterChanged, err := c.nlbFilterOps(ctx, vpcID, switches, buildNLBFilters(vpcID, intents, c.nlbNames, pgs, sets))
	if err != nil {
		return res, err
	}
	res.ACLs = filterChanged

	probes, err := c.readProbeState(ctx, switches)
	if err != nil {
		return res, err
	}
	probeAdd, probeRemove, probeChanged, err := c.nlbProbeOps(vpcID, probes, buildProbePorts(vpcID, intents, switches, c.nlbNames, pgs, c.nlbProbeChassis))
	if err != nil {
		return res, err
	}
	res.ProbePorts = probeChanged

	reply, err := c.readReplyState(ctx, vpcID, switches)
	if err != nil {
		return res, err
	}
	marks, allows := buildReplyRows(intents, reply)
	replyAdd, replyRemove, replyChanged, err := c.nlbReplyOps(vpcID, switches, reply, marks, allows)
	if err != nil {
		return res, err
	}
	res.ReplyRows = replyChanged

	// A filter is written before the VIP row it guards and removed after the
	// row that stops serving the VIP.
	ops = slices.Concat(filterAdd, replyAdd, inserts, updates, groupOps, switchOps, arpOps, probeAdd, pruneOps, groupDeleteOps, probeRemove, replyRemove, filterRemove)
	if len(ops) == 0 {
		return res, nil
	}
	if nlbOpsHook != nil {
		nlbOpsHook(ops)
	}
	if err := c.transactOps(ctx, ops); err != nil {
		return NLBApplyResult{}, fmt.Errorf("apply NLB intents of %s transact: %w", vpcID, err)
	}
	return res, nil
}

// arpProxyKey is the option of a router-type switch port that makes OVN answer
// ARP for addresses behind the router port. The NLB writer owns the whole key.
const arpProxyKey = "arp_proxy"

// subnetRouterPorts returns the router-type switch port of each subnet switch
// of the VPC, by subnet ID. It is the one router port of the switch that carries
// the subnet ID. A subnet without exactly one such port is left out.
func (c *LiveClient) subnetRouterPorts(ctx context.Context, vpcID string, switches []nbdb.LogicalSwitch) (map[string]*nbdb.LogicalSwitchPort, error) {
	var ports []nbdb.LogicalSwitchPort
	if err := c.client.List(ctx, &ports); err != nil {
		return nil, fmt.Errorf("list logical switch ports: %w", err)
	}
	byUUID := make(map[string]*nbdb.LogicalSwitchPort, len(ports))
	for i := range ports {
		byUUID[ports[i].UUID] = &ports[i]
	}
	out := make(map[string]*nbdb.LogicalSwitchPort)
	for i := range switches {
		ls := &switches[i]
		if !isVPCSubnetSwitch(ls, vpcID) {
			continue
		}
		subnetID := ls.ExternalIDs[ExternalIDSubnetID]
		var found []*nbdb.LogicalSwitchPort
		for _, u := range ls.Ports {
			if p := byUUID[u]; p != nil && p.Type == "router" && p.ExternalIDs[ExternalIDSubnetID] == subnetID {
				found = append(found, p)
			}
		}
		if len(found) != 1 {
			slog.Debug("NLB ARP answer skipped: no single subnet router port", "subnet", subnetID, "ports", len(found))
			continue
		}
		out[subnetID] = found[0]
	}
	return out, nil
}

// nlbARPAnswers lists the VIPs of each subnet that OVN must answer ARP for,
// sorted and without repeats. A mapped VIP is answered with or without
// backends, as the network interface of a load balancer always is.
func nlbARPAnswers(vpcID string, intents []networkv1.NLBIntent) map[string][]string {
	out := make(map[string][]string)
	for _, in := range intents {
		if in.VpcID != vpcID {
			continue
		}
		for _, m := range in.Mappings {
			if m.PrivateVIP != "" {
				out[m.SubnetID] = append(out[m.SubnetID], m.PrivateVIP)
			}
		}
	}
	for k, v := range out {
		slices.Sort(v)
		out[k] = slices.Compact(v)
	}
	return out
}

// arpProxyOps changes only the arp_proxy key of each subnet router port, and
// only when it differs. Each change waits on the options it read, so a writer
// that changed them meanwhile fails the transaction instead of losing a key.
func arpProxyOps(c *LiveClient, ports map[string]*nbdb.LogicalSwitchPort, answers map[string][]string) (ops []ovsdb.Operation, changed int, err error) {
	for _, subnetID := range slices.Sorted(maps.Keys(ports)) {
		p := ports[subnetID]
		want := strings.Join(answers[subnetID], " ")
		cur, has := p.Options[arpProxyKey]
		if (!has && want == "") || (has && cur == want) {
			continue
		}
		options := p.Options
		if options == nil {
			options = map[string]string{}
		}
		current, err := ovsdb.NewOvsMap(options)
		if err != nil {
			return nil, 0, fmt.Errorf("encode options of %s: %w", p.Name, err)
		}
		wait := ensureWaitTimeoutMS
		ops = append(ops, ovsdb.Operation{
			Op:      ovsdb.OperationWait,
			Table:   "Logical_Switch_Port",
			Timeout: &wait,
			Where:   []ovsdb.Condition{{Column: "_uuid", Function: ovsdb.ConditionEqual, Value: ovsdb.UUID{GoUUID: p.UUID}}},
			Columns: []string{"options"},
			Until:   string(ovsdb.WaitConditionEqual),
			Rows:    []ovsdb.Row{{"options": current}},
		})
		var muts []model.Mutation
		if has {
			muts = append(muts, model.Mutation{Field: &p.Options, Mutator: ovsdb.MutateOperationDelete, Value: map[string]string{arpProxyKey: cur}})
		}
		if want != "" {
			muts = append(muts, model.Mutation{Field: &p.Options, Mutator: ovsdb.MutateOperationInsert, Value: map[string]string{arpProxyKey: want}})
		}
		mut, err := c.client.Where(p).Mutate(p, muts...)
		if err != nil {
			return nil, 0, fmt.Errorf("mutate options of %s ops: %w", p.Name, err)
		}
		ops = append(ops, mut...)
		changed++
	}
	return ops, changed, nil
}

// groupOwned fails when the group holds a row that this VPC does not own: then
// the group is not ours.
func groupOwned(g *nbdb.LoadBalancerGroup, rows []nbdb.LoadBalancer, vpcID string) error {
	if g == nil {
		return nil
	}
	for _, m := range g.LoadBalancer {
		i := slices.IndexFunc(rows, func(r nbdb.LoadBalancer) bool { return r.UUID == m })
		if i >= 0 && (rows[i].ExternalIDs[ExternalIDNLBID] == "" || rows[i].ExternalIDs[ExternalIDVPCID] != vpcID) {
			return fmt.Errorf("load balancer group %s holds a row that VPC %s does not own", g.Name, vpcID)
		}
	}
	return nil
}

// gatewayGroupOps makes the gateway group hold the public rows and makes the
// VPC router the only holder of the group. With no public row, the group is
// detached and deleted. A switch never holds the group.
func (c *LiveClient) gatewayGroupOps(vpcID string, group *nbdb.LoadBalancerGroup, members []string, wanted bool, routers []nbdb.LogicalRouter, switches []nbdb.LogicalSwitch, res *NLBApplyResult) (groupOps, attachOps, deleteOps []ovsdb.Operation, err error) {
	if !wanted && group == nil {
		return nil, nil, nil, nil
	}
	groupUUID := ""
	switch {
	case !wanted:
		groupUUID = group.UUID
		op, err := c.client.Where(group).Delete()
		if err != nil {
			return nil, nil, nil, fmt.Errorf("delete load balancer group ops: %w", err)
		}
		deleteOps = op
	case group == nil:
		g := nbdb.LoadBalancerGroup{UUID: namedUUID("nlbgw_", vpcID), Name: NLBGatewayGroupName(vpcID), LoadBalancer: members}
		op, err := c.client.Create(&g)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("create load balancer group ops: %w", err)
		}
		groupOps = op
		groupUUID = g.UUID
	default:
		groupUUID = group.UUID
		if !sameSet(group.LoadBalancer, members) {
			upd := nbdb.LoadBalancerGroup{UUID: group.UUID, LoadBalancer: members}
			op, err := c.client.Where(&upd).Update(&upd, &upd.LoadBalancer)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("update load balancer group ops: %w", err)
			}
			groupOps = op
		}
	}
	found := false
	for i := range routers {
		lr := &routers[i]
		has := slices.Contains(lr.LoadBalancerGroup, groupUUID)
		mine := wanted && lr.Name == vpcRouterName(vpcID)
		found = found || mine
		var mutator ovsdb.Mutator
		switch {
		case mine && !has:
			mutator = ovsdb.MutateOperationInsert
		case !mine && has:
			mutator = ovsdb.MutateOperationDelete
		default:
			continue
		}
		op, err := c.client.Where(lr).Mutate(lr, model.Mutation{Field: &lr.LoadBalancerGroup, Mutator: mutator, Value: []string{groupUUID}})
		if err != nil {
			return nil, nil, nil, fmt.Errorf("mutate load balancer group of router %s ops: %w", lr.Name, err)
		}
		attachOps = append(attachOps, op...)
	}
	if wanted && !found {
		return nil, nil, nil, fmt.Errorf("router %s of the public VIPs is not found", vpcRouterName(vpcID))
	}
	for i := range switches {
		if !slices.Contains(switches[i].LoadBalancerGroup, groupUUID) {
			continue
		}
		op, err := c.groupMutation(&switches[i], groupUUID, ovsdb.MutateOperationDelete)
		if err != nil {
			return nil, nil, nil, err
		}
		attachOps = append(attachOps, op...)
		res.Switches++
	}
	return groupOps, attachOps, deleteOps, nil
}

func (c *LiveClient) groupMutation(ls *nbdb.LogicalSwitch, groupUUID string, mutator ovsdb.Mutator) ([]ovsdb.Operation, error) {
	ops, err := c.client.Where(ls).Mutate(ls, model.Mutation{
		Field:   &ls.LoadBalancerGroup,
		Mutator: mutator,
		Value:   []string{groupUUID},
	})
	if err != nil {
		return nil, fmt.Errorf("mutate load balancer group of switch %s ops: %w", ls.Name, err)
	}
	return ops, nil
}

// isVPCSubnetSwitch reports whether ls is a subnet switch of the VPC. The
// shared external switch and the switches of other VPCs are not.
func isVPCSubnetSwitch(ls *nbdb.LogicalSwitch, vpcID string) bool {
	return ls.ExternalIDs[ExternalIDVPCID] == vpcID && ls.ExternalIDs[ExternalIDSubnetID] != ""
}

func sameNLBRow(cur *nbdb.LoadBalancer, w *nlbRow, hcs map[string]*nbdb.LoadBalancerHealthCheck) bool {
	return cur.Protocol != nil && *cur.Protocol == w.protocol &&
		maps.Equal(cur.Vips, w.vips) &&
		slices.Equal(cur.SelectionFields, w.selection) &&
		maps.Equal(cur.ExternalIDs, w.externalID) &&
		maps.Equal(cur.Options, w.options) &&
		maps.Equal(cur.IPPortMappings, w.ipPorts) &&
		sameHealth(cur, hcs, w)
}

func nlbExternalIDs(in networkv1.NLBIntent, vpcID string) map[string]string {
	return map[string]string{
		ExternalIDNLBID:         in.LoadBalancerID,
		ExternalIDNLBAccount:    in.AccountID,
		ExternalIDVPCID:         vpcID,
		ExternalIDNLBGeneration: strconv.FormatUint(in.Generation, 10),
	}
}

func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// buildNLBRows computes the rows the intents ask for, with the monitor rows of
// the native health checks. A row without any VIP is left out.
func buildNLBRows(vpcID string, intents []networkv1.NLBIntent, ports nlbPortIndex) (map[string]*nlbRow, error) {
	want := make(map[string]*nlbRow)
	seen := make(map[string]bool)
	var errs []error
	for _, in := range intents {
		if in.VpcID != vpcID {
			errs = append(errs, fmt.Errorf("NLB %s belongs to VPC %q, not %q", in.LoadBalancerID, in.VpcID, vpcID))
			continue
		}
		if in.LoadBalancerID == "" || seen[in.LoadBalancerID] {
			errs = append(errs, fmt.Errorf("NLB ID %q is empty or repeated", in.LoadBalancerID))
			continue
		}
		seen[in.LoadBalancerID] = true
		for _, m := range in.Mappings {
			if m.PrivateVIP == "" {
				continue
			}
			for _, l := range m.Listeners {
				if len(l.Backends) == 0 {
					continue
				}
				if l.Protocol != "tcp" && l.Protocol != "udp" {
					errs = append(errs, fmt.Errorf("NLB %s has listener protocol %q", in.LoadBalancerID, l.Protocol))
					continue
				}
				sticky := l.Stickiness.SourceIP()
				backends := make([]string, 0, len(l.Backends))
				for _, b := range l.Backends {
					backends = append(backends, net.JoinHostPort(b.IP, strconv.Itoa(b.Port)))
				}
				slices.Sort(backends)
				value := strings.Join(slices.Compact(backends), ",")
				port := strconv.Itoa(l.Port)
				row := nlbRowFor(want, in, vpcID, l.Protocol, sticky, false)
				keys := []string{net.JoinHostPort(m.PrivateVIP, port)}
				if m.PublicVIP != "" {
					keys = append(keys, net.JoinHostPort(m.PublicVIP, port))
				}
				for _, key := range keys {
					if _, dup := row.vips[key]; dup {
						errs = append(errs, fmt.Errorf("NLB %s serves %s %s twice", in.LoadBalancerID, l.Protocol, key))
						continue
					}
					row.vips[key] = value
				}
				if m.PublicVIP != "" {
					pub := nlbRowFor(want, in, vpcID, l.Protocol, sticky, true)
					pub.vips[keys[1]] = value
				}
			}
		}
		if err := addMonitorRows(want, vpcID, in, ports); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return want, nil
}

// nlbRowFor returns the wanted row of the listener kind, and adds it first if
// it is not there. A public row answers ARP for its VIPs on the router.
func nlbRowFor(want map[string]*nlbRow, in networkv1.NLBIntent, vpcID, protocol string, sticky, public bool) *nlbRow {
	name := NLBRowName(in.LoadBalancerID, protocol, sticky)
	if public {
		name = NLBPublicRowName(in.LoadBalancerID, protocol, sticky)
	}
	if row := want[name]; row != nil {
		return row
	}
	row := &nlbRow{
		name:       name,
		lbID:       in.LoadBalancerID,
		protocol:   protocol,
		vips:       make(map[string]string),
		externalID: nlbExternalIDs(in, vpcID),
		public:     public,
	}
	if sticky {
		row.selection = []string{nbdb.LoadBalancerSelectionFieldsIPSrc}
	}
	if public {
		row.options = maps.Clone(neighborResponderAll)
	}
	want[name] = row
	return row
}

// NLBOwnersByVPC lists the network load balancers that own rows in OVN, as the
// NLB IDs of each VPC.
func (c *LiveClient) NLBOwnersByVPC(ctx context.Context) (map[string][]string, error) {
	var rows []nbdb.LoadBalancer
	if err := c.client.List(ctx, &rows); err != nil {
		return nil, fmt.Errorf("list load balancers: %w", err)
	}
	out := make(map[string][]string)
	for i := range rows {
		id, vpc := rows[i].ExternalIDs[ExternalIDNLBID], rows[i].ExternalIDs[ExternalIDVPCID]
		if id == "" || vpc == "" || slices.Contains(out[vpc], id) {
			continue
		}
		out[vpc] = append(out[vpc], id)
	}
	for _, ids := range out {
		slices.Sort(ids)
	}
	return out, nil
}

// ReadNLBApplied reads the rows of one VPC back from the client cache and
// returns the generation of each intent whose rows are all present exactly as
// ApplyNLBIntents builds them, with no other row of that NLB left. An intent
// that the cache does not yet show is absent from the result.
func (c *LiveClient) ReadNLBApplied(ctx context.Context, vpcID string, intents []networkv1.NLBIntent) (map[string]uint64, error) {
	var rows []nbdb.LoadBalancer
	if err := c.client.List(ctx, &rows); err != nil {
		return nil, fmt.Errorf("list load balancers: %w", err)
	}
	byName := make(map[string]*nbdb.LoadBalancer, len(rows))
	owned := make(map[string][]string) // NLB ID to the names of its rows in this VPC
	for i := range rows {
		byName[rows[i].Name] = &rows[i]
		if id := rows[i].ExternalIDs[ExternalIDNLBID]; id != "" && rows[i].ExternalIDs[ExternalIDVPCID] == vpcID {
			owned[id] = append(owned[id], rows[i].Name)
		}
	}
	var switches []nbdb.LogicalSwitch
	if err := c.client.List(ctx, &switches); err != nil {
		return nil, fmt.Errorf("list logical switches: %w", err)
	}
	subnetPorts, err := c.subnetRouterPorts(ctx, vpcID, switches)
	if err != nil {
		return nil, err
	}
	targetPorts, err := c.nlbPortIndex(ctx, vpcID, switches)
	if err != nil {
		return nil, err
	}
	hcs, err := c.listHealthChecks(ctx)
	if err != nil {
		return nil, err
	}
	want, err := buildNLBRows(vpcID, intents, targetPorts)
	if err != nil {
		return nil, err
	}
	pgs, sets, err := c.nlbFilterInputs(ctx)
	if err != nil {
		return nil, err
	}
	byUUID, err := c.listACLs(ctx)
	if err != nil {
		return nil, err
	}
	filters := buildNLBFilters(vpcID, intents, c.nlbNames, pgs, sets)
	probes, err := c.readProbeState(ctx, switches)
	if err != nil {
		return nil, err
	}
	probeWant := buildProbePorts(vpcID, intents, switches, c.nlbNames, pgs, c.nlbProbeChassis)
	var gwGroups []nbdb.LoadBalancerGroup
	if err := c.client.WhereCache(func(g *nbdb.LoadBalancerGroup) bool { return g.Name == NLBGatewayGroupName(vpcID) }).List(ctx, &gwGroups); err != nil {
		return nil, fmt.Errorf("list load balancer groups: %w", err)
	}
	var routers []nbdb.LogicalRouter
	if err := c.client.WhereCache(func(r *nbdb.LogicalRouter) bool { return r.Name == vpcRouterName(vpcID) }).List(ctx, &routers); err != nil {
		return nil, fmt.Errorf("list logical routers: %w", err)
	}
	reply, err := c.readReplyState(ctx, vpcID, switches)
	if err != nil {
		return nil, err
	}
	marks, allows := buildReplyRows(intents, reply)
	out := make(map[string]uint64, len(intents))
	for _, in := range intents {
		ok := arpAnswersVIPs(subnetPorts, in) && filtersApplied(in.LoadBalancerID, vpcID, switches, byUUID, filters) &&
			probesApplied(in.LoadBalancerID, vpcID, probes, probeWant) && routerServes(in.LoadBalancerID, want, byName, gwGroups, routers, switches) &&
			replyApplied(in.LoadBalancerID, vpcID, switches, reply, marks, allows)
		expected := 0
		for name, w := range want {
			if !ok {
				break
			}
			if w.lbID != in.LoadBalancerID {
				continue
			}
			expected++
			if cur := byName[name]; cur == nil || !sameNLBRow(cur, w, hcs) {
				ok = false
				break
			}
		}
		if ok && len(owned[in.LoadBalancerID]) == expected {
			out[in.LoadBalancerID] = in.Generation
		}
	}
	return out, nil
}

// hasSwitch reports whether a switch of that name exists.
func hasSwitch(switches []nbdb.LogicalSwitch, name string) bool {
	return slices.ContainsFunc(switches, func(ls nbdb.LogicalSwitch) bool { return ls.Name == name })
}

// routerServes reports whether each public row of the load balancer is in the
// gateway group, the VPC router holds that group, and the shared external
// switch that holds the drops of the public VIPs exists.
func routerServes(lbID string, want map[string]*nlbRow, byName map[string]*nbdb.LoadBalancer, gwGroups []nbdb.LoadBalancerGroup, routers []nbdb.LogicalRouter, switches []nbdb.LogicalSwitch) bool {
	for name, w := range want {
		if !w.public || w.lbID != lbID {
			continue
		}
		cur := byName[name]
		if cur == nil || len(gwGroups) != 1 || len(routers) != 1 || !hasSwitch(switches, externalSwitchShared) ||
			!slices.Contains(gwGroups[0].LoadBalancer, cur.UUID) || !slices.Contains(routers[0].LoadBalancerGroup, gwGroups[0].UUID) {
			return false
		}
	}
	return true
}

// arpAnswersVIPs reports whether each mapped VIP of the intent is in the
// arp_proxy option of its subnet router port.
func arpAnswersVIPs(ports map[string]*nbdb.LogicalSwitchPort, in networkv1.NLBIntent) bool {
	for _, m := range in.Mappings {
		if m.PrivateVIP == "" {
			continue
		}
		p := ports[m.SubnetID]
		if p == nil || !slices.Contains(strings.Fields(p.Options[arpProxyKey]), m.PrivateVIP) {
			return false
		}
	}
	return true
}

// ReadNLBAbsent reads the client cache and reports, for each deleting intent,
// whether no OVN state of its load balancer remains in the VPC: no load
// balancer row, no VIP filter ACL on a subnet switch or the shared external
// switch, no probe port, no reply mark, and no VIP
// of the intent in the arp_proxy option of a subnet router port.
func (c *LiveClient) ReadNLBAbsent(ctx context.Context, vpcID string, intents []networkv1.NLBIntent) (map[string]bool, error) {
	var rows []nbdb.LoadBalancer
	if err := c.client.List(ctx, &rows); err != nil {
		return nil, fmt.Errorf("list load balancers: %w", err)
	}
	var switches []nbdb.LogicalSwitch
	if err := c.client.List(ctx, &switches); err != nil {
		return nil, fmt.Errorf("list logical switches: %w", err)
	}
	subnetPorts, err := c.subnetRouterPorts(ctx, vpcID, switches)
	if err != nil {
		return nil, err
	}
	byUUID, err := c.listACLs(ctx)
	if err != nil {
		return nil, err
	}
	probes, err := c.readProbeState(ctx, switches)
	if err != nil {
		return nil, err
	}
	reply, err := c.readReplyState(ctx, vpcID, switches)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(intents))
	for _, in := range intents {
		out[in.LoadBalancerID] = in.VpcID == vpcID && nlbStateAbsent(in, rows, switches, subnetPorts, byUUID) && probesAbsent(in.LoadBalancerID, probes) &&
			replyMarksAbsent(in.LoadBalancerID, switches, reply.qos)
	}
	return out, nil
}

func nlbStateAbsent(in networkv1.NLBIntent, rows []nbdb.LoadBalancer, switches []nbdb.LogicalSwitch, ports map[string]*nbdb.LogicalSwitchPort, acls map[string]*nbdb.ACL) bool {
	if slices.ContainsFunc(rows, func(r nbdb.LoadBalancer) bool { return r.ExternalIDs[ExternalIDNLBID] == in.LoadBalancerID }) {
		return false
	}
	for i := range switches {
		if _, ok := switchFilters(&switches[i], in.VpcID, nil); !ok {
			continue
		}
		for k := range ownedFilterACLs(&switches[i], acls, in.VpcID) {
			if k.lbID == in.LoadBalancerID {
				return false
			}
		}
	}
	for _, p := range ports {
		held := strings.Fields(p.Options[arpProxyKey])
		for _, m := range in.Mappings {
			if m.PrivateVIP != "" && slices.Contains(held, m.PrivateVIP) {
				return false
			}
		}
	}
	return true
}
