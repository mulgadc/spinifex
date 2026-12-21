package ovn

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

const (
	// NLBVIPFilterPriority is the priority of the drop ACL in front of a VIP.
	// It is above tenant allows, so a tenant rule cannot override it, and below
	// the platform egress block.
	NLBVIPFilterPriority = 1040

	// NLBVIPFilterRole is the spinifex:role of a VIP filter ACL.
	NLBVIPFilterRole = "nlb-vip-filter"

	anyAddress = "0.0.0.0/0"
)

// NLBSetNames maps the source of an inbound rule to the names of the sets that
// OVN holds for it. Policy owns the naming, so the caller supplies it. A
// source that has no name function is never admitted.
type NLBSetNames struct {
	// SecurityGroup returns the Northbound port group of a security group and
	// the address set that OVN derives from it.
	SecurityGroup func(sgID string) (portGroup, addressSet string)
	// PrefixList returns the Northbound address set of a prefix list.
	PrefixList func(id string) (addressSet string, err error)
}

// SetNLBSetNames sets how rule sources become set names. Call it before the
// first ApplyNLBIntents.
func (c *LiveClient) SetNLBSetNames(n NLBSetNames) { c.nlbNames = n }

// setNameRegex is the form a set name needs before it enters a match.
var setNameRegex = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// nlbFilter is one drop ACL: the traffic to one VIP and port that no inbound
// rule admits.
type nlbFilter struct {
	lbID  string
	match string
	// public marks a filter of a public VIP. The shared external switch
	// holds it too.
	public bool
}

// nlbACLKey identifies an owned ACL by what it does.
type nlbACLKey struct {
	lbID, match, direction, action string
	priority                       int
}

func filterKey(f nlbFilter) nlbACLKey {
	return nlbACLKey{lbID: f.lbID, match: f.match, direction: nbdb.ACLDirectionFromLport, action: nbdb.ACLActionDrop, priority: NLBVIPFilterPriority}
}

// ruleCovers reports whether the rule admits the listener protocol and port.
func ruleCovers(r networkv1.NLBRule, proto string, port int) bool {
	if r.Protocol == "-1" {
		return true
	}
	if r.Protocol != proto {
		return false
	}
	if r.FromPort < 0 || (r.FromPort == 0 && r.ToPort == 0) {
		return true
	}
	return r.FromPort <= port && port <= r.ToPort
}

// ruleIsOpen reports whether the rule admits every address.
func ruleIsOpen(r networkv1.NLBRule) bool {
	if r.CIDR == anyAddress {
		return true
	}
	return r.CIDR == "" && r.SourceSecurityGroupID == "" && r.PrefixListID == ""
}

// sourceTerms returns the match terms of the rules that admit the listener. A
// source whose set does not exist gives no term, so it admits nobody.
func (n NLBSetNames) sourceTerms(lbID string, rules []networkv1.NLBRule, pgs, sets map[string]bool) []string {
	terms := make(map[string]bool)
	for _, r := range rules {
		if r.CIDR != "" {
			if p, err := netip.ParsePrefix(r.CIDR); err != nil || !p.Addr().Is4() {
				slog.Debug("NLB filter: source CIDR left out", "lbId", lbID, "cidr", r.CIDR)
			} else {
				terms["ip4.src == "+p.String()] = true
			}
		}
		if r.SourceSecurityGroupID != "" {
			var pg, set string
			if n.SecurityGroup != nil {
				pg, set = n.SecurityGroup(r.SourceSecurityGroupID)
			}
			if pgs[pg] && setNameRegex.MatchString(set) {
				terms["ip4.src == $"+set] = true
			} else {
				slog.Debug("NLB filter: source group has no port group, left out", "lbId", lbID, "group", r.SourceSecurityGroupID)
			}
		}
		if r.PrefixListID != "" {
			var set string
			var err error
			if n.PrefixList != nil {
				set, err = n.PrefixList(r.PrefixListID)
			}
			if n.PrefixList != nil && err == nil && sets[set] && setNameRegex.MatchString(set) {
				terms["ip4.src == $"+set] = true
			} else {
				slog.Debug("NLB filter: prefix list has no address set, left out", "lbId", lbID, "prefixList", r.PrefixListID)
			}
		}
	}
	return slices.Sorted(maps.Keys(terms))
}

// buildNLBFilters computes the drop ACLs the intents ask for. Each mapped VIP,
// private or public, gets a drop for the ports no listener takes. A VIP and
// port with no backend gets a drop for every source, so a client times out.
// For a served VIP and port, a load balancer with no security group gets none, a
// rule that opens the port to every address gives none, and otherwise one drop
// covers all sources that no admitting rule names.
func buildNLBFilters(vpcID string, intents []networkv1.NLBIntent, names NLBSetNames, pgs, sets map[string]bool) []nlbFilter {
	var out []nlbFilter
	for _, in := range intents {
		if in.VpcID != vpcID {
			continue
		}
		seen := make(map[string]bool)
		for _, m := range in.Mappings {
			if m.PrivateVIP == "" {
				continue
			}
			vips := []string{m.PrivateVIP}
			if m.PublicVIP != "" {
				vips = append(vips, m.PublicVIP)
			}
			for i, vip := range vips {
				for _, match := range vipFilterMatches(in, m, vip, names, pgs, sets) {
					if !seen[match] {
						seen[match] = true
						out = append(out, nlbFilter{lbID: in.LoadBalancerID, match: match, public: i > 0})
					}
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b nlbFilter) int {
		return strings.Compare(a.lbID+"\x00"+a.match, b.lbID+"\x00"+b.match)
	})
	return out
}

// vipFilterMatches returns the matches of the drops of one VIP of the mapping.
func vipFilterMatches(in networkv1.NLBIntent, m networkv1.NLBMapping, vip string, names NLBSetNames, pgs, sets map[string]bool) []string {
	out := []string{unlistenedMatch(vip, m.Listeners)}
	for _, l := range m.Listeners {
		if l.Protocol != "tcp" && l.Protocol != "udp" {
			continue
		}
		target := "ip4.dst == " + vip + " && " + l.Protocol + ".dst == " + strconv.Itoa(l.Port)
		if len(l.Backends) == 0 {
			out = append(out, target)
			continue
		}
		if len(in.SecurityGroupIDs) == 0 {
			continue
		}
		var admitting []networkv1.NLBRule
		open := false
		for _, r := range in.InboundRules {
			if !ruleCovers(r, l.Protocol, l.Port) {
				continue
			}
			if ruleIsOpen(r) {
				open = true
				break
			}
			admitting = append(admitting, r)
		}
		if open {
			continue
		}
		match := target
		if terms := names.sourceTerms(in.LoadBalancerID, admitting, pgs, sets); len(terms) > 0 {
			match += " && !(" + strings.Join(terms, " || ") + ")"
		}
		out = append(out, match)
	}
	return out
}

// unlistenedMatch matches the traffic to the VIP that no listener takes, so a
// probe of another port or protocol is dropped.
func unlistenedMatch(vip string, listeners []networkv1.NLBListener) string {
	match := "ip4.dst == " + vip
	var ports []string
	for _, l := range listeners {
		if l.Protocol == "tcp" || l.Protocol == "udp" {
			ports = append(ports, l.Protocol+".dst == "+strconv.Itoa(l.Port))
		}
	}
	if len(ports) == 0 {
		return match
	}
	slices.Sort(ports)
	return match + " && !(" + strings.Join(slices.Compact(ports), " || ") + ")"
}

// nlbFilterInputs lists the names of the port groups and address sets that a
// match may refer to.
func (c *LiveClient) nlbFilterInputs(ctx context.Context) (pgs, sets map[string]bool, err error) {
	var groups []nbdb.PortGroup
	if err := c.client.List(ctx, &groups); err != nil {
		return nil, nil, fmt.Errorf("list port groups: %w", err)
	}
	var addr []nbdb.AddressSet
	if err := c.client.List(ctx, &addr); err != nil {
		return nil, nil, fmt.Errorf("list address sets: %w", err)
	}
	pgs, sets = make(map[string]bool, len(groups)), make(map[string]bool, len(addr))
	for i := range groups {
		pgs[groups[i].Name] = true
	}
	for i := range addr {
		sets[addr[i].Name] = true
	}
	return pgs, sets, nil
}

// ownedFilterACLs returns the VIP filter ACLs of this VPC on the switch, by key.
func ownedFilterACLs(ls *nbdb.LogicalSwitch, byUUID map[string]*nbdb.ACL, vpcID string) map[nlbACLKey][]string {
	out := make(map[nlbACLKey][]string)
	for _, u := range ls.ACLs {
		a := byUUID[u]
		if a == nil || a.ExternalIDs[ExternalIDNLBID] == "" || a.ExternalIDs[ExternalIDRole] != NLBVIPFilterRole || a.ExternalIDs[ExternalIDVPCID] != vpcID {
			continue
		}
		k := nlbACLKey{lbID: a.ExternalIDs[ExternalIDNLBID], match: a.Match, direction: a.Direction, action: a.Action, priority: a.Priority}
		out[k] = append(out[k], a.UUID)
	}
	return out
}

func (c *LiveClient) listACLs(ctx context.Context) (map[string]*nbdb.ACL, error) {
	var acls []nbdb.ACL
	if err := c.client.List(ctx, &acls); err != nil {
		return nil, fmt.Errorf("list ACLs: %w", err)
	}
	out := make(map[string]*nbdb.ACL, len(acls))
	for i := range acls {
		out[acls[i].UUID] = &acls[i]
	}
	return out, nil
}

// switchFilters returns the filters that the switch holds: all of them on a
// subnet switch of the VPC, and the public ones on the shared external switch.
// It is false for any other switch.
func switchFilters(ls *nbdb.LogicalSwitch, vpcID string, want []nlbFilter) ([]nlbFilter, bool) {
	switch {
	case isVPCSubnetSwitch(ls, vpcID):
		return want, true
	case ls.Name == externalSwitchShared:
		return slices.DeleteFunc(slices.Clone(want), func(f nlbFilter) bool { return !f.public }), true
	}
	return nil, false
}

// nlbFilterOps returns the operations that make the owned VIP filters of every
// switch that holds filters of the VPC equal to want: the ones that add and
// attach filters, and the ones that detach filters that are no longer wanted.
// A detached ACL row is deleted by the database.
func (c *LiveClient) nlbFilterOps(ctx context.Context, vpcID string, switches []nbdb.LogicalSwitch, allWant []nlbFilter) (add, remove []ovsdb.Operation, changed int, err error) {
	byUUID, err := c.listACLs(ctx)
	if err != nil {
		return nil, nil, 0, err
	}
	for i := range switches {
		ls := &switches[i]
		want, ok := switchFilters(ls, vpcID, allWant)
		if !ok {
			continue
		}
		wantKeys := make(map[nlbACLKey]bool, len(want))
		for _, f := range want {
			wantKeys[filterKey(f)] = true
		}
		have := ownedFilterACLs(ls, byUUID, vpcID)
		var attach, detach []string
		for _, f := range want {
			k := filterKey(f)
			if len(have[k]) > 0 {
				continue
			}
			acl := &nbdb.ACL{
				UUID:      namedUUID("nlbacl_", ls.Name+"_"+strconv.Itoa(len(attach))+"_"+f.lbID),
				Direction: k.direction, Priority: k.priority, Match: f.match, Action: k.action,
				ExternalIDs: map[string]string{ExternalIDNLBID: f.lbID, ExternalIDVPCID: vpcID, ExternalIDRole: NLBVIPFilterRole},
			}
			ops, err := c.client.Create(acl)
			if err != nil {
				return nil, nil, 0, fmt.Errorf("create VIP filter ops: %w", err)
			}
			add = append(add, ops...)
			attach = append(attach, acl.UUID)
		}
		for _, k := range slices.SortedFunc(maps.Keys(have), func(a, b nlbACLKey) int { return strings.Compare(a.lbID+a.match, b.lbID+b.match) }) {
			uuids := have[k]
			if _, wanted := wantKeys[k]; wanted {
				uuids = uuids[1:]
			}
			detach = append(detach, uuids...)
		}
		if len(attach) > 0 {
			ops, err := c.client.Where(ls).Mutate(ls, model.Mutation{Field: &ls.ACLs, Mutator: ovsdb.MutateOperationInsert, Value: attach})
			if err != nil {
				return nil, nil, 0, fmt.Errorf("attach VIP filters to switch %s ops: %w", ls.Name, err)
			}
			add = append(add, ops...)
		}
		if len(detach) > 0 {
			ops, err := c.client.Where(ls).Mutate(ls, model.Mutation{Field: &ls.ACLs, Mutator: ovsdb.MutateOperationDelete, Value: detach})
			if err != nil {
				return nil, nil, 0, fmt.Errorf("detach VIP filters from switch %s ops: %w", ls.Name, err)
			}
			remove = append(remove, ops...)
		}
		changed += len(attach) + len(detach)
	}
	return add, remove, changed, nil
}

// filtersApplied reports whether every switch that holds filters of the VPC
// holds exactly the wanted filters of the load balancer and no other filter of
// it.
func filtersApplied(lbID, vpcID string, switches []nbdb.LogicalSwitch, byUUID map[string]*nbdb.ACL, allWant []nlbFilter) bool {
	for i := range switches {
		want, ok := switchFilters(&switches[i], vpcID, allWant)
		if !ok {
			continue
		}
		wantKeys := make(map[nlbACLKey]bool)
		for _, f := range want {
			if f.lbID == lbID {
				wantKeys[filterKey(f)] = true
			}
		}
		have := make(map[nlbACLKey]int)
		for k, u := range ownedFilterACLs(&switches[i], byUUID, vpcID) {
			if k.lbID == lbID {
				have[k] = len(u)
			}
		}
		if len(have) != len(wantKeys) {
			return false
		}
		for k := range wantKeys {
			if have[k] != 1 {
				return false
			}
		}
	}
	return true
}
