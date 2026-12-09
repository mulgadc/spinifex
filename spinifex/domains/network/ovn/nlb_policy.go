package ovn

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// NLBSwitch is the guarded writer's view of a Logical_Switch. The transit
// switch is owned, and the target switch is a shared parent.
type NLBSwitch struct {
	UUID     string   `ovsdb:"_uuid"`
	Name     string   `ovsdb:"name"`
	Ports    []string `ovsdb:"ports"`
	ACLs     []string `ovsdb:"acls"`
	QoSRules []string `ovsdb:"qos_rules"`
	// LoadBalancer is a weak reference; deleting a load balancer clears it.
	LoadBalancer []string          `ovsdb:"load_balancer"`
	ExternalIDs  map[string]string `ovsdb:"external_ids"`
}

// NLBACL is the guarded writer's view of an ACL, with the label that a
// stateful allow commits to the connection, and the tier and options that
// change where and how the ACL applies.
type NLBACL struct {
	UUID        string            `ovsdb:"_uuid"`
	Direction   string            `ovsdb:"direction"`
	Priority    int               `ovsdb:"priority"`
	Match       string            `ovsdb:"match"`
	Action      string            `ovsdb:"action"`
	Label       int               `ovsdb:"label"`
	Tier        int               `ovsdb:"tier"`
	Options     map[string]string `ovsdb:"options"`
	ExternalIDs map[string]string `ovsdb:"external_ids"`
}

// NLBQoS is the guarded writer's view of a QoS rule, with the bandwidth
// limit that polices the packets it matches.
type NLBQoS struct {
	UUID        string            `ovsdb:"_uuid"`
	Priority    int               `ovsdb:"priority"`
	Direction   string            `ovsdb:"direction"`
	Match       string            `ovsdb:"match"`
	Action      map[string]int    `ovsdb:"action"`
	Bandwidth   map[string]int    `ovsdb:"bandwidth"`
	ExternalIDs map[string]string `ovsdb:"external_ids"`
}

// NLBPolicy is the policy of one mapping's closed path. Rows carry no UUIDs;
// Apply creates them and attaches each one to its parent.
type NLBPolicy struct {
	// TransitACLs are the transit switch's VIP default drop and listener allow.
	TransitACLs []NLBACL
	// TargetACL admits the service port's traffic on the target's port group.
	TargetACL NLBACL
	// Mark turns the target's labelled replies into a packet mark on the target switch.
	Mark NLBQoS
	// Return reroutes marked replies on the tenant router to the service router.
	Return nbdb.LogicalRouterPolicy
}

func cloneNLBSwitch(s NLBSwitch) *NLBSwitch {
	return &NLBSwitch{UUID: s.UUID, Name: s.Name, Ports: slices.Clone(s.Ports), ACLs: slices.Clone(s.ACLs),
		QoSRules: slices.Clone(s.QoSRules), LoadBalancer: slices.Clone(s.LoadBalancer), ExternalIDs: maps.Clone(s.ExternalIDs)}
}

// policyOps compiles the policy rows and the exact element inserts that attach
// them. transit is the transit switch's named UUID when the same transaction
// creates it, and the guarded row as read otherwise.
func (w *NLBWriter) policyOps(p NLBPolicy, tenant *NLBRouter, target *NLBSwitch, group *nbdb.PortGroup,
	transit *NLBSwitch, created bool) (ops []ovsdb.Operation, transitACLs []string, err error) {
	if len(p.TransitACLs) == 0 {
		return nil, nil, errors.New("ovn: NLB policy has no transit rule")
	}
	n := 0
	create := func(m model.Model) error {
		c, err := w.client.Create(m)
		if err != nil {
			return fmt.Errorf("NLB policy insert: %w", err)
		}
		ops = append(ops, c...)
		return nil
	}
	named := func(kind string) string {
		n++
		return fmt.Sprintf("nlb_%s_%d", kind, n)
	}
	for _, a := range p.TransitACLs {
		a.UUID = named("transit_acl")
		if err := create(&a); err != nil {
			return nil, nil, err
		}
		transitACLs = append(transitACLs, a.UUID)
	}
	acl := p.TargetACL
	acl.UUID = named("target_acl")
	qos := p.Mark
	qos.UUID = named("qos")
	route := p.Return
	route.UUID = named("policy")
	for _, m := range []model.Model{&acl, &qos, &route} {
		if err := create(m); err != nil {
			return nil, nil, err
		}
	}

	type attach struct {
		row model.Model
		m   model.Mutation
	}
	pg := &nbdb.PortGroup{UUID: group.UUID}
	sw := &NLBSwitch{UUID: target.UUID}
	ten := &NLBRouter{UUID: tenant.UUID}
	inserts := []attach{
		{pg, model.Mutation{Field: &pg.ACLs, Mutator: ovsdb.MutateOperationInsert, Value: []string{acl.UUID}}},
		{sw, model.Mutation{Field: &sw.QoSRules, Mutator: ovsdb.MutateOperationInsert, Value: []string{qos.UUID}}},
		{ten, model.Mutation{Field: &ten.Policies, Mutator: ovsdb.MutateOperationInsert, Value: []string{route.UUID}}},
	}
	if !created {
		ts := &NLBSwitch{UUID: transit.UUID}
		inserts = append(inserts, attach{ts, model.Mutation{Field: &ts.ACLs, Mutator: ovsdb.MutateOperationInsert, Value: transitACLs}})
	}
	for _, a := range inserts {
		m, err := w.client.Where(a.row).Mutate(a.row, a.m)
		if err != nil {
			return nil, nil, fmt.Errorf("NLB policy attach: %w", err)
		}
		ops = append(ops, m...)
	}
	return ops, transitACLs, nil
}
