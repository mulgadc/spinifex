package ovn

import (
	"context"
	"slices"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// SetNLBOpsHook installs f to see the operations of each apply until the test ends.
func SetNLBOpsHook(t interface{ Cleanup(func()) }, f func([]ovsdb.Operation)) {
	nlbOpsHook = f
	t.Cleanup(func() { nlbOpsHook = nil })
}

// SwitchACLs returns the ACL rows attached to each switch, by switch name.
func SwitchACLs(ctx context.Context, t interface{ Fatalf(string, ...any) }, c *LiveClient) map[string][]nbdb.ACL {
	var switches []nbdb.LogicalSwitch
	var acls []nbdb.ACL
	if err := c.client.List(ctx, &switches); err != nil {
		t.Fatalf("list switches: %v", err)
	}
	if err := c.client.List(ctx, &acls); err != nil {
		t.Fatalf("list ACLs: %v", err)
	}
	out := map[string][]nbdb.ACL{}
	for _, ls := range switches {
		out[ls.Name] = nil
		for _, u := range ls.ACLs {
			for _, a := range acls {
				if a.UUID == u {
					a.UUID = ""
					out[ls.Name] = append(out[ls.Name], a)
				}
			}
		}
		slices.SortFunc(out[ls.Name], func(a, b nbdb.ACL) int { return strings.Compare(a.Match, b.Match) })
	}
	return out
}

// SwitchQoS reads the QoS rows of each switch, by switch name, sorted by match.
func SwitchQoS(ctx context.Context, t interface{ Fatalf(string, ...any) }, c *LiveClient) map[string][]nbdb.QoS {
	var switches []nbdb.LogicalSwitch
	var rows []nbdb.QoS
	if err := c.client.List(ctx, &switches); err != nil {
		t.Fatalf("list switches: %v", err)
	}
	if err := c.client.List(ctx, &rows); err != nil {
		t.Fatalf("list QoS rows: %v", err)
	}
	out := map[string][]nbdb.QoS{}
	for _, ls := range switches {
		for _, u := range ls.QOSRules {
			for _, q := range rows {
				if q.UUID == u {
					q.UUID = ""
					out[ls.Name] = append(out[ls.Name], q)
				}
			}
		}
		slices.SortFunc(out[ls.Name], func(a, b nbdb.QoS) int { return strings.Compare(a.Match, b.Match) })
	}
	return out
}

// SubnetRouterPortName is the router port of a subnet on the VPC router.
var SubnetRouterPortName = subnetRouterPortName

// AddSwitchACL attaches a foreign ACL row to the named switch.
func AddSwitchACL(ctx context.Context, t interface{ Fatalf(string, ...any) }, c *LiveClient, switchName string, acl nbdb.ACL) {
	acl.UUID = "acl_foreign"
	ops, err := c.client.Create(&acl)
	if err != nil {
		t.Fatalf("create ACL: %v", err)
	}
	var cur []nbdb.LogicalSwitch
	if err := c.client.WhereCache(func(r *nbdb.LogicalSwitch) bool { return r.Name == switchName }).List(ctx, &cur); err != nil || len(cur) != 1 {
		t.Fatalf("find switch %s: %v", switchName, err)
	}
	ls := &cur[0]
	mut, err := c.client.Where(ls).Mutate(ls, model.Mutation{Field: &ls.ACLs, Mutator: ovsdb.MutateOperationInsert, Value: []string{acl.UUID}})
	if err == nil {
		err = c.transactOps(ctx, append(ops, mut...))
	}
	if err != nil {
		t.Fatalf("attach ACL to %s: %v", switchName, err)
	}
}

// SetAddressSetInsertHook installs f between CreateAddressSetIfAbsent's cache
// miss and its insert until the test ends.
func SetAddressSetInsertHook(t interface{ Cleanup(func()) }, f func()) {
	addressSetInsertHook = f
	t.Cleanup(func() { addressSetInsertHook = nil })
}

// DeleteAddressSet removes the named set, for tests that recreate one.
func DeleteAddressSet(ctx context.Context, t interface{ Fatalf(string, ...any) }, c *LiveClient, name string) {
	ops, err := c.client.Where(&nbdb.AddressSet{Name: name}).Delete()
	if err == nil {
		err = c.transactOps(ctx, ops)
	}
	if err != nil {
		t.Fatalf("delete address set %s: %v", name, err)
	}
}

// NLBState is every load balancer row, group and switch attachment of a
// Northbound database, for tests.
type NLBState struct {
	Rows     map[string]nbdb.LoadBalancer
	Groups   map[string]nbdb.LoadBalancerGroup
	Switches map[string][]string // switch name to the names of its groups
	Routers  map[string][]string // router name to the names of its groups
	// Checks holds the health checks of each row by row name, sorted by VIP.
	Checks map[string][]nbdb.LoadBalancerHealthCheck
	// AllChecks counts every health check row, whoever refers to it.
	AllChecks int
}

// ReadNLBState reads the load balancer tables as named rows.
func ReadNLBState(ctx context.Context, t interface{ Fatalf(string, ...any) }, c *LiveClient) NLBState {
	var rows []nbdb.LoadBalancer
	var groups []nbdb.LoadBalancerGroup
	var switches []nbdb.LogicalSwitch
	for _, list := range []any{&rows, &groups, &switches} {
		if err := c.client.List(ctx, list); err != nil {
			t.Fatalf("list: %v", err)
		}
	}
	st := NLBState{
		Rows:     map[string]nbdb.LoadBalancer{},
		Groups:   map[string]nbdb.LoadBalancerGroup{},
		Switches: map[string][]string{},
		Routers:  map[string][]string{},
		Checks:   map[string][]nbdb.LoadBalancerHealthCheck{},
	}
	var checks []nbdb.LoadBalancerHealthCheck
	if err := c.client.List(ctx, &checks); err != nil {
		t.Fatalf("list health checks: %v", err)
	}
	st.AllChecks = len(checks)
	names := map[string]string{}
	for _, g := range groups {
		names[g.UUID] = g.Name
	}
	for _, g := range groups {
		lbNames := make([]string, 0, len(g.LoadBalancer))
		for _, u := range g.LoadBalancer {
			for _, r := range rows {
				if r.UUID == u {
					lbNames = append(lbNames, r.Name)
				}
			}
		}
		slices.Sort(lbNames)
		g.LoadBalancer = lbNames
		st.Groups[g.Name] = g
	}
	for _, r := range rows {
		for _, u := range r.HealthCheck {
			for _, hc := range checks {
				if hc.UUID == u {
					hc.UUID = ""
					st.Checks[r.Name] = append(st.Checks[r.Name], hc)
				}
			}
		}
		slices.SortFunc(st.Checks[r.Name], func(a, b nbdb.LoadBalancerHealthCheck) int { return strings.Compare(a.Vip, b.Vip) })
		r.UUID = ""
		st.Rows[r.Name] = r
	}
	for _, s := range switches {
		var gn []string
		for _, u := range s.LoadBalancerGroup {
			gn = append(gn, names[u])
		}
		slices.Sort(gn)
		st.Switches[s.Name] = gn
	}
	var routers []nbdb.LogicalRouter
	if err := c.client.List(ctx, &routers); err != nil {
		t.Fatalf("list routers: %v", err)
	}
	for _, r := range routers {
		var gn []string
		for _, u := range r.LoadBalancerGroup {
			gn = append(gn, names[u])
		}
		st.Routers[r.Name] = gn
	}
	return st
}

// InsertLoadBalancer writes a bare load balancer row, as another writer would.
func InsertLoadBalancer(ctx context.Context, t interface{ Fatalf(string, ...any) }, c *LiveClient, lb nbdb.LoadBalancer) {
	lb.UUID = "lb_test"
	ops, err := c.client.Create(&lb)
	if err == nil {
		err = c.transactOps(ctx, ops)
	}
	if err != nil {
		t.Fatalf("insert load balancer %s: %v", lb.Name, err)
	}
}

// ReplaceLoadBalancer rewrites the external IDs of the row of lb's name.
func ReplaceLoadBalancer(ctx context.Context, t interface{ Fatalf(string, ...any) }, c *LiveClient, lb nbdb.LoadBalancer) {
	var cur []nbdb.LoadBalancer
	if err := c.client.WhereCache(func(r *nbdb.LoadBalancer) bool { return r.Name == lb.Name }).List(ctx, &cur); err != nil || len(cur) != 1 {
		t.Fatalf("find load balancer %s: %v", lb.Name, err)
	}
	lb.UUID = cur[0].UUID
	ops, err := c.client.Where(&lb).Update(&lb, &lb.ExternalIDs)
	if err == nil {
		err = c.transactOps(ctx, ops)
	}
	if err != nil {
		t.Fatalf("replace load balancer %s: %v", lb.Name, err)
	}
}

// PortOptions returns the options of the named switch port.
func PortOptions(ctx context.Context, t interface{ Fatalf(string, ...any) }, c *LiveClient, name string) map[string]string {
	lsp, err := c.GetLogicalSwitchPort(ctx, name)
	if err != nil {
		t.Fatalf("get port %s: %v", name, err)
	}
	return lsp.Options
}

// SetPortOptions replaces the whole options of the named switch port.
func SetPortOptions(ctx context.Context, t interface{ Fatalf(string, ...any) }, c *LiveClient, name string, options map[string]string) {
	lsp, err := c.GetLogicalSwitchPort(ctx, name)
	if err != nil {
		t.Fatalf("get port %s: %v", name, err)
	}
	lsp.Options = options
	ops, err := c.client.Where(lsp).Update(lsp, &lsp.Options)
	if err == nil {
		err = c.transactOps(ctx, ops)
	}
	if err != nil {
		t.Fatalf("set options of %s: %v", name, err)
	}
}

// ExternalSwitchShared is the shared external switch name this package keeps.
const ExternalSwitchShared = externalSwitchShared

// VPCRouterName is the VPC router name this package keeps.
func VPCRouterName(vpcID string) string { return vpcRouterName(vpcID) }

// DetachRouterGroups removes every load balancer group from the named router,
// as a drift would.
func DetachRouterGroups(ctx context.Context, t interface{ Fatalf(string, ...any) }, c *LiveClient, name string) {
	var cur []nbdb.LogicalRouter
	if err := c.client.WhereCache(func(r *nbdb.LogicalRouter) bool { return r.Name == name }).List(ctx, &cur); err != nil || len(cur) != 1 {
		t.Fatalf("find router %s: %v", name, err)
	}
	lr := &cur[0]
	ops, err := c.client.Where(lr).Mutate(lr, model.Mutation{Field: &lr.LoadBalancerGroup, Mutator: ovsdb.MutateOperationDelete, Value: lr.LoadBalancerGroup})
	if err == nil {
		err = c.transactOps(ctx, ops)
	}
	if err != nil {
		t.Fatalf("detach groups of %s: %v", name, err)
	}
}

// DetachSwitchACLs removes every ACL from the named switch, as a drift would.
func DetachSwitchACLs(ctx context.Context, t interface{ Fatalf(string, ...any) }, c *LiveClient, name string) {
	var cur []nbdb.LogicalSwitch
	if err := c.client.WhereCache(func(r *nbdb.LogicalSwitch) bool { return r.Name == name }).List(ctx, &cur); err != nil || len(cur) != 1 {
		t.Fatalf("find switch %s: %v", name, err)
	}
	ls := &cur[0]
	ops, err := c.client.Where(ls).Mutate(ls, model.Mutation{Field: &ls.ACLs, Mutator: ovsdb.MutateOperationDelete, Value: ls.ACLs})
	if err == nil {
		err = c.transactOps(ctx, ops)
	}
	if err != nil {
		t.Fatalf("detach ACLs of %s: %v", name, err)
	}
}
