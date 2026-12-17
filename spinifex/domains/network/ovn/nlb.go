package ovn

import (
	"context"
	"errors"
	"fmt"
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
}

// NLBGroupName is the name of the load balancer group of one VPC.
func NLBGroupName(vpcID string) string { return "nlb-" + vpcID }

// NLBRowName is the name of a load balancer row of one NLB. A sticky row
// carries the listeners that keep a client on one target by source address.
func NLBRowName(lbID, protocol string, sticky bool) string {
	if sticky {
		return "nlb-" + lbID + "-" + protocol + "-sticky"
	}
	return "nlb-" + lbID + "-" + protocol
}

type nlbRow struct {
	name       string
	lbID       string
	protocol   string
	vips       map[string]string
	selection  []string
	externalID map[string]string
}

// ApplyNLBIntents makes the Northbound load balancer rows of one VPC match
// intents in one transaction. It writes only rows that carry the NLB owner key.
// A foreign row of an NLB row name makes it fail before it writes anything.
func (c *LiveClient) ApplyNLBIntents(ctx context.Context, vpcID string, intents []networkv1.NLBIntent) (NLBApplyResult, error) {
	var res NLBApplyResult
	want, err := buildNLBRows(vpcID, intents)
	if err != nil {
		return res, err
	}

	var rows []nbdb.LoadBalancer
	if err := c.client.List(ctx, &rows); err != nil {
		return res, fmt.Errorf("list load balancers: %w", err)
	}
	var groups []nbdb.LoadBalancerGroup
	if err := c.client.WhereCache(func(g *nbdb.LoadBalancerGroup) bool { return g.Name == NLBGroupName(vpcID) }).List(ctx, &groups); err != nil {
		return res, fmt.Errorf("list load balancer groups: %w", err)
	}
	var switches []nbdb.LogicalSwitch
	if err := c.client.List(ctx, &switches); err != nil {
		return res, fmt.Errorf("list logical switches: %w", err)
	}

	byName := make(map[string][]*nbdb.LoadBalancer)
	for i := range rows {
		byName[rows[i].Name] = append(byName[rows[i].Name], &rows[i])
	}
	var ops []ovsdb.Operation
	var inserts, updates []ovsdb.Operation
	keep := make(map[string]bool) // UUIDs of rows that stay
	var members []string          // group members, as UUIDs or named UUIDs

	for _, name := range slices.Sorted(maps.Keys(want)) {
		w := want[name]
		found := byName[name]
		if len(found) > 1 {
			return res, fmt.Errorf("load balancer name %s is held by %d rows", name, len(found))
		}
		if len(found) == 0 {
			row := nbdb.LoadBalancer{
				UUID:            namedUUID("nlb_", name),
				Name:            name,
				Protocol:        &w.protocol,
				Vips:            w.vips,
				SelectionFields: w.selection,
				ExternalIDs:     w.externalID,
			}
			op, err := c.client.Create(&row)
			if err != nil {
				return res, fmt.Errorf("create load balancer %s ops: %w", name, err)
			}
			inserts = append(inserts, op...)
			members = append(members, row.UUID)
			res.Created++
			continue
		}
		cur := found[0]
		if owner := cur.ExternalIDs[ExternalIDNLBID]; owner != w.lbID || cur.ExternalIDs[ExternalIDVPCID] != vpcID {
			return res, fmt.Errorf("load balancer %s exists and is not owned by NLB %s of VPC %s", name, w.lbID, vpcID)
		}
		keep[cur.UUID] = true
		members = append(members, cur.UUID)
		if sameNLBRow(cur, w) {
			continue
		}
		upd := nbdb.LoadBalancer{UUID: cur.UUID, Protocol: &w.protocol, Vips: w.vips, SelectionFields: w.selection, ExternalIDs: w.externalID}
		op, err := c.client.Where(&upd).Update(&upd, &upd.Protocol, &upd.Vips, &upd.SelectionFields, &upd.ExternalIDs)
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

	// A member that this VPC does not own means the group is not ours.
	var group *nbdb.LoadBalancerGroup
	if len(groups) > 0 {
		group = &groups[0]
		owned := make(map[string]bool, len(rows))
		for i := range rows {
			if rows[i].ExternalIDs[ExternalIDNLBID] != "" && rows[i].ExternalIDs[ExternalIDVPCID] == vpcID {
				owned[rows[i].UUID] = true
			}
		}
		for _, m := range group.LoadBalancer {
			if !owned[m] && slices.ContainsFunc(rows, func(r nbdb.LoadBalancer) bool { return r.UUID == m }) {
				return res, fmt.Errorf("load balancer group %s holds a row that VPC %s does not own", group.Name, vpcID)
			}
		}
	}

	var groupOps, switchOps, groupDeleteOps []ovsdb.Operation
	if len(want) == 0 {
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

	ops = slices.Concat(inserts, updates, groupOps, switchOps, pruneOps, groupDeleteOps)
	if len(ops) == 0 {
		return res, nil
	}
	if err := c.transactOps(ctx, ops); err != nil {
		return NLBApplyResult{}, fmt.Errorf("apply NLB intents of %s transact: %w", vpcID, err)
	}
	return res, nil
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

func sameNLBRow(cur *nbdb.LoadBalancer, w *nlbRow) bool {
	return cur.Protocol != nil && *cur.Protocol == w.protocol &&
		maps.Equal(cur.Vips, w.vips) &&
		slices.Equal(cur.SelectionFields, w.selection) &&
		maps.Equal(cur.ExternalIDs, w.externalID)
}

func sameSet(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// buildNLBRows computes the rows the intents ask for. A row without any VIP
// is left out.
func buildNLBRows(vpcID string, intents []networkv1.NLBIntent) (map[string]*nlbRow, error) {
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
				name := NLBRowName(in.LoadBalancerID, l.Protocol, sticky)
				row := want[name]
				if row == nil {
					row = &nlbRow{
						name:     name,
						lbID:     in.LoadBalancerID,
						protocol: l.Protocol,
						vips:     make(map[string]string),
						externalID: map[string]string{
							ExternalIDNLBID:         in.LoadBalancerID,
							ExternalIDNLBAccount:    in.AccountID,
							ExternalIDVPCID:         vpcID,
							ExternalIDNLBGeneration: strconv.FormatUint(in.Generation, 10),
						},
					}
					if sticky {
						row.selection = []string{nbdb.LoadBalancerSelectionFieldsIPSrc}
					}
					want[name] = row
				}
				key := net.JoinHostPort(m.PrivateVIP, strconv.Itoa(l.Port))
				if _, dup := row.vips[key]; dup {
					errs = append(errs, fmt.Errorf("NLB %s serves %s %s twice", in.LoadBalancerID, l.Protocol, key))
					continue
				}
				backends := make([]string, 0, len(l.Backends))
				for _, b := range l.Backends {
					backends = append(backends, net.JoinHostPort(b.IP, strconv.Itoa(b.Port)))
				}
				slices.Sort(backends)
				row.vips[key] = strings.Join(slices.Compact(backends), ",")
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return want, nil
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
	want, err := buildNLBRows(vpcID, intents)
	if err != nil {
		return nil, err
	}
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
	out := make(map[string]uint64, len(intents))
	for _, in := range intents {
		ok := true
		expected := 0
		for name, w := range want {
			if w.lbID != in.LoadBalancerID {
				continue
			}
			expected++
			if cur := byName[name]; cur == nil || !sameNLBRow(cur, w) {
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
