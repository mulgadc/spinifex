//test:in-package — the policy cases drive the elected writer through the
//package ovnCreateHarness and the lab helpers of the drift write cases.

package elbv2

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// policyIP is the address of the one target that the policy cases use, in
// the plan's backend subnet.
func (l *nlbLab) policyIP() string { return l.h.plan().backends[targetID(1)] }

// policyBackend is the one target tuple that the policy cases use.
func (l *nlbLab) policyBackend() string { return l.policyIP() + ":8080" }

// policyLab is the target ENI's port and its security group's port group,
// which already holds an ordinary default-deny ACL and the ordinary ARP allow.
type policyLab struct {
	eni, group, pg  string
	port, base, arp string
}

// ordinaryARPIngress is the to-lport ARP allow that every security group's
// port group carries above its default deny.
func ordinaryARPIngress(t *testing.T, pg string) ovn.ACLSpec {
	t.Helper()
	for _, a := range policy.InfrastructureACLs(pg) {
		if a.Direction == "to-lport" && a.Priority == policy.ACLPriorityAllowARP {
			return a
		}
	}
	t.Fatalf("no to-lport ARP allow in the infrastructure ACLs of %s", pg)
	return ovn.ACLSpec{}
}

// seedPolicy seeds the policy parents of the one admitted target of c, with a
// target group rule that references the load balancer's selected group at the
// registered port.
func (l *nlbLab) seedPolicy(c *reconcile.NLBCandidate) policyLab {
	l.h.t.Helper()
	require.Len(l.h.t, c.Targets, 1)
	require.NotEmpty(l.h.t, c.SecurityGroups)
	return l.seedPolicyWith(c, c.SecurityGroups[0], c.Targets[0].Port)
}

// seedPolicyWith adds the projected primary ENI's port of the admitted target,
// and a target group in c's VPC with its port group and a TCP rule at port from
// the members of source (no rule when source is empty).
func (l *nlbLab) seedPolicyWith(c *reconcile.NLBCandidate, source string, port int64) policyLab {
	t := l.h.t
	t.Helper()
	require.Len(t, c.Targets, 1)
	n, err := l.h.instance.NamedInstance(t.Context(), c.AccountID, c.Targets[0].InstanceID)
	require.NoError(t, err)
	require.NotNil(t, n)
	require.NotEmpty(t, n.PrimaryInterfaceID)
	require.Equal(t, l.topo.TargetSubnetID, n.SubnetID, "the admitted target is in the target subnet")
	pl := policyLab{eni: n.PrimaryInterfaceID, group: l.h.group(c.AccountID, c.VpcID, "nlbfx-target-"+randomHex(t, 8))}
	if source != "" {
		l.h.allowFrom(c.AccountID, pl.group, source, port)
	}
	pl.pg = topology.SecurityGroupPortGroup(pl.group)
	l.policy = pl
	target := l.rawRows("Logical_Switch", "name", l.target)
	require.Len(t, target, 1)
	targetUUID := target[0]["_uuid"].(ovsdb.UUID).GoUUID

	ops := l.create(&ovn.NLBACL{UUID: "base", Direction: "to-lport", Priority: 900, Match: "outport == @" + pl.pg, Action: "drop",
		ExternalIDs: map[string]string{"owner": l.control}})
	addr := "0a:00:00:00:51:21 " + l.policyIP()
	ops = append(ops, l.create(&nbdb.LogicalSwitchPort{UUID: "eni", Name: topology.Port(pl.eni),
		Addresses: []string{addr}, PortSecurity: []string{addr},
		ExternalIDs: map[string]string{"spinifex:eni_id": pl.eni, "spinifex:subnet_id": n.SubnetID, "spinifex:vpc_id": c.VpcID,
			"owner": l.control}})...)
	arp := ordinaryARPIngress(t, pl.pg)
	ops = append(ops, ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "ACL", UUIDName: "arp", Row: ovsdb.Row{
		"direction": arp.Direction, "priority": arp.Priority, "match": arp.Match, "action": arp.Action, "name": arp.Name,
		"external_ids": ovsdb.OvsMap{GoMap: map[any]any{"owner": l.control}}}})
	ops = append(ops, l.create(&nbdb.PortGroup{UUID: "pg", Name: pl.pg, Ports: []string{"eni"}, ACLs: []string{"base", "arp"},
		ExternalIDs: map[string]string{"owner": l.control}})...)
	sw := &ovn.NLBSwitch{UUID: targetUUID}
	m, err := l.raw.Where(sw).Mutate(sw, model.Mutation{Field: &sw.Ports, Mutator: ovsdb.MutateOperationInsert, Value: []string{"eni"}})
	require.NoError(t, err)
	res := l.must(append(ops, m...)...)
	pl.base, pl.port, pl.arp = res[0].UUID.GoUUID, res[1].UUID.GoUUID, res[2].UUID.GoUUID
	return pl
}

// policyInput is the fixed policy evidence of the sealed candidate c, which
// policyEvidence must find.
func (l *nlbLab) policyInput(c *reconcile.NLBCandidate, pl policyLab) *reconcile.NLBPolicyInput {
	in, err := l.policyEvidence(l.h.t.Context(), c, pl)
	require.NoError(l.h.t, err)
	return in
}

// policyEvidence is the policy evidence of c. It refuses unless the target's
// projected primary ENI is in c's target subnet and the target group in c's VPC
// has a TCP rule at the registered port from the selected load balancer group.
func (l *nlbLab) policyEvidence(ctx context.Context, c *reconcile.NLBCandidate, pl policyLab) (*reconcile.NLBPolicyInput, error) {
	if len(c.Targets) != 1 || len(c.SecurityGroups) == 0 {
		return nil, fmt.Errorf("policy evidence: %d targets and %d load balancer groups", len(c.Targets), len(c.SecurityGroups))
	}
	target, selected := c.Targets[0], c.SecurityGroups[0]
	n, err := l.h.instance.NamedInstance(ctx, c.AccountID, target.InstanceID)
	switch {
	case err != nil:
		return nil, fmt.Errorf("policy evidence: read %s: %w", target.InstanceID, err)
	case n == nil || !n.Running() || n.Deleting:
		return nil, fmt.Errorf("policy evidence: %s is not a running instance", target.InstanceID)
	case n.PrimaryInterfaceID == "":
		return nil, fmt.Errorf("policy evidence: %s has no primary ENI", target.InstanceID)
	case n.VpcID != c.VpcID || n.SubnetID != l.topo.TargetSubnetID:
		return nil, fmt.Errorf("policy evidence: primary ENI %s is not in target subnet %s", n.PrimaryInterfaceID, l.topo.TargetSubnetID)
	}
	nlb, err := l.h.securityGroup(ctx, c.AccountID, selected)
	if err != nil {
		return nil, fmt.Errorf("policy evidence: read %s: %w", selected, err)
	}
	if nlb == nil || nlb.GroupId != selected || nlb.VpcId != c.VpcID {
		return nil, fmt.Errorf("policy evidence: load balancer group %s is not in %s", selected, c.VpcID)
	}
	group, err := l.h.securityGroup(ctx, c.AccountID, pl.group)
	if err != nil {
		return nil, fmt.Errorf("policy evidence: read %s: %w", pl.group, err)
	}
	if group == nil || group.GroupId != pl.group || group.VpcId != c.VpcID {
		return nil, fmt.Errorf("policy evidence: target group %s is not in %s", pl.group, c.VpcID)
	}
	if !slices.ContainsFunc(group.IngressRules, func(r ec2vpc.SGRule) bool {
		return r.IpProtocol == "tcp" && r.SourceSG == selected && r.FromPort <= target.Port && target.Port <= r.ToPort
	}) {
		return nil, fmt.Errorf("policy evidence: target group %s has no TCP rule from %s at port %d", pl.group, selected, target.Port)
	}
	return &reconcile.NLBPolicyInput{
		AccountID: c.AccountID, VpcID: c.VpcID, SubnetID: c.SubnetID, VIP: c.VIP,
		AllocationToken: c.AllocationToken, ListenerArn: c.ListenerArn, OwnerRevision: c.OwnerRevision, Digest: c.Digest,
		ListenerSource: netip.MustParsePrefix("10.81.0.0/16"),
		NLBGroup:       selected,
		TargetGroup:    group.GroupId,
		TargetENI:      n.PrimaryInterfaceID,
		Outbound:       netip.MustParsePrefix(l.policyIP() + "/32"),
		OutboundPort:   target.Port,
		Label:          1,
	}, nil
}

// oneTarget deregisters the second fixture target and returns the sealed
// candidate with the one target that the policy authorizes.
func (h *ovnCreateHarness) oneTarget(p projected, src *fixtureNLBSource) *reconcile.NLBCandidate {
	require.NoError(h.t, h.deregister(p.tgArn, tuple(targetID(2), 9000)))
	c, err := src.NLBCandidate(h.t.Context())
	require.NoError(h.t, err)
	require.NotNil(h.t, c)
	require.Equal(h.t, []reconcile.NLBTarget{{InstanceID: targetID(1), Port: 8080}}, c.Targets)
	return c
}

// ports returns the target ENI's port and the tenant router's target subnet
// port as the server holds them.
func (l *nlbLab) ports(pl policyLab) []ovsdb.Row {
	eni := l.rawRows("Logical_Switch_Port", "name", topology.Port(pl.eni))
	ret := l.rawRows("Logical_Router_Port", "name", topology.SubnetRouterPort(l.topo.TargetSubnetID))
	require.Len(l.h.t, eni, 1)
	require.Len(l.h.t, ret, 1)
	return append(eni, ret...)
}

func (l *nlbLab) group(r *ovn.NLBWriter, pl policyLab) nbdb.PortGroup {
	groups, err := r.ReadPortGroups(l.h.t.Context(), pl.pg)
	require.NoError(l.h.t, err)
	require.Len(l.h.t, groups, 1)
	return groups[0]
}

// requireClosedVIP asserts that the VIP has no route on the tenant router and
// no proxy ARP entry on the mapped subnet's router port.
func (l *nlbLab) requireClosedVIP(c *reconcile.NLBCandidate) {
	t := l.h.t
	t.Helper()
	tenant := l.rawRows("Logical_Router", "name", l.tenant)
	require.Len(t, tenant, 1)
	for _, id := range rawSet(tenant[0]["static_routes"]) {
		route := l.rawRows("Logical_Router_Static_Route", "_uuid", id)
		require.Len(t, route, 1)
		assert.NotContains(t, []any{c.VIP, c.VIP + "/32"}, route[0]["ip_prefix"], "no exact VIP route on the tenant router")
	}
	mapped := l.rawRows("Logical_Switch_Port", "name", l.mapped)
	require.Len(t, mapped, 1)
	assert.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"router-port": "rtr-" + c.SubnetID, "arp_proxy": "10.81.1.77"}},
		mapped[0]["options"], "the VIP is not in the mapped router port's proxy ARP entry")
}

// requirePolicy asserts the installed policy of c and that the VIP is closed.
func (l *nlbLab) requirePolicy(r *ovn.NLBWriter, s labState, c *reconcile.NLBCandidate, pl policyLab) {
	l.h.t.Helper()
	l.requirePolicyRows(r, s, c, pl)
	l.requireClosedVIP(c)
}

// requirePolicyRows asserts the installed policy of c: the transit drop and
// listener allow on the transit switch only, the labelled service ingress in
// the target's port group, the reply mark on the target switch and the return
// policy on the tenant router, each tagged and each referenced once.
func (l *nlbLab) requirePolicyRows(r *ovn.NLBWriter, s labState, c *reconcile.NLBCandidate, pl policyLab) {
	t := l.h.t
	t.Helper()
	tags := map[string]string{"spinifex:nlb_scope": l.scope, "spinifex:nlb_allocation": c.AllocationToken}
	g := s.Graph
	require.Len(t, g.ACLs, 3)
	require.Len(t, g.QoS, 1)
	require.Len(t, g.Policies, 1)
	tenant := fmt.Sprintf(`inport == "lsp-%s-ten" && ip4.dst == %s`, l.scope, c.VIP)
	none := map[string]string{}
	want := map[string]ovn.NLBACL{
		"drop": {Direction: "from-lport", Priority: 1000, Match: tenant, Action: "drop", Tier: 0, Options: none, ExternalIDs: tags},
		"allow": {Direction: "from-lport", Priority: 1100, Action: "allow", Tier: 0, Options: none, ExternalIDs: tags,
			Match: tenant + " && ip4.src == 10.81.0.0/16 && tcp && tcp.dst == 80"},
		"allow-related": {Direction: "to-lport", Priority: 1000, Action: "allow-related", Label: 1, Tier: 0, Options: none, ExternalIDs: tags,
			Match: fmt.Sprintf(`outport == @%s && inport == "lsp-%s-tgt" && ip4.dst == %s && tcp && tcp.dst == 8080`, pl.pg, l.scope, l.policyIP())},
	}
	got := map[string]ovn.NLBACL{}
	for _, a := range g.ACLs {
		got[a.Action] = a
		a.UUID = ""
		assert.Equal(t, want[a.Action], a, "the %s rule", a.Action)
	}
	require.Len(t, got, 3)
	require.Len(t, g.Switches, 1)
	assert.ElementsMatch(t, []string{got["drop"].UUID, got["allow"].UUID}, g.Switches[0].ACLs, "the transit switch holds only its two rules")
	group := l.group(r, pl)
	assert.Contains(t, group.ACLs, got["allow-related"].UUID)
	assert.Contains(t, group.ACLs, pl.base, "the ordinary default deny stays")
	assert.Contains(t, group.ACLs, pl.arp, "the ordinary ARP allow stays")
	assert.Equal(t, []string{pl.port}, group.Ports, "the group membership is unchanged")

	mark := g.QoS[0]
	assert.Equal(t, ovn.NLBQoS{UUID: mark.UUID, Direction: "from-lport", Priority: 100, Action: map[string]int{"mark": 1},
		Bandwidth: map[string]int{}, ExternalIDs: tags,
		Match: fmt.Sprintf(`inport == "port-%s" && ct.est && ct.rpl && ct_label.label == 1`, pl.eni)}, mark)
	require.Len(t, s.Target, 1)
	assert.Contains(t, s.Target[0].QoSRules, mark.UUID)

	ret := g.Policies[0]
	assert.Equal(t, nbdb.LogicalRouterPolicy{UUID: ret.UUID, Priority: 100, Action: "reroute", Nexthops: []string{"169.254.250.2"}, Options: map[string]string{},
		ExternalIDs: tags, Match: fmt.Sprintf(`inport == "rtr-%s" && pkt.mark == 1`, l.topo.TargetSubnetID)}, ret)
	require.Len(t, s.Tenant, 1)
	assert.Contains(t, s.Tenant[0].Policies, ret.UUID)
}

// The first elected pass closes the topology and installs its policy in one
// transaction, the VIP stays closed, and the next pass submits nothing.
func TestOVNFixtureDriftPolicy_FirstPassInstallsThePolicy(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	lab.requireClosedVIP(c)
	rx := lab.receiver()
	w, a := h.policyLoop(src, rx, lab.policyInput(c, pl))

	a.trigger <- struct{}{}
	first := w.await(t, intentDeadline, "the first elected pass")
	require.NoError(t, first.err)
	assert.Equal(t, 1, rx.applied(), "one transaction realizes the topology and the policy")
	written := lab.requireWritten(rx.NLBWriter, c, first.grant, lab.policyBackend())
	lab.requirePolicy(rx.NLBWriter, written, c, pl)
	assert.Equal(t, []string{written.Graph.Policies[0].UUID}, written.Tenant[0].Policies, "the tenant router gains only the return policy")
	assert.Equal(t, []string{written.Graph.QoS[0].UUID}, written.Target[0].QoSRules, "the target switch gains only the reply mark")
	acls := lab.group(rx.NLBWriter, pl).ACLs
	assert.Len(t, acls, 3, "the group gains only the service ingress")
	assert.Subset(t, acls, []string{pl.base, pl.arp}, "the group keeps the deny and the ARP allow")

	a.trigger <- struct{}{}
	again := w.await(t, nextPassDeadline, "the converged pass")
	require.NoError(t, again.err)
	assert.Equal(t, 1, rx.applied(), "the converged pass submits nothing")
	assert.Equal(t, written, lab.state(rx.NLBWriter))
	a.stop()
}

// A later pass with the policy adopts the topology an earlier pass closed:
// it adds only the policy and keeps every topology row.
func TestOVNFixtureDriftPolicy_AdoptsTheClosedTopology(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)

	plain := lab.receiver()
	w0, a0 := h.writerLoop(src, plain)
	a0.trigger <- struct{}{}
	res0 := w0.await(t, intentDeadline, "the pass without the policy")
	require.NoError(t, res0.err)
	a0.stop()
	closed := lab.requireWritten(plain.NLBWriter, c, res0.grant, lab.policyBackend())
	require.True(t, closed.Graph.PolicyEmpty())
	require.Empty(t, closed.Graph.Switches[0].ACLs)

	rx := lab.receiver()
	w, a := h.policyLoop(src, rx, lab.policyInput(c, pl))
	a.trigger <- struct{}{}
	res := w.await(t, nextPassDeadline, "the pass with the policy")
	require.NoError(t, res.err)
	assert.Equal(t, 1, rx.applied())
	got := lab.requireWritten(rx.NLBWriter, c, res.grant, lab.policyBackend())
	lab.requirePolicy(rx.NLBWriter, got, c, pl)
	assert.Equal(t, closed.Graph.SwitchPorts, got.Graph.SwitchPorts, "the topology rows are adopted")
	assert.Equal(t, closed.Graph.RouterPorts, got.Graph.RouterPorts)
	assert.Equal(t, closed.Graph.Gateways, got.Graph.Gateways)
	assert.Equal(t, closed.Graph.StaticRoutes, got.Graph.StaticRoutes)
	assert.Equal(t, closed.Graph.Switches[0].UUID, got.Graph.Switches[0].UUID)
	assert.Equal(t, closed.Graph.Switches[0].Ports, got.Graph.Switches[0].Ports)
	assert.Equal(t, closed.Routers[0].Ports, got.Routers[0].Ports)
	assert.Equal(t, closed.LBs[0].UUID, got.LBs[0].UUID)
	a.stop()
}

// A policy input without the exact outbound permission to the one target is
// refused before any receiver read, so nothing changes and the VIP stays closed.
func TestOVNFixtureDriftPolicy_RefusesWithoutTheExactOutboundPermission(t *testing.T) {
	for name, edit := range map[string]func(*reconcile.NLBPolicyInput){
		"another address": func(in *reconcile.NLBPolicyInput) { in.Outbound = netip.MustParsePrefix("10.81.1.22/32") },
		"another port":    func(in *reconcile.NLBPolicyInput) { in.OutboundPort = 9000 },
		"a wider prefix":  func(in *reconcile.NLBPolicyInput) { in.Outbound = netip.MustParsePrefix("10.81.1.0/24") },
		"no permission":   func(in *reconcile.NLBPolicyInput) { in.Outbound, in.OutboundPort = netip.Prefix{}, 0 },
	} {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			lab := newNLBLab(h)
			p, src, _ := h.writeFixture()
			c := h.oneTarget(p, src)
			lab.seed(c)
			pl := lab.seedPolicy(c)
			seeded := lab.state(lab.connect())
			group := lab.group(lab.connect(), pl)
			in := lab.policyInput(c, pl)
			edit(in)
			rx := lab.receiver()
			w, a := h.policyLoop(src, rx, in)
			a.trigger <- struct{}{}
			res := w.await(t, intentDeadline, "the refused pass")
			require.ErrorIs(t, res.err, reconcile.ErrNLBEvidence)
			assert.ErrorContains(t, res.err, "outbound permission")
			assert.Zero(t, rx.applied())
			assert.Equal(t, seeded, lab.state(rx.NLBWriter), "the witness, parents, scoped rows and control rows are unchanged")
			assert.True(t, seeded.Graph.Empty())
			assert.Equal(t, group, lab.group(rx.NLBWriter, pl))
			lab.requireClosedVIP(c)
			a.stop()
		})
	}
}

// The policy evidence binds the admitted target's primary ENI and a target group
// rule from the selected load balancer group at the registered port. A refusal
// changes nothing, and the exact evidence adds no source-address allow.
func TestOVNFixtureDriftPolicy_EvidenceBindsTheAdmittedENIAndGroupReference(t *testing.T) {
	type tc struct {
		seed func(h *ovnCreateHarness, lab *nlbLab, c *reconcile.NLBCandidate) policyLab
		want string
	}
	plain := func(edit func(h *ovnCreateHarness, pl *policyLab)) func(*ovnCreateHarness, *nlbLab, *reconcile.NLBCandidate) policyLab {
		return func(h *ovnCreateHarness, lab *nlbLab, c *reconcile.NLBCandidate) policyLab {
			pl := lab.seedPolicy(c)
			edit(h, &pl)
			return pl
		}
	}
	nic := func(h *ovnCreateHarness, f func(v *vm.VM)) func(*ovnCreateHarness, *policyLab) {
		return func(h *ovnCreateHarness, _ *policyLab) { h.instance.set(targetID(1), f) }
	}
	cases := map[string]tc{
		"exact evidence": {plain(func(*ovnCreateHarness, *policyLab) {}), ""},
		"no group reference": {func(_ *ovnCreateHarness, lab *nlbLab, c *reconcile.NLBCandidate) policyLab {
			return lab.seedPolicyWith(c, "", c.Targets[0].Port)
		}, "has no TCP rule from"},
		"reference to another group": {func(h *ovnCreateHarness, lab *nlbLab, c *reconcile.NLBCandidate) policyLab {
			require.NotContains(t, c.SecurityGroups, h.groups[1])
			return lab.seedPolicyWith(c, h.groups[1], c.Targets[0].Port)
		}, "has no TCP rule from"},
		"rule at another port than the registered port": {func(_ *ovnCreateHarness, lab *nlbLab, c *reconcile.NLBCandidate) policyLab {
			return lab.seedPolicyWith(c, c.SecurityGroups[0], 9000)
		}, "at port 8080"},
		"target group of another VPC":     {plain(func(h *ovnCreateHarness, pl *policyLab) { pl.group = h.foreignVPCGroup }), "is not in"},
		"target group of another account": {plain(func(h *ovnCreateHarness, pl *policyLab) { pl.group = h.otherGroup }), "is not in"},
		"no primary ENI":                  {plain(nic(nil, func(v *vm.VM) { v.ENIId = "" })), "has no primary ENI"},
		"primary ENI in another subnet": {plain(func(h *ovnCreateHarness, pl *policyLab) {
			h.instance.set(targetID(1), func(v *vm.VM) { v.Instance.NetworkInterfaces[0].SubnetId = aws.String(h.subnet2ID) })
		}), "is not in target subnet"},
		"another primary ENI": {plain(func(h *ovnCreateHarness, pl *policyLab) {
			other := fmt.Sprintf("eni-%s%08x", h.eniRun, 77)
			h.instance.set(targetID(1), func(v *vm.VM) {
				v.ENIId = other
				v.Instance.NetworkInterfaces[0].NetworkInterfaceId = aws.String(other)
			})
		}), ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			lab := newNLBLab(h)
			p, src, _ := h.writeFixture()
			c := h.oneTarget(p, src)
			lab.seed(c)
			pl := tc.seed(h, lab, c)
			seeded := lab.content(t.Context())

			in, err := lab.policyEvidence(t.Context(), c, pl)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				assert.Nil(t, in)
				assert.Empty(t, lab.content(t.Context()).changes(seeded), "the refused evidence changes nothing")
				lab.requireClosedVIP(c)
				return
			}
			require.NoError(t, err)
			rx := lab.receiver()
			w, a := h.policyLoop(src, rx, in)
			defer a.stop()
			a.trigger <- struct{}{}
			res := w.await(t, intentDeadline, "the pass with the evidence")
			if name == "another primary ENI" {
				require.ErrorIs(t, res.err, reconcile.ErrNLBEvidence)
				assert.ErrorContains(t, res.err, "no single port of target ENI")
				assert.Zero(t, rx.applied())
				assert.Empty(t, lab.content(t.Context()).changes(seeded), "the refused pass changes nothing")
				lab.requireClosedVIP(c)
				return
			}
			require.NoError(t, res.err)
			assert.Equal(t, pl.eni, in.TargetENI, "the evidence names the admitted target's primary ENI")
			n, err := h.instance.NamedInstance(t.Context(), c.AccountID, targetID(1))
			require.NoError(t, err)
			assert.Equal(t, n.PrimaryInterfaceID, in.TargetENI)
			written := lab.requireWritten(rx.NLBWriter, c, res.grant, lab.policyBackend())
			lab.requirePolicy(rx.NLBWriter, written, c, pl)
			var ingress []string
			for _, a := range written.Graph.ACLs {
				if a.Action == "allow-related" {
					ingress = append(ingress, a.UUID)
				}
			}
			require.Len(t, ingress, 1)
			assert.ElementsMatch(t, []string{pl.base, pl.arp, ingress[0]}, lab.group(rx.NLBWriter, pl).ACLs,
				"the group reference adds no source-address allow beside the service ingress")
		})
	}
}

// A shared policy parent changes after A prepared its write. The receiver
// refuses the whole transaction and names the row, and only the change stays.
// The retry installs the policy beside it, or refuses a target port that no
// longer holds the backend address.
func TestOVNFixtureDriftPolicy_SharedPolicyChangeAbortsTheWrite(t *testing.T) {
	for parent, guard := range map[string]string{
		"target port group":           "target port group",
		"target switch reply marks":   "target switch",
		"tenant router policies":      "tenant router",
		"target port backend address": "target port",
		"tenant return port networks": "tenant return port",
	} {
		t.Run(parent, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			lab := newNLBLab(h)
			p, src, _ := h.writeFixture()
			c := h.oneTarget(p, src)
			lab.seed(c)
			pl := lab.seedPolicy(c)
			seeded := lab.state(lab.connect())

			rxA := lab.receiver()
			rxA.holdApply = true
			wA, a := h.policyLoop(src, rxA, lab.policyInput(c, pl))
			a.trigger <- struct{}{}
			awaitClosed(t, rxA.reached, "A's submission")

			owner := map[string]string{"owner": lab.control}
			var ops []ovsdb.Operation
			switch parent {
			case "target port group":
				ops = lab.create(&ovn.NLBACL{UUID: "edit", Direction: "to-lport", Priority: 1000, Action: "allow-related",
					Match: "outport == @" + pl.pg + " && ip4.src == 10.81.2.0/24", ExternalIDs: owner})
				row := &nbdb.PortGroup{UUID: lab.group(lab.connect(), pl).UUID}
				m, err := lab.raw.Where(row).Mutate(row, model.Mutation{Field: &row.ACLs, Mutator: ovsdb.MutateOperationInsert, Value: []string{"edit"}})
				require.NoError(t, err)
				ops = append(ops, m...)
			case "target switch reply marks":
				ops = lab.create(&ovn.NLBQoS{UUID: "edit", Direction: "from-lport", Priority: 50, Match: "ip4", Action: map[string]int{"dscp": 10},
					ExternalIDs: owner})
				row := &ovn.NLBSwitch{UUID: seeded.Target[0].UUID}
				m, err := lab.raw.Where(row).Mutate(row, model.Mutation{Field: &row.QoSRules, Mutator: ovsdb.MutateOperationInsert, Value: []string{"edit"}})
				require.NoError(t, err)
				ops = append(ops, m...)
			case "target port backend address":
				row := &nbdb.LogicalSwitchPort{UUID: pl.port, Addresses: []string{"0a:00:00:00:51:21 10.81.1.99"}}
				m, err := lab.raw.Where(row).Update(row, &row.Addresses)
				require.NoError(t, err)
				ops = m
			case "tenant return port networks":
				row := &nbdb.LogicalRouterPort{UUID: lab.ports(pl)[1]["_uuid"].(ovsdb.UUID).GoUUID, Networks: []string{"10.81.1.1/24", "10.81.9.1/24"}}
				m, err := lab.raw.Where(row).Update(row, &row.Networks)
				require.NoError(t, err)
				ops = m
			default:
				ops = lab.create(&nbdb.LogicalRouterPolicy{UUID: "edit", Priority: 50, Match: "ip4.src == 10.81.2.0/24", Action: "allow",
					ExternalIDs: owner})
				row := &ovn.NLBRouter{UUID: seeded.Tenant[0].UUID}
				m, err := lab.raw.Where(row).Mutate(row, model.Mutation{Field: &row.Policies, Mutator: ovsdb.MutateOperationInsert, Value: []string{"edit"}})
				require.NoError(t, err)
				ops = append(ops, m...)
			}
			unchanged := lab.ports(pl)
			lab.must(ops...)
			edited := lab.state(rxA.NLBWriter)
			editedGroup := lab.group(rxA.NLBWriter, pl)
			editedPorts := lab.ports(pl)
			if guard == "target port" || guard == "tenant return port" {
				require.NotEqual(t, unchanged, editedPorts, "the edit is in place")
				assert.Equal(t, seeded, edited, "the edit leaves every reference set unchanged")
			}

			close(rxA.resume)
			resA := wA.await(t, intentDeadline, "A's held write")
			require.ErrorIs(t, resA.err, ovn.ErrNLBParentChanged)
			assert.True(t, strings.HasSuffix(resA.err.Error(), ": "+guard), "the refusal names the %s: %v", guard, resA.err)
			for _, other := range []error{ovn.ErrNLBStaleAuthority, ovn.ErrNLBEffectDrift, ovn.ErrNLBNameTaken, ovn.ErrNLBWriteUnknown} {
				require.NotErrorIs(t, resA.err, other)
			}
			assert.Equal(t, edited, lab.state(rxA.NLBWriter), "the refused write changed nothing")
			assert.Equal(t, editedGroup, lab.group(rxA.NLBWriter, pl))
			assert.Equal(t, editedPorts, lab.ports(pl), "only the independent edit stays")
			assert.True(t, edited.Graph.Empty(), "no scoped topology or policy row exists")
			lab.requireClosedVIP(c)

			if parent == "target port backend address" {
				retry := wA.await(t, nextPassDeadline, "A's retry after the incomplete pass")
				require.ErrorIs(t, retry.err, reconcile.ErrNLBEvidence)
				assert.ErrorContains(t, retry.err, "does not hold the backend address")
				assert.Equal(t, 1, rxA.applied(), "the retry submits nothing")
				assert.Equal(t, edited, lab.state(rxA.NLBWriter))
				lab.requireClosedVIP(c)
				a.stop()
				return
			}

			retry := wA.await(t, nextPassDeadline, "A's retry after the incomplete pass")
			require.NoError(t, retry.err)
			assert.Equal(t, 2, rxA.applied())
			written := lab.requireWritten(rxA.NLBWriter, c, retry.grant, lab.policyBackend())
			lab.requirePolicy(rxA.NLBWriter, written, c, pl)
			assert.Subset(t, lab.group(rxA.NLBWriter, pl).ACLs, editedGroup.ACLs, "the group keeps its rules")
			assert.Subset(t, written.Target[0].QoSRules, edited.Target[0].QoSRules, "the target switch keeps its reply marks")
			assert.Subset(t, written.Tenant[0].Policies, edited.Tenant[0].Policies, "the tenant router keeps its policies")
			a.stop()
		})
	}
}

// A policy input prepared for another allocation of the same VIP, or for an
// earlier sealed snapshot of the listener, is refused before the receiver is
// read, so nothing changes and the VIP stays closed.
func TestOVNFixtureDriftPolicy_RefusesAStalePolicy(t *testing.T) {
	for _, name := range []string{"a reused VIP address", "a later owner revision"} {
		t.Run(name, func(t *testing.T) {
			h := newOVNCreateHarness(t)
			lab := newNLBLab(h)
			p, src, _ := h.writeFixture()
			c := h.oneTarget(p, src)
			lab.seed(c)
			pl := lab.seedPolicy(c)
			in := lab.policyInput(c, pl)
			want := "another allocation"
			if name == "a reused VIP address" {
				in.AllocationToken += "-reused"
			} else {
				require.NoError(t, h.deregister(p.tgArn, tuple(targetID(1), 8080)))
				later, err := src.NLBCandidate(t.Context())
				require.NoError(t, err)
				require.NotNil(t, later)
				require.Greater(t, later.OwnerRevision, c.OwnerRevision)
				require.Equal(t, c.AllocationToken, later.AllocationToken)
				want = fmt.Sprintf("is for owner revision %d", c.OwnerRevision)
			}
			seeded := lab.state(lab.connect())
			group, ports := lab.group(lab.connect(), pl), lab.ports(pl)
			rx := lab.receiver()
			w, a := h.policyLoop(src, rx, in)
			a.trigger <- struct{}{}
			res := w.await(t, intentDeadline, "the refused pass")
			require.ErrorIs(t, res.err, reconcile.ErrNLBEvidence)
			assert.ErrorContains(t, res.err, want)
			rx.mu.Lock()
			reads := rx.reads
			rx.mu.Unlock()
			assert.Zero(t, reads, "the service router is not read")
			assert.Zero(t, rx.applied())
			assert.Equal(t, seeded, lab.state(rx.NLBWriter))
			assert.Equal(t, group, lab.group(rx.NLBWriter, pl))
			assert.Equal(t, ports, lab.ports(pl))
			lab.requireClosedVIP(c)
			a.stop()
		})
	}
}

// A load balancer whose VIP is in one subnet reaches targets in another
// subnet of the same VPC: the policy selects the backend subnet's switch,
// ENI and router port, and the mapped subnet's rows stay as seeded.
func TestOVNFixtureDriftPolicy_DistinctBackendSubnet(t *testing.T) {
	h := newOVNCreateHarness(t)
	h.backendSubnet = h.subnet2ID
	lab := newNLBLab(h)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	require.Equal(t, h.subnetID, c.SubnetID, "the VIP is from the mapped subnet")
	require.True(t, netip.MustParsePrefix("10.81.1.0/24").Contains(netip.MustParseAddr(c.VIP)), "VIP %s", c.VIP)
	require.Equal(t, h.subnet2ID, lab.topo.TargetSubnetID, "the targets are in the backend subnet")
	require.NotEqual(t, lab.mapped, topology.SubnetSwitchRouterPort(lab.topo.TargetSubnetID))
	in := lab.policyInput(c, pl)
	t.Logf("fixture inputs: vpc=%s mapped_subnet=%s (10.81.1.0/24) backend_subnet=%s (10.81.2.0/24) vip=%s backend=%s target_eni=%s target_group=%s nlb_group=%s label=%d",
		c.VpcID, c.SubnetID, lab.topo.TargetSubnetID, c.VIP, lab.policyBackend(), in.TargetENI, in.TargetGroup, in.NLBGroup, in.Label)
	t.Logf("fixture topology: transit_tenant=%s transit_service=%s target_leg=%s gateway_chassis=%s return_prefixes=%v",
		lab.topo.TransitTenant, lab.topo.TransitService, lab.topo.TargetLeg, lab.topo.GatewayChassis, lab.topo.ReturnPrefixes)

	mappedBefore := lab.rawRows("Logical_Switch", "name", topology.SubnetSwitch(c.SubnetID))
	mappedPortsBefore := lab.rawRows("Logical_Switch_Port", "name", lab.mapped)
	require.Len(t, mappedBefore, 1)
	rx := lab.receiver()
	w, a := h.policyLoop(src, rx, in)
	a.trigger <- struct{}{}
	first := w.await(t, intentDeadline, "the first elected pass")
	require.NoError(t, first.err)
	assert.Equal(t, 1, rx.applied(), "one transaction realizes the topology and the policy")
	written := lab.requireWritten(rx.NLBWriter, c, first.grant, lab.policyBackend())
	lab.requirePolicy(rx.NLBWriter, written, c, pl)

	assert.Equal(t, topology.SubnetSwitch(h.subnet2ID), written.Target[0].Name, "the backend subnet's switch holds the target leg and the mark")
	eni := lab.rawRows("Logical_Switch_Port", "name", topology.Port(pl.eni))
	require.Len(t, eni, 1)
	assert.Equal(t, h.subnet2ID, eni[0]["external_ids"].(ovsdb.OvsMap).GoMap["spinifex:subnet_id"])
	assert.Equal(t, fmt.Sprintf(`inport == "rtr-%s" && pkt.mark == 1`, h.subnet2ID), written.Graph.Policies[0].Match)
	backendLSP := lab.rawRows("Logical_Switch_Port", "name", topology.SubnetSwitchRouterPort(h.subnet2ID))
	require.Len(t, backendLSP, 1)
	assert.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"router-port": "rtr-" + h.subnet2ID}}, backendLSP[0]["options"], "no proxy ARP entry on the backend subnet")
	mappedAfter := lab.rawRows("Logical_Switch", "name", topology.SubnetSwitch(c.SubnetID))
	require.Len(t, mappedAfter, 1)
	assert.Equal(t, mappedBefore[0]["ports"], mappedAfter[0]["ports"], "the mapped subnet's switch gains no port")
	assert.Equal(t, mappedBefore[0]["acls"], mappedAfter[0]["acls"])
	assert.Equal(t, mappedBefore[0]["qos_rules"], mappedAfter[0]["qos_rules"])
	assert.Equal(t, mappedPortsBefore, lab.rawRows("Logical_Switch_Port", "name", lab.mapped), "the mapped router port is unchanged")

	for _, x := range written.Graph.ACLs {
		t.Logf("installed ACL: direction=%s priority=%d action=%s label=%d match=%s", x.Direction, x.Priority, x.Action, x.Label, x.Match)
	}
	for _, x := range written.Graph.QoS {
		t.Logf("installed QoS on %s: direction=%s priority=%d action=%v match=%s", written.Target[0].Name, x.Direction, x.Priority, x.Action, x.Match)
	}
	for _, x := range written.Graph.Policies {
		t.Logf("installed tenant policy on %s: priority=%d action=%s nexthops=%v match=%s", lab.tenant, x.Priority, x.Action, x.Nexthops, x.Match)
	}
	for _, x := range written.Graph.RouterPorts {
		t.Logf("installed router port: name=%s networks=%v gateway_chassis=%d", x.Name, x.Networks, len(x.GatewayChassis))
	}
	for _, x := range written.Graph.StaticRoutes {
		t.Logf("installed service route: prefix=%s nexthop=%s", x.IPPrefix, x.Nexthop)
	}
	t.Logf("installed LB vips: %v", written.LBs[0].Vips)

	a.trigger <- struct{}{}
	again := w.await(t, nextPassDeadline, "the converged pass")
	require.NoError(t, again.err)
	assert.Equal(t, 1, rx.applied(), "the converged pass submits nothing")
	assert.Equal(t, written, lab.state(rx.NLBWriter))
	a.stop()
}
