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

// NLBUnpublish closes the published VIP of one mapping as read: it detaches
// the owned VIP route from the tenant router, removes the VIP from the mapped
// port's proxy ARP value and stamps the service router. Other rows stay.
type NLBUnpublish struct {
	// Router is the service router as read. Stamp replaces its external IDs
	// last; the caller puts its ownership and generation evidence in Stamp,
	// and the transaction compares every prepared row at the receiver.
	Router NLBRouter
	Stamp  map[string]string
	// Current is the owned load balancer attached to Router as read. It is
	// compared and kept. It is nil only when Router has no load balancer.
	Current *NLBLoadBalancer
	// Prefix is the VIP's /32 prefix.
	Prefix           string
	TenantRouter     NLBRouter
	MappedSwitch     NLBSwitch
	MappedPort       nbdb.LogicalSwitchPort
	MappedRouterPort nbdb.LogicalRouterPort
	// Route is the owned VIP route attached to TenantRouter as read, or nil
	// when none remains.
	Route *nbdb.LogicalRouterStaticRoute
}

func (u NLBUnpublish) closure() NLBVIPClosure {
	return NLBVIPClosure{Prefix: u.Prefix, MappedSwitch: u.MappedSwitch, MappedPort: u.MappedPort,
		MappedRouterPort: u.MappedRouterPort}
}

// routeID is the UUID of the route to detach, or "" when none remains.
func (u NLBUnpublish) routeID() string {
	if u.Route == nil {
		return ""
	}
	return u.Route.UUID
}

// proxyWithout gives the mapped port's proxy ARP value without vip, and
// whether vip was in it. kept is false when no address remains. A value other
// than IPv4 addresses separated by single spaces, each once, is refused.
func proxyWithout(options map[string]string, vip netip.Addr) (rest string, kept, found bool, err error) {
	old, ok := options[NLBProxyOption]
	if !ok {
		return "", false, false, nil
	}
	fields := strings.Fields(old)
	if len(fields) == 0 || strings.Join(fields, " ") != old {
		return "", false, false, fmt.Errorf("ovn: NLB proxy ARP value %q is ambiguous", old)
	}
	seen := map[netip.Addr]bool{}
	others := make([]string, 0, len(fields))
	for _, f := range fields {
		a, err := netip.ParseAddr(f)
		if err != nil || !a.Is4() || a.String() != f || seen[a] {
			return "", false, false, fmt.Errorf("ovn: NLB proxy ARP value %q is ambiguous or unsupported", old)
		}
		seen[a] = true
		if a != vip {
			others = append(others, f)
		}
	}
	if !seen[vip] {
		return old, true, false, nil
	}
	return strings.Join(others, " "), len(others) > 0, true, nil
}

// checkNLBUnpublish validates u before any operation is built, and returns
// the VIP and whether the proxy value holds it.
func checkNLBUnpublish(u NLBUnpublish) (netip.Addr, bool, error) {
	prefix, err := netip.ParsePrefix(u.Prefix)
	switch {
	case u.Router.UUID == "" || len(u.Stamp) == 0:
		return netip.Addr{}, false, errors.New("ovn: NLB unpublish needs the router UUID and a stamp")
	case maps.Equal(u.Stamp, u.Router.ExternalIDs):
		return netip.Addr{}, false, errors.New("ovn: NLB unpublish stamp does not change the router as read")
	case err != nil || !prefix.Addr().Is4() || prefix.Bits() != 32 || prefix.String() != u.Prefix:
		return netip.Addr{}, false, fmt.Errorf("ovn: NLB unpublish prefix %q is not one IPv4 address", u.Prefix)
	case u.TenantRouter.UUID == "" || u.MappedSwitch.UUID == "" || u.MappedPort.UUID == "" || u.MappedRouterPort.UUID == "":
		return netip.Addr{}, false, errors.New("ovn: NLB unpublish needs the tenant router and the mapped switch and router ports as read")
	case !slices.Contains(u.MappedSwitch.Ports, u.MappedPort.UUID) || u.MappedPort.Type != "router" ||
		u.MappedPort.Options["router-port"] != u.MappedRouterPort.Name || !slices.Contains(u.TenantRouter.Ports, u.MappedRouterPort.UUID):
		return netip.Addr{}, false, errors.New("ovn: NLB unpublish mapped attachment is not linked to the tenant router")
	case u.Current == nil && len(u.Router.LoadBalancer) > 0:
		return netip.Addr{}, false, errors.New("ovn: NLB unpublish needs the attached load balancer as read")
	case u.Current != nil && (u.Current.UUID == "" || !slices.Equal(u.Router.LoadBalancer, []string{u.Current.UUID})):
		return netip.Addr{}, false, errors.New("ovn: NLB unpublish load balancer is not the router's only attachment")
	case u.Route != nil && (u.Route.UUID == "" || u.Route.IPPrefix != u.Prefix || !slices.Contains(u.TenantRouter.StaticRoutes, u.Route.UUID)):
		return netip.Addr{}, false, errors.New("ovn: NLB unpublish route is not the tenant router's route to the VIP")
	}
	_, _, found, err := proxyWithout(u.MappedPort.Options, prefix.Addr())
	switch {
	case err != nil:
		return netip.Addr{}, false, err
	case found && u.Route == nil:
		return netip.Addr{}, false, errors.New("ovn: NLB unpublish found the VIP in the proxy value with no owned route")
	}
	return prefix.Addr(), found, nil
}

// unpublishLayout gives the guard positions of a compiled unpublish.
func unpublishLayout(u NLBUnpublish) nlbLayout {
	l := nlbLayout{lbGuard: u.Current != nil,
		parents: []string{"tenant router", "mapped switch", "mapped switch port", "mapped router port"}}
	for _, id := range u.TenantRouter.StaticRoutes {
		if id != u.routeID() {
			l.parents = append(l.parents, "tenant route", "tenant route")
		}
	}
	if u.Route != nil {
		l.parents = append(l.parents, "VIP route")
	}
	return l
}

// unpublishOps compiles u: every guard, then the route detach and the proxy
// change where they apply, then the router stamp. counted is the number of
// trailing operations that each change exactly one row.
func (w *NLBWriter) unpublishOps(u NLBUnpublish) (ops []ovsdb.Operation, counted int, err error) {
	vip, found, err := checkNLBUnpublish(u)
	if err != nil {
		return nil, 0, err
	}
	immediate := 0
	wait, waitNone := w.waiters(&immediate, &ops)
	router := cloneNLBRouter(u.Router)
	if err := wait("router", router, &router.Name, &router.ExternalIDs, &router.LoadBalancer, &router.Ports, &router.StaticRoutes); err != nil {
		return nil, 0, err
	}
	if u.Current != nil {
		cur := *u.Current
		cur.Vips, cur.ExternalIDs = maps.Clone(cur.Vips), maps.Clone(cur.ExternalIDs)
		if err := wait("load balancer", &cur, &cur.Vips, &cur.Protocol, &cur.ExternalIDs); err != nil {
			return nil, 0, err
		}
	}
	ten := cloneNLBRouter(u.TenantRouter)
	if err := wait("tenant router", ten, &ten.Name, &ten.ExternalIDs, &ten.Ports, &ten.Policies, &ten.StaticRoutes); err != nil {
		return nil, 0, err
	}
	if err := closureGuards(u.closure(), ten, u.routeID(), wait, waitNone); err != nil {
		return nil, 0, err
	}
	var effects []ovsdb.Operation
	if u.Route != nil {
		r := &nbdb.LogicalRouterStaticRoute{UUID: u.Route.UUID, IPPrefix: u.Route.IPPrefix, Nexthop: u.Route.Nexthop,
			OutputPort: clonePtr(u.Route.OutputPort), Policy: clonePtr(u.Route.Policy), ExternalIDs: maps.Clone(u.Route.ExternalIDs)}
		if err := wait("VIP route", r, &r.IPPrefix, &r.Nexthop, &r.OutputPort, &r.Policy, &r.ExternalIDs); err != nil {
			return nil, 0, err
		}
		t := &NLBRouter{UUID: u.TenantRouter.UUID}
		m, err := w.client.Where(t).Mutate(t, model.Mutation{
			Field: &t.StaticRoutes, Mutator: ovsdb.MutateOperationDelete, Value: []string{u.Route.UUID}})
		if err != nil {
			return nil, 0, fmt.Errorf("NLB VIP route detach: %w", err)
		}
		effects = append(effects, m...)
	}
	if found {
		rest, kept, _, _ := proxyWithout(u.MappedPort.Options, vip)
		lsp := &nbdb.LogicalSwitchPort{UUID: u.MappedPort.UUID}
		proxy := []model.Mutation{{Field: &lsp.Options, Mutator: ovsdb.MutateOperationDelete,
			Value: map[string]string{NLBProxyOption: u.MappedPort.Options[NLBProxyOption]}}}
		if kept {
			proxy = append(proxy, model.Mutation{Field: &lsp.Options, Mutator: ovsdb.MutateOperationInsert,
				Value: map[string]string{NLBProxyOption: rest}})
		}
		m, err := w.client.Where(lsp).Mutate(lsp, proxy...)
		if err != nil {
			return nil, 0, fmt.Errorf("NLB VIP responder removal: %w", err)
		}
		effects = append(effects, m...)
	}
	stamped := &NLBRouter{UUID: u.Router.UUID, ExternalIDs: maps.Clone(u.Stamp)}
	stamp, err := w.client.Where(stamped).Update(stamped, &stamped.ExternalIDs)
	if err != nil {
		return nil, 0, fmt.Errorf("NLB router stamp: %w", err)
	}
	effects = append(effects, stamp...)
	return append(ops, effects...), len(effects), nil
}

// Unpublish sends u as one transaction. A refused or unconfirmed write returns
// one of the ErrNLB errors, and a reply whose effects did not each change one
// row is ErrNLBWriteUnknown.
func (w *NLBWriter) Unpublish(ctx context.Context, u NLBUnpublish) error {
	ops, counted, err := w.unpublishOps(u)
	if err != nil {
		return err
	}
	results, err := w.client.Transact(ctx, ops...)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNLBWriteUnknown, err)
	}
	return checkUnpublishResults(results, ops, unpublishLayout(u), counted)
}

func checkUnpublishResults(results []ovsdb.OperationResult, ops []ovsdb.Operation, l nlbLayout, counted int) error {
	if err := classifyNLBResults(results, ops, l); err != nil {
		return err
	}
	for i := len(ops) - counted; i < len(ops); i++ {
		if results[i].Count != 1 {
			return fmt.Errorf("%w: %s on %s at index %d changed %d rows", ErrNLBWriteUnknown, ops[i].Op, ops[i].Table, i, results[i].Count)
		}
	}
	return nil
}
