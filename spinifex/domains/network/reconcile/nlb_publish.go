package reconcile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// The role key marks the owned VIP route apart from the service router's routes.
const (
	nlbKeyRole = "spinifex:nlb_role"
	nlbRoleVIP = "vip"
)

// NLBPolicyObservation is evidence that the controllers installed the
// prepared policy of one sealed snapshot. It names the mapping scope,
// allocation, owner revision and digest it was observed for, and the
// NLBPolicyDigest of the installed policy rows it observed.
type NLBPolicyObservation struct {
	Scope           string
	AllocationToken string
	OwnerRevision   uint64
	Digest          string
	Policy          string
}

func (o NLBPolicyObservation) validate(scope string, c NLBCandidate) error {
	switch {
	case o.Scope != scope:
		return fmt.Errorf("%w: policy observation belongs to another mapping", ErrNLBEvidence)
	case o.AllocationToken != c.AllocationToken:
		return fmt.Errorf("%w: policy observation belongs to another allocation of the VIP", ErrNLBEvidence)
	case o.OwnerRevision != c.OwnerRevision || o.Digest != c.Digest:
		return fmt.Errorf("%w: policy observation is for owner revision %d, candidate is at %d", ErrNLBEvidence, o.OwnerRevision, c.OwnerRevision)
	case o.Policy == "":
		return fmt.Errorf("%w: policy observation names no installed policy", ErrNLBEvidence)
	}
	return nil
}

// nlbPublication is the VIP's publication as read: the mapped subnet's switch
// and router ports, the owned VIP route when the tenant router holds it, and
// the mapped port's arp_proxy value with the VIP added.
type nlbPublication struct {
	sw        ovn.NLBSwitch
	port      nbdb.LogicalSwitchPort
	router    nbdb.LogicalRouterPort
	route     *nbdb.LogicalRouterStaticRoute
	responder bool
	proxy     string
}

func (p nlbPublication) published() bool { return p.route != nil && p.responder }

func (p nlbPublication) closed() bool { return p.route == nil && !p.responder }

func (w *GuardedNLBWriter) vipRoute(scope string, c NLBCandidate) nbdb.LogicalRouterStaticRoute {
	return topology.NLBVIPRoute(netip.MustParseAddr(c.VIP), w.Topology.TransitService.Addr(),
		map[string]string{nlbKeyScope: scope, nlbKeyAllocation: c.AllocationToken, nlbKeyRole: nlbRoleVIP})
}

// splitVIPRoutes separates the owned VIP routes from the topology's routes.
func splitVIPRoutes(g ovn.NLBGraph) (ovn.NLBGraph, []nbdb.LogicalRouterStaticRoute) {
	var topo, vip []nbdb.LogicalRouterStaticRoute
	for _, r := range g.StaticRoutes {
		if r.ExternalIDs[nlbKeyRole] == nlbRoleVIP {
			vip = append(vip, r)
		} else {
			topo = append(topo, r)
		}
	}
	g.StaticRoutes = topo
	return g, vip
}

// readPublication reads the mapped subnet's router attachment and the tenant
// router's routes to the VIP. It refuses anything but one router attachment
// of the mapped subnet, a proxy value it cannot extend exactly, and a route to
// the VIP that is not the owned route. owned are the scope's VIP routes.
func (w *GuardedNLBWriter) readPublication(ctx context.Context, c NLBCandidate, tenant ovn.NLBRouter,
	want nbdb.LogicalRouterStaticRoute, owned []nbdb.LogicalRouterStaticRoute) (nlbPublication, error) {
	vip := netip.MustParseAddr(c.VIP)
	identity := func(ids map[string]string) bool {
		return ids[keySubnetID] == c.SubnetID && ids[keyVPCID] == c.VpcID
	}
	lrps, err := w.Receiver.ReadRouterPorts(ctx, topology.SubnetRouterPort(c.SubnetID))
	if err != nil {
		return nlbPublication{}, fmt.Errorf("read mapped router port: %w", err)
	}
	if len(lrps) != 1 || !identity(lrps[0].ExternalIDs) || !slices.Contains(tenant.Ports, lrps[0].UUID) {
		return nlbPublication{}, fmt.Errorf("%w: no single tenant router port of mapped subnet %s", ErrNLBEvidence, c.SubnetID)
	}
	if !slices.ContainsFunc(lrps[0].Networks, func(n string) bool {
		p, err := netip.ParsePrefix(n)
		return err == nil && p.Contains(vip)
	}) {
		return nlbPublication{}, fmt.Errorf("%w: mapped router port does not hold the VIP's network", ErrNLBEvidence)
	}
	switches, err := w.Receiver.ReadSwitches(ctx, topology.SubnetSwitch(c.SubnetID))
	if err != nil {
		return nlbPublication{}, fmt.Errorf("read mapped switch: %w", err)
	}
	lsps, err := w.Receiver.ReadSwitchPorts(ctx, topology.SubnetSwitchRouterPort(c.SubnetID))
	if err != nil {
		return nlbPublication{}, fmt.Errorf("read mapped switch port: %w", err)
	}
	if len(switches) != 1 || !identity(switches[0].ExternalIDs) || len(lsps) != 1 || !identity(lsps[0].ExternalIDs) ||
		lsps[0].Type != "router" || !portEnabled(lsps[0]) || lsps[0].Options["router-port"] != lrps[0].Name ||
		!slices.Contains(switches[0].Ports, lsps[0].UUID) {
		return nlbPublication{}, fmt.Errorf("%w: no single router switch port of mapped subnet %s", ErrNLBEvidence, c.SubnetID)
	}
	proxy, responder, err := proxyWith(lsps[0].Options, vip)
	if err != nil {
		return nlbPublication{}, err
	}
	pub := nlbPublication{sw: switches[0], port: lsps[0], router: lrps[0], responder: responder, proxy: proxy}

	for _, prefix := range []string{vip.String(), want.IPPrefix} {
		routes, err := w.Receiver.ReadStaticRoutes(ctx, prefix)
		if err != nil {
			return nlbPublication{}, fmt.Errorf("read routes to the VIP: %w", err)
		}
		for _, r := range routes {
			if !slices.Contains(tenant.StaticRoutes, r.UUID) {
				continue
			}
			if !sameVIPRoute(r, want) || pub.route != nil {
				return nlbPublication{}, fmt.Errorf("%w: tenant router holds a foreign route to %s", ErrNLBEvidence, prefix)
			}
			pub.route = &r
		}
	}
	if len(owned) > 1 || (len(owned) == 1) != (pub.route != nil) || (pub.route != nil && owned[0].UUID != pub.route.UUID) {
		return nlbPublication{}, fmt.Errorf("%w: owned VIP route is not exactly the tenant router's route", ErrNLBEvidence)
	}
	return pub, nil
}

func sameVIPRoute(r, want nbdb.LogicalRouterStaticRoute) bool {
	return r.IPPrefix == want.IPPrefix && r.Nexthop == want.Nexthop && r.OutputPort == nil &&
		routePolicy(r) == routePolicy(want) && maps.Equal(r.ExternalIDs, want.ExternalIDs)
}

// proxyWith gives the arp_proxy value of options with vip added, and reports
// whether vip is already in it. It refuses a value other than IPv4 addresses
// separated by single spaces, each once.
func proxyWith(options map[string]string, vip netip.Addr) (string, bool, error) {
	old, ok := options[ovn.NLBProxyOption]
	if !ok {
		return vip.String(), false, nil
	}
	fields := strings.Fields(old)
	if len(fields) == 0 || strings.Join(fields, " ") != old {
		return "", false, fmt.Errorf("%w: proxy ARP value %q is ambiguous", ErrNLBEvidence, old)
	}
	seen := map[netip.Addr]bool{}
	for _, f := range fields {
		a, err := netip.ParseAddr(f)
		if err != nil || !a.Is4() || a.String() != f || seen[a] {
			return "", false, fmt.Errorf("%w: proxy ARP value %q is ambiguous or unsupported", ErrNLBEvidence, old)
		}
		seen[a] = true
	}
	if seen[vip] {
		return old, true, nil
	}
	return old + " " + vip.String(), false, nil
}

// NLBPolicyDigest is the canonical digest of the modeled contents of the ACL,
// QoS and router policy rows of g, with their UUIDs. The row order does not change it.
func NLBPolicyDigest(g ovn.NLBGraph) (string, error) {
	var rows []string
	add := func(table string, row any) error {
		b, err := json.Marshal(row)
		if err != nil {
			return fmt.Errorf("NLB policy digest of %s: %w", table, err)
		}
		rows = append(rows, table+" "+string(b))
		return nil
	}
	for _, a := range g.ACLs {
		// OVSDB has no nil map, so no options and empty options are one value.
		if len(a.Options) == 0 {
			a.Options = nil
		}
		if err := add("ACL", a); err != nil {
			return "", err
		}
	}
	for _, q := range g.QoS {
		if len(q.Bandwidth) == 0 {
			q.Bandwidth = nil
		}
		if err := add("QoS", q); err != nil {
			return "", err
		}
	}
	for _, p := range g.Policies {
		if err := add("Logical_Router_Policy", p); err != nil {
			return "", err
		}
	}
	slices.Sort(rows)
	sum := sha256.Sum256([]byte(strings.Join(rows, "\n")))
	return hex.EncodeToString(sum[:]), nil
}
