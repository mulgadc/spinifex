package ovn

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// NLBProxyOption is the router-type switch port option that lists the
// addresses the port answers ARP for.
const NLBProxyOption = "arp_proxy"

// nlbVIPRouteNamedUUID names the inserted VIP route inside its transaction.
const nlbVIPRouteNamedUUID = "nlb_vip_route"

// NLBPublish publishes the VIP of a closed path whose policy is installed: one
// route on the tenant router and the VIP in the mapped router port's proxy ARP
// addresses. Each row as read is compared in the same transaction.
type NLBPublish struct {
	// Route is the owned VIP route. Apply creates it and attaches it to the tenant router.
	Route nbdb.LogicalRouterStaticRoute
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

// publishGuards compares the mapped router ports and each installed policy
// row, in guardLayout order.
func (w *NLBWriter) publishGuards(p NLBPublish, wait func(string, model.Model, ...any) error) error {
	lsp := &nbdb.LogicalSwitchPort{UUID: p.MappedPort.UUID, Name: p.MappedPort.Name, Type: p.MappedPort.Type,
		Addresses: slices.Clone(p.MappedPort.Addresses), Options: maps.Clone(p.MappedPort.Options),
		ExternalIDs: maps.Clone(p.MappedPort.ExternalIDs)}
	if err := wait("mapped switch port", lsp, &lsp.Name, &lsp.Type, &lsp.Addresses, &lsp.Options, &lsp.ExternalIDs); err != nil {
		return err
	}
	lrp := &nbdb.LogicalRouterPort{UUID: p.MappedRouterPort.UUID, Name: p.MappedRouterPort.Name,
		Networks: slices.Clone(p.MappedRouterPort.Networks), ExternalIDs: maps.Clone(p.MappedRouterPort.ExternalIDs)}
	if err := wait("mapped router port", lrp, &lrp.Name, &lrp.ExternalIDs, &lrp.Networks); err != nil {
		return err
	}
	for _, a := range p.ACLs {
		acl := &NLBACL{UUID: a.UUID, Direction: a.Direction, Priority: a.Priority, Match: a.Match, Action: a.Action,
			Label: a.Label, ExternalIDs: maps.Clone(a.ExternalIDs)}
		if err := wait("installed policy", acl, &acl.Direction, &acl.Priority, &acl.Match, &acl.Action, &acl.Label, &acl.ExternalIDs); err != nil {
			return err
		}
	}
	for _, q := range p.QoS {
		qos := &NLBQoS{UUID: q.UUID, Direction: q.Direction, Priority: q.Priority, Match: q.Match, Action: maps.Clone(q.Action),
			ExternalIDs: maps.Clone(q.ExternalIDs)}
		if err := wait("installed policy", qos, &qos.Direction, &qos.Priority, &qos.Match, &qos.Action, &qos.ExternalIDs); err != nil {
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
