package ovn

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// NLBProxyOption is the router-type switch port option that lists the
// addresses the port answers ARP for.
const NLBProxyOption = "arp_proxy"

// nlbVIPRouteNamedUUID names the inserted VIP route inside its transaction.
const nlbVIPRouteNamedUUID = "nlb_vip_route"

// NLBVIPClosure is the mapped subnet's router attachment as read when the VIP
// is closed: no tenant route to Prefix and no VIP in the mapped port's proxy
// value. A topology or policy write compares it and changes none of it.
type NLBVIPClosure struct {
	// Prefix is the owned VIP route's prefix.
	Prefix           string
	MappedSwitch     NLBSwitch
	MappedPort       nbdb.LogicalSwitchPort
	MappedRouterPort nbdb.LogicalRouterPort
}

// NLBPublish publishes the VIP of a closed path whose policy is installed: one
// route on the tenant router and the VIP in the mapped router port's proxy ARP
// addresses. Each row as read is compared in the same transaction.
type NLBPublish struct {
	// Route is the owned VIP route. Apply creates it and attaches it to the tenant router.
	Route nbdb.LogicalRouterStaticRoute
	// MappedSwitch is the mapped subnet's switch as read, which holds MappedPort.
	MappedSwitch NLBSwitch
	// MappedPort is the mapped subnet's router-type switch port as read, and
	// Proxy is its arp_proxy value after the write.
	MappedPort nbdb.LogicalSwitchPort
	Proxy      string
	// MappedRouterPort is the tenant router's port on the mapped subnet as read.
	MappedRouterPort nbdb.LogicalRouterPort
	// ACLs, QoS and Policies are the installed policy rows as read.
	ACLs     []NLBACL
	QoS      []NLBQoS
	Policies []nbdb.LogicalRouterPolicy
}

// rows is the number of installed policy rows that the write compares.
func (p NLBPublish) rows() int { return len(p.ACLs) + len(p.QoS) + len(p.Policies) }

// ReadStaticRoutes returns, from the server, every static route whose prefix is prefix.
func (w *NLBWriter) ReadStaticRoutes(ctx context.Context, prefix string) ([]nbdb.LogicalRouterStaticRoute, error) {
	return readAll[nbdb.LogicalRouterStaticRoute](ctx, w, "Logical_Router_Static_Route",
		ovsdb.Condition{Column: "ip_prefix", Function: ovsdb.ConditionEqual, Value: prefix})
}

// closure is the mapped attachment of p as read, before the publication.
func (p NLBPublish) closure() NLBVIPClosure {
	return NLBVIPClosure{Prefix: p.Route.IPPrefix, MappedSwitch: p.MappedSwitch, MappedPort: p.MappedPort,
		MappedRouterPort: p.MappedRouterPort}
}

// vipPrefixes are the two prefix forms of the VIP that a tenant route can hold.
func (c NLBVIPClosure) vipPrefixes() []string {
	return []string{c.Prefix, strings.TrimSuffix(c.Prefix, "/32")}
}

// closureGuards compares the mapped switch and router ports, with the proxy
// options, and the absence of the VIP from each tenant route other than
// except, in guardLayout order.
func closureGuards(c NLBVIPClosure, tenant *NLBRouter, except string, wait func(string, model.Model, ...any) error,
	waitNone func(string, model.Model, any, ...model.Condition) error) error {
	sw := cloneNLBSwitch(c.MappedSwitch)
	if err := wait("mapped switch", sw, &sw.Name, &sw.ExternalIDs, &sw.Ports); err != nil {
		return err
	}
	lsp := cloneLSP(c.MappedPort)
	lsp.Options = maps.Clone(c.MappedPort.Options)
	if err := wait("mapped switch port", lsp, &lsp.Name, &lsp.Type, &lsp.Addresses, &lsp.Options, &lsp.ExternalIDs, &lsp.Enabled); err != nil {
		return err
	}
	lrp := &nbdb.LogicalRouterPort{UUID: c.MappedRouterPort.UUID, Name: c.MappedRouterPort.Name,
		Networks: slices.Clone(c.MappedRouterPort.Networks), ExternalIDs: maps.Clone(c.MappedRouterPort.ExternalIDs)}
	if err := wait("mapped router port", lrp, &lrp.Name, &lrp.ExternalIDs, &lrp.Networks); err != nil {
		return err
	}
	// The tenant guard fixes the route set; these fix that no member holds the VIP.
	for _, id := range tenant.StaticRoutes {
		if id == except {
			continue
		}
		for _, prefix := range c.vipPrefixes() {
			r := &nbdb.LogicalRouterStaticRoute{UUID: id, IPPrefix: prefix}
			if err := waitNone("tenant route", r, &r.IPPrefix,
				model.Condition{Field: &r.UUID, Function: ovsdb.ConditionEqual, Value: id},
				model.Condition{Field: &r.IPPrefix, Function: ovsdb.ConditionEqual, Value: prefix}); err != nil {
				return err
			}
		}
	}
	return nil
}

// publishGuards compares the closed mapped attachment and each installed
// policy row, in guardLayout order.
func (w *NLBWriter) publishGuards(p NLBPublish, tenant *NLBRouter, wait func(string, model.Model, ...any) error,
	waitNone func(string, model.Model, any, ...model.Condition) error) error {
	if err := closureGuards(p.closure(), tenant, "", wait, waitNone); err != nil {
		return err
	}
	for _, a := range p.ACLs {
		acl := &NLBACL{UUID: a.UUID, Direction: a.Direction, Priority: a.Priority, Match: a.Match, Action: a.Action,
			Label: a.Label, Tier: a.Tier, Options: maps.Clone(a.Options), ExternalIDs: maps.Clone(a.ExternalIDs)}
		if err := wait("installed policy", acl, &acl.Direction, &acl.Priority, &acl.Match, &acl.Action, &acl.Label, &acl.Tier,
			&acl.Options, &acl.ExternalIDs); err != nil {
			return err
		}
	}
	for _, q := range p.QoS {
		qos := &NLBQoS{UUID: q.UUID, Direction: q.Direction, Priority: q.Priority, Match: q.Match, Action: maps.Clone(q.Action),
			Bandwidth: maps.Clone(q.Bandwidth), ExternalIDs: maps.Clone(q.ExternalIDs)}
		if err := wait("installed policy", qos, &qos.Direction, &qos.Priority, &qos.Match, &qos.Action, &qos.Bandwidth,
			&qos.ExternalIDs); err != nil {
			return err
		}
	}
	for _, r := range p.Policies {
		pol := &nbdb.LogicalRouterPolicy{UUID: r.UUID, Priority: r.Priority, Match: r.Match, Action: r.Action,
			Nexthop: clonePtr(r.Nexthop), Nexthops: slices.Clone(r.Nexthops), Options: maps.Clone(r.Options),
			ExternalIDs: maps.Clone(r.ExternalIDs)}
		if err := wait("installed policy", pol, &pol.Priority, &pol.Match, &pol.Action, &pol.Nexthop, &pol.Nexthops,
			&pol.Options, &pol.ExternalIDs); err != nil {
			return err
		}
	}
	return nil
}

// publishOps creates the VIP route, attaches it to the tenant router and
// replaces only the mapped port's arp_proxy value with p.Proxy.
func (w *NLBWriter) publishOps(p NLBPublish, tenant *NLBRouter) ([]ovsdb.Operation, error) {
	route := p.Route
	route.UUID = nlbVIPRouteNamedUUID
	ops, err := w.client.Create(&route)
	if err != nil {
		return nil, fmt.Errorf("NLB VIP route insert: %w", err)
	}
	ten := &NLBRouter{UUID: tenant.UUID}
	m, err := w.client.Where(ten).Mutate(ten, model.Mutation{
		Field: &ten.StaticRoutes, Mutator: ovsdb.MutateOperationInsert, Value: []string{nlbVIPRouteNamedUUID}})
	if err != nil {
		return nil, fmt.Errorf("NLB VIP route attach: %w", err)
	}
	ops = append(ops, m...)
	lsp := &nbdb.LogicalSwitchPort{UUID: p.MappedPort.UUID}
	var proxy []model.Mutation
	if old, ok := p.MappedPort.Options[NLBProxyOption]; ok {
		proxy = append(proxy, model.Mutation{Field: &lsp.Options, Mutator: ovsdb.MutateOperationDelete,
			Value: map[string]string{NLBProxyOption: old}})
	}
	proxy = append(proxy, model.Mutation{Field: &lsp.Options, Mutator: ovsdb.MutateOperationInsert,
		Value: map[string]string{NLBProxyOption: p.Proxy}})
	m, err = w.client.Where(lsp).Mutate(lsp, proxy...)
	if err != nil {
		return nil, fmt.Errorf("NLB VIP responder: %w", err)
	}
	return append(ops, m...), nil
}
