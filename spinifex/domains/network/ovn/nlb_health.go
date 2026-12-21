package ovn

import (
	"context"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	networkv1 "github.com/mulgadc/spinifex/contracts/network/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// NLBMonitorRowName is the name of the row that holds the native health checks
// of the listeners of one protocol. The row serves nothing and joins no group.
func NLBMonitorRowName(lbID, protocol string) string {
	return "nlb-" + lbID + "-" + protocol + "-mon"
}

// nlbPortIndex maps a subnet and an address to the logical switch ports of that
// subnet switch that hold the address. It is read from the client cache.
type nlbPortIndex map[string][]string

func nlbPortKey(subnetID, ip string) string { return subnetID + "/" + ip }

// lookup returns the one port that holds ip in the subnet. An address held by
// no port or by more than one port has no answer.
func (p nlbPortIndex) lookup(subnetID, ip string) (string, bool) {
	ports := p[nlbPortKey(subnetID, ip)]
	if len(ports) != 1 {
		return "", false
	}
	return ports[0], true
}

// nlbPortIndex reads the addresses of the switch ports of each subnet switch of
// the VPC. A router port holds no target.
func (c *LiveClient) nlbPortIndex(ctx context.Context, vpcID string, switches []nbdb.LogicalSwitch) (nlbPortIndex, error) {
	var ports []nbdb.LogicalSwitchPort
	if err := c.client.List(ctx, &ports); err != nil {
		return nil, fmt.Errorf("list logical switch ports: %w", err)
	}
	byUUID := make(map[string]*nbdb.LogicalSwitchPort, len(ports))
	for i := range ports {
		byUUID[ports[i].UUID] = &ports[i]
	}
	out := make(nlbPortIndex)
	for i := range switches {
		ls := &switches[i]
		if !isVPCSubnetSwitch(ls, vpcID) {
			continue
		}
		subnetID := ls.ExternalIDs[ExternalIDSubnetID]
		for _, u := range ls.Ports {
			p := byUUID[u]
			if p == nil || p.Type == "router" {
				continue
			}
			for _, addr := range p.Addresses {
				for f := range strings.FieldsSeq(addr) {
					ip, err := netip.ParseAddr(f)
					if err != nil || !ip.Is4() {
						continue
					}
					key := nlbPortKey(subnetID, ip.String())
					if !slices.Contains(out[key], p.Name) {
						out[key] = append(out[key], p.Name)
					}
				}
			}
		}
	}
	return out, nil
}

// listHealthChecks returns the health check rows of the cache by UUID.
func (c *LiveClient) listHealthChecks(ctx context.Context) (map[string]*nbdb.LoadBalancerHealthCheck, error) {
	var hcs []nbdb.LoadBalancerHealthCheck
	if err := c.client.List(ctx, &hcs); err != nil {
		return nil, fmt.Errorf("list load balancer health checks: %w", err)
	}
	out := make(map[string]*nbdb.LoadBalancerHealthCheck, len(hcs))
	for i := range hcs {
		out[hcs[i].UUID] = &hcs[i]
	}
	return out, nil
}

// addMonitorRows adds the monitor rows of one intent. It uses the first mapping
// that has a VIP. A listener whose check is not an enabled TCP check, a target
// that the prober checks, and a target with no port or no health source in its
// subnet are left out.
func addMonitorRows(want map[string]*nlbRow, vpcID string, in networkv1.NLBIntent, ports nlbPortIndex) error {
	mappings := slices.SortedFunc(slices.Values(in.Mappings), func(a, b networkv1.NLBMapping) int { return strings.Compare(a.SubnetID, b.SubnetID) })
	i := slices.IndexFunc(mappings, func(m networkv1.NLBMapping) bool { return m.PrivateVIP != "" })
	if i < 0 {
		return nil
	}
	m := mappings[i]
	sources := make(map[string]string, len(in.HealthSources))
	for _, s := range in.HealthSources {
		sources[s.SubnetID] = s.IP
	}
	// A TCP_UDP listener gives a TCP and a UDP listener of one port and group.
	// Its UDP side uses the checks of the TCP side.
	type tcpUse struct {
		port int
		tg   string
	}
	tcpDone := map[tcpUse]bool{}
	for _, protocol := range []string{"tcp", "udp"} {
		for _, l := range m.Listeners {
			hc := l.HealthCheck
			if l.Protocol != protocol || !hc.Enabled || !strings.EqualFold(hc.Protocol, "TCP") {
				continue
			}
			use := tcpUse{port: l.Port, tg: l.TargetGroupID}
			if protocol == "udp" && tcpDone[use] {
				continue
			}
			var targets []string
			mappingsOf := map[string]string{}
			for _, t := range in.HealthTargets {
				if t.TargetGroupID != l.TargetGroupID || t.Prober || t.SubnetID == "" {
					continue
				}
				source, hasSource := sources[t.SubnetID]
				port, hasPort := ports.lookup(t.SubnetID, t.IP)
				if !hasSource || !hasPort {
					continue
				}
				targets = append(targets, net.JoinHostPort(t.IP, strconv.Itoa(t.Port)))
				mappingsOf[t.IP] = port + ":" + source
			}
			if len(targets) == 0 {
				continue
			}
			if protocol == "tcp" {
				tcpDone[use] = true
			}
			name := NLBMonitorRowName(in.LoadBalancerID, protocol)
			row := want[name]
			if row == nil {
				row = &nlbRow{
					name: name, lbID: in.LoadBalancerID, protocol: "tcp", monitor: true,
					vips: make(map[string]string), ipPorts: make(map[string]string), checks: make(map[string]map[string]string),
					externalID: nlbExternalIDs(in, vpcID),
				}
				want[name] = row
			}
			key := net.JoinHostPort(m.PrivateVIP, strconv.Itoa(l.Port))
			if _, dup := row.vips[key]; dup {
				return fmt.Errorf("NLB %s monitors %s %s twice", in.LoadBalancerID, protocol, key)
			}
			slices.Sort(targets)
			row.vips[key] = strings.Join(slices.Compact(targets), ",")
			row.checks[key] = healthOptions(hc)
			maps.Copy(row.ipPorts, mappingsOf)
		}
	}
	return nil
}

func healthOptions(hc networkv1.NLBHealthCheck) map[string]string {
	out := map[string]string{}
	for k, v := range map[string]int{
		"interval": hc.IntervalSeconds, "timeout": hc.TimeoutSeconds,
		"success_count": hc.HealthyThreshold, "failure_count": hc.UnhealthyThreshold,
	} {
		if v > 0 {
			out[k] = strconv.Itoa(v)
		}
	}
	return out
}

// sameHealth reports whether the health check rows of cur are exactly the
// checks of w: one for each VIP key, with the same options.
func sameHealth(cur *nbdb.LoadBalancer, hcs map[string]*nbdb.LoadBalancerHealthCheck, w *nlbRow) bool {
	if len(cur.HealthCheck) != len(w.checks) {
		return false
	}
	seen := map[string]bool{}
	for _, u := range cur.HealthCheck {
		hc := hcs[u]
		if hc == nil || seen[hc.Vip] {
			return false
		}
		seen[hc.Vip] = true
		opts, ok := w.checks[hc.Vip]
		if !ok || !maps.Equal(opts, hc.Options) {
			return false
		}
	}
	return true
}

// healthInserts returns the insert operations of the health check rows of w and
// the named UUIDs that the load balancer row refers to. The rows stay until no
// load balancer refers to them.
func (c *LiveClient) healthInserts(w *nlbRow) (refs []string, ops []ovsdb.Operation, err error) {
	for _, key := range slices.Sorted(maps.Keys(w.checks)) {
		hc := nbdb.LoadBalancerHealthCheck{
			UUID:        namedUUID("nlbhc_", w.name+"_"+key),
			Vip:         key,
			Options:     w.checks[key],
			ExternalIDs: map[string]string{},
		}
		op, err := c.client.Create(&hc)
		if err != nil {
			return nil, nil, fmt.Errorf("create health check %s of %s ops: %w", key, w.name, err)
		}
		ops = append(ops, op...)
		refs = append(refs, hc.UUID)
	}
	return refs, ops, nil
}

// NLBMonitorPorts returns, for one load balancer, the logical port that each
// natively checked target address uses. It reads the monitor rows of the cache.
// OVN matches its Service_Monitor rows on the same address and port.
func (c *LiveClient) NLBMonitorPorts(ctx context.Context, vpcID, lbID string) (map[string]string, error) {
	var rows []nbdb.LoadBalancer
	if err := c.client.List(ctx, &rows); err != nil {
		return nil, fmt.Errorf("list load balancers: %w", err)
	}
	out := make(map[string]string)
	for i := range rows {
		r := &rows[i]
		if !strings.HasSuffix(r.Name, "-mon") || r.ExternalIDs[ExternalIDNLBID] != lbID || r.ExternalIDs[ExternalIDVPCID] != vpcID {
			continue
		}
		for ip, mapping := range r.IPPortMappings {
			if port, _, ok := strings.Cut(mapping, ":"); ok && port != "" {
				out[ip] = port
			}
		}
	}
	return out, nil
}
