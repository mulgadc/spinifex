package ovn

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

const (
	// NLBProbeRole is the spinifex:role of a probe port.
	NLBProbeRole = "nlb-probe"

	// requestedChassisKey binds a port to one chassis.
	requestedChassisKey = "requested-chassis"
)

// NLBProbePortName is the logical switch port of the probe of one NLB in one
// subnet.
func NLBProbePortName(lbID, subnetID string) string {
	return "nlb-" + lbID + "-probe-" + subnetID
}

// NLBProbeMAC is the MAC of the probe port of one NLB in one subnet. It is a
// locally administered unicast address derived from the two IDs.
func NLBProbeMAC(lbID, subnetID string) string {
	sum := sha256.Sum256([]byte(lbID + "/" + subnetID))
	return net.HardwareAddr{0x0a, sum[0], sum[1], sum[2], sum[3], sum[4]}.String()
}

// SetNLBProbeChassis sets the chassis that the probe ports bind to: the chassis
// of the node that applies the intents. Call it before the first ApplyNLBIntents.
func (c *LiveClient) SetNLBProbeChassis(name string) { c.nlbProbeChassis = name }

// nlbProbePort is one probe port as the intents want it.
type nlbProbePort struct {
	name      string
	lbID      string
	switchID  string
	addresses []string
	options   map[string]string
	extIDs    map[string]string
	// groups are the port groups of the NLB security groups. complete is false
	// when one of them does not exist yet; the port then waits.
	groups   []string
	complete bool
}

// buildProbePorts returns the probe ports of the intents of one VPC, by name. A
// probe source in a subnet with no switch of the VPC gets no port.
func buildProbePorts(vpcID string, intents []networkv1.NLBIntent, switches []nbdb.LogicalSwitch, names NLBSetNames, pgs map[string]bool, chassis string) map[string]*nlbProbePort {
	switchOf := make(map[string]string)
	for i := range switches {
		if isVPCSubnetSwitch(&switches[i], vpcID) {
			switchOf[switches[i].ExternalIDs[ExternalIDSubnetID]] = switches[i].UUID
		}
	}
	out := make(map[string]*nlbProbePort)
	for _, in := range intents {
		if in.Deleting || in.VpcID != vpcID {
			continue
		}
		var groups []string
		complete := true
		for _, sg := range in.SecurityGroupIDs {
			pg := ""
			if names.SecurityGroup != nil {
				pg, _ = names.SecurityGroup(sg)
			}
			if pg == "" || !pgs[pg] {
				complete = false
				continue
			}
			groups = append(groups, pg)
		}
		slices.Sort(groups)
		for _, src := range in.ProbeSources {
			ls, ok := switchOf[src.SubnetID]
			if !ok {
				continue
			}
			addr := NLBProbeMAC(in.LoadBalancerID, src.SubnetID) + " " + src.IP
			opts := map[string]string{}
			if chassis != "" {
				opts[requestedChassisKey] = chassis
			}
			name := NLBProbePortName(in.LoadBalancerID, src.SubnetID)
			out[name] = &nlbProbePort{
				name: name, lbID: in.LoadBalancerID, switchID: ls,
				addresses: []string{addr}, options: opts,
				extIDs: map[string]string{
					ExternalIDNLBID: in.LoadBalancerID, ExternalIDVPCID: vpcID,
					ExternalIDSubnetID: src.SubnetID, ExternalIDRole: NLBProbeRole,
				},
				groups: groups, complete: complete,
			}
		}
	}
	return out
}

// probeState is what the cache holds for the probe ports.
type probeState struct {
	ports    []nbdb.LogicalSwitchPort
	groups   []nbdb.PortGroup
	switchOf map[string]string // port UUID to switch UUID
}

func (c *LiveClient) readProbeState(ctx context.Context, switches []nbdb.LogicalSwitch) (probeState, error) {
	var s probeState
	if err := c.client.WhereCache(func(p *nbdb.LogicalSwitchPort) bool {
		return p.ExternalIDs[ExternalIDRole] == NLBProbeRole || strings.HasPrefix(p.Name, "nlb-")
	}).List(ctx, &s.ports); err != nil {
		return s, fmt.Errorf("list probe ports: %w", err)
	}
	if err := c.client.List(ctx, &s.groups); err != nil {
		return s, fmt.Errorf("list port groups: %w", err)
	}
	s.switchOf = make(map[string]string)
	for i := range switches {
		for _, p := range switches[i].Ports {
			s.switchOf[p] = switches[i].UUID
		}
	}
	return s, nil
}

// groupsOf returns the names of the port groups that hold the port.
func (s probeState) groupsOf(portUUID string) []string {
	var out []string
	for i := range s.groups {
		if slices.Contains(s.groups[i].Ports, portUUID) {
			out = append(out, s.groups[i].Name)
		}
	}
	slices.Sort(out)
	return out
}

func (s probeState) group(name string) *nbdb.PortGroup {
	for i := range s.groups {
		if s.groups[i].Name == name {
			return &s.groups[i]
		}
	}
	return nil
}

// ownedProbe reports whether the port is a probe port of this VPC.
func ownedProbe(p *nbdb.LogicalSwitchPort, vpcID string) bool {
	return p.ExternalIDs[ExternalIDRole] == NLBProbeRole && p.ExternalIDs[ExternalIDNLBID] != "" && p.ExternalIDs[ExternalIDVPCID] == vpcID
}

// probeMatches reports whether the cached port is as the intents want it.
func probeMatches(s probeState, cur *nbdb.LogicalSwitchPort, w *nlbProbePort) bool {
	return w.complete && s.switchOf[cur.UUID] == w.switchID &&
		slices.Equal(cur.Addresses, w.addresses) && slices.Equal(cur.PortSecurity, w.addresses) &&
		maps.Equal(cur.Options, w.options) && maps.Equal(cur.ExternalIDs, w.extIDs) &&
		slices.Equal(s.groupsOf(cur.UUID), w.groups)
}

// nlbProbeOps returns the operations that make the probe ports of one VPC
// match want. A port whose groups are not all present is not written.
func (c *LiveClient) nlbProbeOps(vpcID string, s probeState, want map[string]*nlbProbePort) (add, remove []ovsdb.Operation, changed int, err error) {
	byName := make(map[string]*nbdb.LogicalSwitchPort, len(s.ports))
	for i := range s.ports {
		byName[s.ports[i].Name] = &s.ports[i]
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		w := want[name]
		cur := byName[name]
		if cur != nil && !ownedProbe(cur, vpcID) {
			return nil, nil, 0, fmt.Errorf("logical switch port %s exists and is not a probe port of VPC %s", name, vpcID)
		}
		if !w.complete || (cur != nil && probeMatches(s, cur, w)) {
			continue
		}
		changed++
		if cur == nil {
			lsp := nbdb.LogicalSwitchPort{
				UUID: namedUUID("nlbp_", name), Name: name,
				Addresses: w.addresses, PortSecurity: w.addresses, Options: w.options, ExternalIDs: w.extIDs,
			}
			op, err := c.client.Create(&lsp)
			if err != nil {
				return nil, nil, 0, fmt.Errorf("create probe port %s ops: %w", name, err)
			}
			add = append(add, op...)
			if add, err = c.portRefOps(add, &nbdb.LogicalSwitch{UUID: w.switchID}, lsp.UUID, ovsdb.MutateOperationInsert); err != nil {
				return nil, nil, 0, err
			}
			for _, g := range w.groups {
				if add, err = c.groupRefOps(add, s.group(g), lsp.UUID, ovsdb.MutateOperationInsert); err != nil {
					return nil, nil, 0, err
				}
			}
			continue
		}
		upd := nbdb.LogicalSwitchPort{UUID: cur.UUID, Addresses: w.addresses, PortSecurity: w.addresses, Options: w.options, ExternalIDs: w.extIDs}
		op, err := c.client.Where(&upd).Update(&upd, &upd.Addresses, &upd.PortSecurity, &upd.Options, &upd.ExternalIDs)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("update probe port %s ops: %w", name, err)
		}
		add = append(add, op...)
		have := s.groupsOf(cur.UUID)
		for _, g := range w.groups {
			if !slices.Contains(have, g) {
				if add, err = c.groupRefOps(add, s.group(g), cur.UUID, ovsdb.MutateOperationInsert); err != nil {
					return nil, nil, 0, err
				}
			}
		}
		for _, g := range have {
			if !slices.Contains(w.groups, g) {
				if add, err = c.groupRefOps(add, s.group(g), cur.UUID, ovsdb.MutateOperationDelete); err != nil {
					return nil, nil, 0, err
				}
			}
		}
	}
	for i := range s.ports {
		cur := &s.ports[i]
		if !ownedProbe(cur, vpcID) || want[cur.Name] != nil {
			continue
		}
		changed++
		if ls := s.switchOf[cur.UUID]; ls != "" {
			if remove, err = c.portRefOps(remove, &nbdb.LogicalSwitch{UUID: ls}, cur.UUID, ovsdb.MutateOperationDelete); err != nil {
				return nil, nil, 0, err
			}
		}
		for _, g := range s.groupsOf(cur.UUID) {
			if remove, err = c.groupRefOps(remove, s.group(g), cur.UUID, ovsdb.MutateOperationDelete); err != nil {
				return nil, nil, 0, err
			}
		}
		op, err := c.client.Where(cur).Delete()
		if err != nil {
			return nil, nil, 0, fmt.Errorf("delete probe port %s ops: %w", cur.Name, err)
		}
		remove = append(remove, op...)
	}
	return add, remove, changed, nil
}

func (c *LiveClient) portRefOps(ops []ovsdb.Operation, ls *nbdb.LogicalSwitch, portUUID string, m ovsdb.Mutator) ([]ovsdb.Operation, error) {
	op, err := c.client.Where(ls).Mutate(ls, model.Mutation{Field: &ls.Ports, Mutator: m, Value: []string{portUUID}})
	if err != nil {
		return nil, fmt.Errorf("mutate switch ports ops: %w", err)
	}
	return append(ops, op...), nil
}

func (c *LiveClient) groupRefOps(ops []ovsdb.Operation, pg *nbdb.PortGroup, portUUID string, m ovsdb.Mutator) ([]ovsdb.Operation, error) {
	if pg == nil {
		return nil, fmt.Errorf("port group of a probe port is gone")
	}
	g := &nbdb.PortGroup{UUID: pg.UUID}
	op, err := c.client.Where(g).Mutate(g, model.Mutation{Field: &g.Ports, Mutator: m, Value: []string{portUUID}})
	if err != nil {
		return nil, fmt.Errorf("mutate port group %s ops: %w", pg.Name, err)
	}
	return append(ops, op...), nil
}

// probesApplied reports whether the probe ports of the NLB are all as want
// holds them, with no other probe port of that NLB left.
func probesApplied(lbID, vpcID string, s probeState, want map[string]*nlbProbePort) bool {
	expected := 0
	for name, w := range want {
		if w.lbID != lbID {
			continue
		}
		expected++
		i := slices.IndexFunc(s.ports, func(p nbdb.LogicalSwitchPort) bool { return p.Name == name })
		if i < 0 || !ownedProbe(&s.ports[i], vpcID) || !probeMatches(s, &s.ports[i], w) {
			return false
		}
	}
	owned := 0
	for i := range s.ports {
		if ownedProbe(&s.ports[i], vpcID) && s.ports[i].ExternalIDs[ExternalIDNLBID] == lbID {
			owned++
		}
	}
	return owned == expected
}

// probesAbsent reports whether no probe port of the NLB remains.
func probesAbsent(lbID string, s probeState) bool {
	return !slices.ContainsFunc(s.ports, func(p nbdb.LogicalSwitchPort) bool {
		return p.ExternalIDs[ExternalIDRole] == NLBProbeRole && p.ExternalIDs[ExternalIDNLBID] == lbID
	})
}

// NLBProbePort is a probe port that the Northbound binds to this writer's chassis.
type NLBProbePort struct {
	Name           string
	LoadBalancerID string
	SubnetID       string
	MAC            string
	Addr           netip.Prefix // the probe address with the subnet prefix length
	Gateway        netip.Addr
}

// NLBProbePorts returns the probe ports of the VPC that are bound to the
// chassis set by SetNLBProbeChassis, with the gateway of their subnet. A port
// whose subnet has no single router port is left out.
func (c *LiveClient) NLBProbePorts(ctx context.Context, vpcID string) ([]NLBProbePort, error) {
	if c.nlbProbeChassis == "" {
		return nil, nil
	}
	var switches []nbdb.LogicalSwitch
	if err := c.client.List(ctx, &switches); err != nil {
		return nil, fmt.Errorf("list logical switches: %w", err)
	}
	s, err := c.readProbeState(ctx, switches)
	if err != nil {
		return nil, err
	}
	routerPorts, err := c.subnetRouterPorts(ctx, vpcID, switches)
	if err != nil {
		return nil, err
	}
	var lrps []nbdb.LogicalRouterPort
	if err := c.client.List(ctx, &lrps); err != nil {
		return nil, fmt.Errorf("list logical router ports: %w", err)
	}
	var out []NLBProbePort
	for i := range s.ports {
		p := &s.ports[i]
		if !ownedProbe(p, vpcID) || p.Options[requestedChassisKey] != c.nlbProbeChassis || len(p.Addresses) != 1 {
			continue
		}
		subnet := p.ExternalIDs[ExternalIDSubnetID]
		gw, ok := subnetGateway(routerPorts[subnet], lrps)
		mac, ip, found := strings.Cut(p.Addresses[0], " ")
		addr, err := netip.ParseAddr(ip)
		if !ok || !found || err != nil {
			slog.WarnContext(ctx, "NLB probe port skipped: no subnet gateway or address", "port", p.Name, "subnet", subnet)
			continue
		}
		out = append(out, NLBProbePort{
			Name: p.Name, LoadBalancerID: p.ExternalIDs[ExternalIDNLBID], SubnetID: subnet, MAC: mac,
			Addr: netip.PrefixFrom(addr, gw.Bits()), Gateway: gw.Addr(),
		})
	}
	slices.SortFunc(out, func(a, b NLBProbePort) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// subnetGateway returns the IPv4 network of the router port that the subnet
// router port peers with.
func subnetGateway(lsp *nbdb.LogicalSwitchPort, lrps []nbdb.LogicalRouterPort) (netip.Prefix, bool) {
	if lsp == nil {
		return netip.Prefix{}, false
	}
	name := lsp.Options["router-port"]
	for i := range lrps {
		if lrps[i].Name != name {
			continue
		}
		for _, n := range lrps[i].Networks {
			if pfx, err := netip.ParsePrefix(n); err == nil && pfx.Addr().Is4() {
				return pfx, true
			}
		}
	}
	return netip.Prefix{}, false
}
