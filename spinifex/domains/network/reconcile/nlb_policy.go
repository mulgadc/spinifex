package reconcile

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// Identity key of an ordinary ENI port.
const keyENIID = "spinifex:eni_id"

// NLBPolicyInput is the explicit policy evidence of one sealed snapshot of the
// selected mapping. It names the mapping, allocation, listener, owner revision
// and digest it was prepared for, the listener's one IPv4 source prefix, the
// NLB security group that the target's group references, the target ENI, the
// NLB's outbound permission to the target and the label of the target's replies.
type NLBPolicyInput struct {
	AccountID       string
	VpcID           string
	SubnetID        string
	VIP             string
	AllocationToken string
	ListenerArn     string
	OwnerRevision   uint64
	Digest          string
	ListenerSource  netip.Prefix
	NLBGroup        string
	TargetGroup     string
	TargetENI       string
	Outbound        netip.Prefix
	OutboundPort    int64
	Label           int
}

// validate ties the input to the sealed snapshot c. The outbound permission is
// one IPv4 /32 and port, and must be exactly the admitted target's address and
// port when c has one.
func (in NLBPolicyInput) validate(c NLBCandidate, backends map[string]string) error {
	switch {
	case in.AccountID != c.AccountID || in.VpcID != c.VpcID || in.SubnetID != c.SubnetID || in.VIP != c.VIP:
		return fmt.Errorf("%w: policy input belongs to another mapping", ErrNLBEvidence)
	case in.AllocationToken != c.AllocationToken:
		return fmt.Errorf("%w: policy input belongs to another allocation of the VIP", ErrNLBEvidence)
	case in.ListenerArn != c.ListenerArn || in.OwnerRevision != c.OwnerRevision || in.Digest != c.Digest:
		return fmt.Errorf("%w: policy input is for owner revision %d, candidate is at %d", ErrNLBEvidence, in.OwnerRevision, c.OwnerRevision)
	case !slices.Contains(c.SecurityGroups, in.NLBGroup):
		return fmt.Errorf("%w: policy input group %q is not a load balancer security group", ErrNLBEvidence, in.NLBGroup)
	case in.TargetGroup == "" || in.TargetENI == "":
		return fmt.Errorf("%w: policy input has no target group or target ENI", ErrNLBEvidence)
	case !in.ListenerSource.IsValid() || !in.ListenerSource.Addr().Is4() || in.ListenerSource != in.ListenerSource.Masked():
		return fmt.Errorf("%w: listener source must be one IPv4 network", ErrNLBEvidence)
	case in.Label < 1 || in.Label > math.MaxUint32:
		return fmt.Errorf("%w: reply label %d is out of range", ErrNLBEvidence, in.Label)
	case len(c.Targets) > 1:
		return fmt.Errorf("%w: policy covers one target, candidate has %d", ErrNLBEvidence, len(c.Targets))
	case !in.Outbound.IsValid() || !in.Outbound.Addr().Is4() || in.Outbound.Bits() != 32 || in.OutboundPort < 1 || in.OutboundPort > 65535:
		return fmt.Errorf("%w: no load balancer outbound permission to one IPv4 address and port", ErrNLBEvidence)
	}
	if vip, err := netip.ParseAddr(c.VIP); err != nil || !vip.Is4() {
		return fmt.Errorf("%w: VIP %q is not an IPv4 address", ErrNLBEvidence, c.VIP)
	}
	if len(c.Targets) == 0 {
		return nil
	}
	t := c.Targets[0]
	backend, err := netip.ParseAddr(backends[t.InstanceID])
	if err != nil || !backend.Is4() {
		return fmt.Errorf("%w: no IPv4 backend address for %s", ErrNLBEvidence, t.InstanceID)
	}
	if in.Outbound != netip.PrefixFrom(backend, 32) || in.OutboundPort != t.Port {
		return fmt.Errorf("%w: no exact load balancer outbound permission to %s port %d", ErrNLBEvidence, backend, t.Port)
	}
	return nil
}

// servicePolicy gives the policy rows of c. The backend tuple is the outbound
// permission, so the rows stay the same while the target set is empty.
func (w *GuardedNLBWriter) servicePolicy(scope string, c NLBCandidate) ovn.NLBPolicy {
	return topology.NLBServicePolicy(topology.NLBPolicySpec{
		Scope:          scope,
		Tags:           map[string]string{nlbKeyScope: scope, nlbKeyAllocation: c.AllocationToken},
		VIP:            netip.MustParseAddr(c.VIP),
		ListenerPort:   c.ListenerPort,
		Source:         w.Policy.ListenerSource,
		Backend:        w.Policy.Outbound.Addr(),
		BackendPort:    w.Policy.OutboundPort,
		TargetGroup:    topology.SecurityGroupPortGroup(w.Policy.TargetGroup),
		TargetPort:     topology.Port(w.Policy.TargetENI),
		TargetSubnetID: w.Topology.TargetSubnetID,
		ServiceTransit: w.Topology.TransitService.Addr(),
		Label:          w.Policy.Label,
	})
}

// readPolicyParents reads the target's port group and port, and refuses a port
// that is not the target ENI's one enabled port on the target switch and in the
// group. It then reads the tenant router's port that the return policy names.
func (w *GuardedNLBWriter) readPolicyParents(ctx context.Context, c NLBCandidate, p *nlbParents) error {
	name := topology.SecurityGroupPortGroup(w.Policy.TargetGroup)
	groups, err := w.Receiver.ReadPortGroups(ctx, name)
	if err != nil {
		return fmt.Errorf("read target port group: %w", err)
	}
	if len(groups) != 1 {
		return fmt.Errorf("%w: %d port groups named %s", ErrNLBEvidence, len(groups), name)
	}
	ports, err := w.Receiver.ReadSwitchPorts(ctx, topology.Port(w.Policy.TargetENI))
	if err != nil {
		return fmt.Errorf("read target port: %w", err)
	}
	if len(ports) != 1 {
		return fmt.Errorf("%w: no single port of target ENI %s", ErrNLBEvidence, w.Policy.TargetENI)
	}
	port, backend := ports[0], w.Policy.Outbound.Addr().String()
	ids := port.ExternalIDs
	switch {
	case ids[keyENIID] != w.Policy.TargetENI || ids[keyVPCID] != c.VpcID || ids[keySubnetID] != w.Topology.TargetSubnetID:
		return fmt.Errorf("%w: target port identity differs", ErrNLBEvidence)
	case !slices.Contains(p.target.Ports, port.UUID):
		return fmt.Errorf("%w: target port is not on the target switch", ErrNLBEvidence)
	case !slices.Contains(groups[0].Ports, port.UUID):
		return fmt.Errorf("%w: target port is not in the target port group", ErrNLBEvidence)
	case !slices.ContainsFunc(port.Addresses, func(a string) bool { return slices.Contains(strings.Fields(a), backend) }):
		return fmt.Errorf("%w: target port does not hold the backend address", ErrNLBEvidence)
	case !portEnabled(port):
		return fmt.Errorf("%w: target port is disabled", ErrNLBEvidence)
	}
	ret, err := w.readReturnPort(ctx, c, p.tenant)
	if err != nil {
		return err
	}
	p.group, p.port, p.ret = groups[0], port, ret
	return nil
}

// readReturnPort reads the ordinary router port of the target subnet and
// refuses one that is not an attachment of the tenant router.
func (w *GuardedNLBWriter) readReturnPort(ctx context.Context, c NLBCandidate, tenant ovn.NLBRouter) (nbdb.LogicalRouterPort, error) {
	subnet := w.Topology.TargetSubnetID
	name := topology.SubnetRouterPort(subnet)
	ports, err := w.Receiver.ReadRouterPorts(ctx, name)
	if err != nil {
		return nbdb.LogicalRouterPort{}, fmt.Errorf("read tenant return port: %w", err)
	}
	if len(ports) != 1 {
		return nbdb.LogicalRouterPort{}, fmt.Errorf("%w: %d router ports named %s", ErrNLBEvidence, len(ports), name)
	}
	ret := ports[0]
	switch {
	case ret.ExternalIDs[keySubnetID] != subnet || ret.ExternalIDs[keyVPCID] != c.VpcID:
		return nbdb.LogicalRouterPort{}, fmt.Errorf("%w: tenant return port identity differs", ErrNLBEvidence)
	case !slices.Contains(tenant.Ports, ret.UUID):
		return nbdb.LogicalRouterPort{}, fmt.Errorf("%w: tenant return port is not on the tenant router", ErrNLBEvidence)
	}
	return ret, nil
}

// policyPresent reports whether want is exactly realized: true when every row
// and attachment matches, false when no policy row exists. transit is the
// realized transit switch, or nil when the topology is absent.
func policyPresent(want ovn.NLBPolicy, g ovn.NLBGraph, p nlbParents, transit *ovn.NLBSwitch) (bool, error) {
	if g.PolicyEmpty() && (transit == nil || len(transit.ACLs) == 0) {
		return false, nil
	}
	if err := policyExact(want, g, p, transit); err != nil {
		return false, fmt.Errorf("%w: owned policy is partial or differs: %w", ErrNLBEvidence, err)
	}
	return true, nil
}

func policyExact(want ovn.NLBPolicy, g ovn.NLBGraph, p nlbParents, transit *ovn.NLBSwitch) error {
	if transit == nil {
		return fmt.Errorf("policy rows exist without the topology")
	}
	if len(g.ACLs) != len(want.TransitACLs)+1 {
		return fmt.Errorf("%d ACLs, want %d", len(g.ACLs), len(want.TransitACLs)+1)
	}
	find := func(w ovn.NLBACL) (string, error) {
		i := slices.IndexFunc(g.ACLs, func(a ovn.NLBACL) bool {
			return a.Direction == w.Direction && a.Priority == w.Priority && a.Match == w.Match &&
				a.Action == w.Action && a.Label == w.Label && a.Tier == w.Tier && maps.Equal(a.Options, w.Options) &&
				maps.Equal(a.ExternalIDs, w.ExternalIDs)
		})
		if i < 0 {
			return "", fmt.Errorf("ACL %q differs", w.Match)
		}
		return g.ACLs[i].UUID, nil
	}
	var transitACLs []string
	for _, w := range want.TransitACLs {
		id, err := find(w)
		if err != nil {
			return err
		}
		transitACLs = append(transitACLs, id)
	}
	if !sameSet(transit.ACLs, transitACLs) {
		return fmt.Errorf("transit switch ACLs differ")
	}
	id, err := find(want.TargetACL)
	if err != nil {
		return err
	}
	if !slices.Contains(p.group.ACLs, id) {
		return fmt.Errorf("target port group does not hold the service ingress")
	}

	if len(g.QoS) != 1 {
		return fmt.Errorf("%d QoS rules, want 1", len(g.QoS))
	}
	q, wq := g.QoS[0], want.Mark
	if q.Direction != wq.Direction || q.Priority != wq.Priority || q.Match != wq.Match ||
		!maps.Equal(q.Action, wq.Action) || !maps.Equal(q.Bandwidth, wq.Bandwidth) || !maps.Equal(q.ExternalIDs, wq.ExternalIDs) {
		return fmt.Errorf("reply mark differs")
	}
	if !slices.Contains(p.target.QoSRules, q.UUID) {
		return fmt.Errorf("target switch does not hold the reply mark")
	}

	if len(g.Policies) != 1 {
		return fmt.Errorf("%d router policies, want 1", len(g.Policies))
	}
	r, wr := g.Policies[0], want.Return
	if r.Priority != wr.Priority || r.Match != wr.Match || r.Action != wr.Action || r.Nexthop != nil ||
		!slices.Equal(r.Nexthops, wr.Nexthops) || len(r.Options) != 0 || !maps.Equal(r.ExternalIDs, wr.ExternalIDs) {
		return fmt.Errorf("return policy differs")
	}
	if !slices.Contains(p.tenant.Policies, r.UUID) {
		return fmt.Errorf("tenant router does not hold the return policy")
	}
	return nil
}
