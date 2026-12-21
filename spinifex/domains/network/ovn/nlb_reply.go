package ovn

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

const (
	// NLBReplyMark is the packet mark of a reply from a target of a public
	// listener. Every NLB uses this one value, so no other mark may use it.
	NLBReplyMark = 0x4e4c0000

	// NLBReplyMarkPriority is the priority of the QoS row that marks a reply.
	NLBReplyMarkPriority = 100

	// NLBReplyMarkRole is the spinifex:role of a reply mark QoS row.
	NLBReplyMarkRole = "nlb-reply-mark"

	// NLBReplyAllowPriority puts the reply allow above the subnet egress drop
	// (1100) and below the system instance egress (1200).
	NLBReplyAllowPriority = 1150

	// NLBReplyAllowRole is the spinifex:role of a reply allow router policy.
	NLBReplyAllowRole = "nlb-reply-allow"

	// ExternalIDGate and ExternalIDGateSubnet stamp the subnet egress drop
	// policy, with GateDrop as the gate value.
	ExternalIDGate       = "spinifex:gate"
	ExternalIDGateSubnet = "spinifex:subnet"
	GateDrop             = "drop"

	replyAllowAction = "allow"
)

// subnetRouterPortName is the router port of a subnet on the VPC router.
func subnetRouterPortName(subnetID string) string { return "rtr-" + subnetID }

// replyMark is one wanted QoS row: it marks the replies of one target address
// and port on the switch of the subnet that holds the target.
type replyMark struct {
	lbID, switchName, match string
}

// replyKey identifies an owned reply mark by what it does.
type replyKey struct {
	lbID, match    string
	direction      nbdb.QoSDirection
	priority, mark int
}

func markKey(m replyMark) replyKey {
	return replyKey{lbID: m.lbID, match: m.match, direction: nbdb.QoSDirectionFromLport, priority: NLBReplyMarkPriority, mark: NLBReplyMark}
}

// allowKey identifies an owned reply allow policy by what it does.
type allowKey struct {
	subnetID, match, action string
	priority                int
}

// replyState is what the reply rows of one VPC depend on: the VPC router, the
// subnets that hold an egress drop with their address ranges, and the owned
// rows.
type replyState struct {
	router   *nbdb.LogicalRouter
	gated    map[string]netip.Prefix
	switchOf map[string]string // subnet ID to switch name
	qos      map[string]*nbdb.QoS
	policies map[string]*nbdb.LogicalRouterPolicy
}

func (c *LiveClient) readReplyState(ctx context.Context, vpcID string, switches []nbdb.LogicalSwitch) (replyState, error) {
	st := replyState{gated: map[string]netip.Prefix{}, switchOf: map[string]string{}, qos: map[string]*nbdb.QoS{}, policies: map[string]*nbdb.LogicalRouterPolicy{}}
	var routers []nbdb.LogicalRouter
	if err := c.client.WhereCache(func(r *nbdb.LogicalRouter) bool { return r.Name == vpcRouterName(vpcID) }).List(ctx, &routers); err != nil {
		return st, fmt.Errorf("list logical routers: %w", err)
	}
	var qos []nbdb.QoS
	if err := c.client.List(ctx, &qos); err != nil {
		return st, fmt.Errorf("list QoS rows: %w", err)
	}
	for i := range qos {
		st.qos[qos[i].UUID] = &qos[i]
	}
	for i := range switches {
		if isVPCSubnetSwitch(&switches[i], vpcID) {
			st.switchOf[switches[i].ExternalIDs[ExternalIDSubnetID]] = switches[i].Name
		}
	}
	if len(routers) != 1 {
		return st, nil
	}
	st.router = &routers[0]
	var policies []nbdb.LogicalRouterPolicy
	if err := c.client.List(ctx, &policies); err != nil {
		return st, fmt.Errorf("list logical router policies: %w", err)
	}
	var lrps []nbdb.LogicalRouterPort
	if err := c.client.List(ctx, &lrps); err != nil {
		return st, fmt.Errorf("list logical router ports: %w", err)
	}
	gated := make(map[string]bool)
	for i := range policies {
		p := &policies[i]
		if !slices.Contains(st.router.Policies, p.UUID) {
			continue
		}
		st.policies[p.UUID] = p
		if p.ExternalIDs[ExternalIDGate] == GateDrop && p.ExternalIDs[ExternalIDGateSubnet] != "" {
			gated[p.ExternalIDs[ExternalIDGateSubnet]] = true
		}
	}
	for i := range lrps {
		if !slices.Contains(st.router.Ports, lrps[i].UUID) {
			continue
		}
		for subnetID := range gated {
			if lrps[i].Name != subnetRouterPortName(subnetID) {
				continue
			}
			for _, n := range lrps[i].Networks {
				if p, err := netip.ParsePrefix(n); err == nil && p.Addr().Is4() {
					st.gated[subnetID] = p.Masked()
					break
				}
			}
		}
	}
	return st, nil
}

// buildReplyRows returns the reply marks and, by subnet, the reply allow
// matches that the intents need. Only a registered target of a public listener
// in a subnet with an egress drop needs them.
func buildReplyRows(intents []networkv1.NLBIntent, st replyState) ([]replyMark, map[string]string) {
	var marks []replyMark
	allows := make(map[string]string)
	subnets := slices.Sorted(maps.Keys(st.gated))
	seen := make(map[replyMark]bool)
	for _, in := range intents {
		for _, m := range in.Mappings {
			if m.PublicVIP == "" {
				continue
			}
			for _, l := range m.Listeners {
				if l.Protocol != "tcp" && l.Protocol != "udp" {
					continue
				}
				for _, t := range l.Registered {
					ip, err := netip.ParseAddr(t.IP)
					if err != nil || !ip.Is4() || t.Port <= 0 || t.Port > 65535 {
						continue
					}
					i := slices.IndexFunc(subnets, func(s string) bool { return st.gated[s].Contains(ip) })
					if i < 0 || st.switchOf[subnets[i]] == "" {
						continue
					}
					subnetID := subnets[i]
					rm := replyMark{
						lbID:       in.LoadBalancerID,
						switchName: st.switchOf[subnetID],
						match:      fmt.Sprintf("ct.est && ct.rpl && !ct.inv && ip4.src == %s && %s.src == %d", ip, l.Protocol, t.Port),
					}
					if !seen[rm] {
						seen[rm] = true
						marks = append(marks, rm)
					}
					allows[subnetID] = fmt.Sprintf("inport == %q && ip4.src == %s && pkt.mark == 0x%x", subnetRouterPortName(subnetID), st.gated[subnetID], NLBReplyMark)
				}
			}
		}
	}
	slices.SortFunc(marks, func(a, b replyMark) int {
		return cmp.Or(cmp.Compare(a.switchName, b.switchName), cmp.Compare(a.lbID, b.lbID), cmp.Compare(a.match, b.match))
	})
	return marks, allows
}

// ownedReplyMarks returns the reply marks of this VPC on the switch, by key.
func ownedReplyMarks(ls *nbdb.LogicalSwitch, qos map[string]*nbdb.QoS, vpcID string) map[replyKey][]string {
	out := make(map[replyKey][]string)
	for _, u := range ls.QOSRules {
		q := qos[u]
		if q == nil || q.ExternalIDs[ExternalIDNLBID] == "" || q.ExternalIDs[ExternalIDRole] != NLBReplyMarkRole || q.ExternalIDs[ExternalIDVPCID] != vpcID {
			continue
		}
		k := replyKey{lbID: q.ExternalIDs[ExternalIDNLBID], match: q.Match, direction: q.Direction, priority: q.Priority, mark: -1}
		if v, ok := q.Action[string(nbdb.QoSActionMark)]; ok && len(q.Action) == 1 && len(q.Bandwidth) == 0 {
			k.mark = v
		}
		out[k] = append(out[k], q.UUID)
	}
	return out
}

// ownedReplyAllows returns the reply allow policies of this VPC on its router,
// by key.
func ownedReplyAllows(st replyState, vpcID string) map[allowKey][]string {
	out := make(map[allowKey][]string)
	if st.router == nil {
		return out
	}
	for _, u := range st.router.Policies {
		p := st.policies[u]
		if p == nil || p.ExternalIDs[ExternalIDRole] != NLBReplyAllowRole || p.ExternalIDs[ExternalIDVPCID] != vpcID {
			continue
		}
		k := allowKey{subnetID: p.ExternalIDs[ExternalIDSubnetID], match: p.Match, action: p.Action, priority: p.Priority}
		if len(p.Nexthops) > 0 || p.Nexthop != nil {
			k.action = ""
		}
		out[k] = append(out[k], p.UUID)
	}
	return out
}

func wantAllowKey(subnetID, match string) allowKey {
	return allowKey{subnetID: subnetID, match: match, action: replyAllowAction, priority: NLBReplyAllowPriority}
}

// nlbReplyOps returns the operations that make the owned reply marks of each
// subnet switch of the VPC and the owned reply allows of its router equal to
// the wanted ones: the ones that add rows, and the ones that remove rows that
// are no longer wanted. A detached row is deleted by the database.
func (c *LiveClient) nlbReplyOps(vpcID string, switches []nbdb.LogicalSwitch, st replyState, marks []replyMark, allows map[string]string) (add, remove []ovsdb.Operation, changed int, err error) {
	for i := range switches {
		ls := &switches[i]
		if !isVPCSubnetSwitch(ls, vpcID) {
			continue
		}
		wantKeys := make(map[replyKey]bool)
		have := ownedReplyMarks(ls, st.qos, vpcID)
		var attach, detach []string
		for _, m := range marks {
			if m.switchName != ls.Name {
				continue
			}
			k := markKey(m)
			wantKeys[k] = true
			if len(have[k]) > 0 {
				continue
			}
			q := &nbdb.QoS{
				UUID:        namedUUID("nlbqos_", ls.Name+"_"+strconv.Itoa(len(attach))+"_"+m.lbID),
				Direction:   k.direction,
				Priority:    k.priority,
				Match:       m.match,
				Action:      map[string]int{string(nbdb.QoSActionMark): NLBReplyMark},
				ExternalIDs: map[string]string{ExternalIDNLBID: m.lbID, ExternalIDVPCID: vpcID, ExternalIDRole: NLBReplyMarkRole},
			}
			ops, err := c.client.Create(q)
			if err != nil {
				return nil, nil, 0, fmt.Errorf("create reply mark ops: %w", err)
			}
			add = append(add, ops...)
			attach = append(attach, q.UUID)
		}
		for _, k := range slices.SortedFunc(maps.Keys(have), func(a, b replyKey) int { return cmp.Compare(a.lbID+a.match, b.lbID+b.match) }) {
			uuids := have[k]
			if wantKeys[k] {
				uuids = uuids[1:]
			}
			detach = append(detach, uuids...)
		}
		if len(attach) > 0 {
			ops, err := c.client.Where(ls).Mutate(ls, model.Mutation{Field: &ls.QOSRules, Mutator: ovsdb.MutateOperationInsert, Value: attach})
			if err != nil {
				return nil, nil, 0, fmt.Errorf("attach reply marks to switch %s ops: %w", ls.Name, err)
			}
			add = append(add, ops...)
		}
		if len(detach) > 0 {
			ops, err := c.client.Where(ls).Mutate(ls, model.Mutation{Field: &ls.QOSRules, Mutator: ovsdb.MutateOperationDelete, Value: detach})
			if err != nil {
				return nil, nil, 0, fmt.Errorf("detach reply marks from switch %s ops: %w", ls.Name, err)
			}
			remove = append(remove, ops...)
		}
		changed += len(attach) + len(detach)
	}

	if st.router == nil {
		if len(allows) > 0 {
			return nil, nil, 0, fmt.Errorf("reply allow: router %s does not exist", vpcRouterName(vpcID))
		}
		return add, remove, changed, nil
	}
	lr := st.router
	have := ownedReplyAllows(st, vpcID)
	var attach, detach []string
	for _, subnetID := range slices.Sorted(maps.Keys(allows)) {
		k := wantAllowKey(subnetID, allows[subnetID])
		if len(have[k]) > 0 {
			continue
		}
		p := &nbdb.LogicalRouterPolicy{
			UUID:        namedUUID("nlbreply_", subnetID),
			Priority:    k.priority,
			Match:       k.match,
			Action:      k.action,
			ExternalIDs: map[string]string{ExternalIDVPCID: vpcID, ExternalIDSubnetID: subnetID, ExternalIDRole: NLBReplyAllowRole},
		}
		ops, err := c.client.Create(p)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("create reply allow ops: %w", err)
		}
		add = append(add, ops...)
		attach = append(attach, p.UUID)
	}
	for _, k := range slices.SortedFunc(maps.Keys(have), func(a, b allowKey) int { return cmp.Compare(a.subnetID+a.match, b.subnetID+b.match) }) {
		uuids := have[k]
		if m, ok := allows[k.subnetID]; ok && k == wantAllowKey(k.subnetID, m) {
			uuids = uuids[1:]
		}
		detach = append(detach, uuids...)
	}
	if len(attach) > 0 {
		ops, err := c.client.Where(lr).Mutate(lr, model.Mutation{Field: &lr.Policies, Mutator: ovsdb.MutateOperationInsert, Value: attach})
		if err != nil {
			return nil, nil, 0, fmt.Errorf("attach reply allows to router %s ops: %w", lr.Name, err)
		}
		add = append(add, ops...)
	}
	if len(detach) > 0 {
		ops, err := c.client.Where(lr).Mutate(lr, model.Mutation{Field: &lr.Policies, Mutator: ovsdb.MutateOperationDelete, Value: detach})
		if err != nil {
			return nil, nil, 0, fmt.Errorf("detach reply allows from router %s ops: %w", lr.Name, err)
		}
		remove = append(remove, ops...)
	}
	changed += len(attach) + len(detach)
	return add, remove, changed, nil
}

// replyApplied reports whether each switch of the VPC holds exactly the wanted
// reply marks of the load balancer, and the router holds one reply allow for
// each subnet that they are in.
func replyApplied(lbID, vpcID string, switches []nbdb.LogicalSwitch, st replyState, marks []replyMark, allows map[string]string) bool {
	subnets := make(map[string]bool)
	for subnetID, name := range st.switchOf {
		for _, m := range marks {
			if m.lbID == lbID && m.switchName == name {
				subnets[subnetID] = true
			}
		}
	}
	for i := range switches {
		ls := &switches[i]
		if !isVPCSubnetSwitch(ls, vpcID) {
			continue
		}
		wantKeys := make(map[replyKey]bool)
		for _, m := range marks {
			if m.lbID == lbID && m.switchName == ls.Name {
				wantKeys[markKey(m)] = true
			}
		}
		have := 0
		for k, u := range ownedReplyMarks(ls, st.qos, vpcID) {
			if k.lbID != lbID {
				continue
			}
			if !wantKeys[k] || len(u) != 1 {
				return false
			}
			have++
		}
		if have != len(wantKeys) {
			return false
		}
	}
	held := ownedReplyAllows(st, vpcID)
	for subnetID := range subnets {
		if len(held[wantAllowKey(subnetID, allows[subnetID])]) != 1 {
			return false
		}
	}
	return true
}

// replyMarksAbsent reports whether no switch holds a reply mark of the load
// balancer.
func replyMarksAbsent(lbID string, switches []nbdb.LogicalSwitch, qos map[string]*nbdb.QoS) bool {
	for i := range switches {
		for _, u := range switches[i].QOSRules {
			if q := qos[u]; q != nil && q.ExternalIDs[ExternalIDRole] == NLBReplyMarkRole && q.ExternalIDs[ExternalIDNLBID] == lbID {
				return false
			}
		}
	}
	return true
}
