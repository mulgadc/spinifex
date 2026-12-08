package reconcile

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
)

// nlbRetirement is the evidence that UnpublishNLB read for one marked
// mapping, which a retirement or a withdrawn replay checks again.
type nlbRetirement struct {
	scope   string
	c       NLBCandidate
	router  ovn.NLBRouter
	prior   routerStamp
	current *ovn.NLBLoadBalancer
	owned   []ovn.NLBLoadBalancer
	tenant  ovn.NLBRouter
	graph   ovn.NLBGraph
	vip     []nbdb.LogicalRouterStaticRoute
	pub     nlbPublication
}

// retireUnpublished removes the owned graph of an unpublished mapping at its
// exact marked revision under a newer grant, and stamps the router withdrawn.
// It keeps the router, the VIP reservation and the closed mapped attachment.
func (w *GuardedNLBWriter) retireUnpublished(ctx context.Context, e nlbRetirement, wd NLBWithdrawal, grant NLBGrant,
	recheck func(context.Context) error) error {
	switch {
	case !e.prior.realized():
		return fmt.Errorf("%w: unpublished service router stamp is partial", ErrNLBEvidence)
	case e.prior.revision != wd.OwnerRevision:
		return fmt.Errorf("%w: service router was unpublished at owner revision %d, not %d", ErrNLBEvidence, e.prior.revision, wd.OwnerRevision)
	case grant.Token.Generation <= e.prior.generation:
		return fmt.Errorf("%w: grant %d is not newer than %d", ErrNLBOlder, grant.Token.Generation, e.prior.generation)
	case !e.pub.closed() || len(e.vip) != 0:
		return fmt.Errorf("%w: unpublished service router has a published VIP", ErrNLBEvidence)
	case len(e.router.Policies) != 0:
		return fmt.Errorf("%w: service router holds a policy", ErrNLBEvidence)
	case len(e.router.LoadBalancerGroup) != 0:
		return fmt.Errorf("%w: service router holds a load balancer group", ErrNLBEvidence)
	}
	r := ovn.NLBRetire{
		Router:           e.router,
		Stamp:            nlbWithdrawnStamp(e.scope, wd, grant),
		Current:          e.current,
		LBTags:           map[string]string{nlbKeyScope: e.scope},
		Tags:             map[string]string{nlbKeyScope: e.scope, nlbKeyAllocation: wd.AllocationToken},
		Prefix:           w.vipRoute(e.scope, e.c).IPPrefix,
		TenantRouter:     e.tenant,
		MappedSwitch:     e.pub.sw,
		MappedPort:       e.pub.port,
		MappedRouterPort: e.pub.router,
	}
	switch {
	case e.graph.Empty() && e.current != nil:
		return fmt.Errorf("%w: owned load balancer remains with no owned topology", ErrNLBEvidence)
	case !e.graph.Empty():
		if e.current == nil {
			return fmt.Errorf("%w: owned topology remains with no owned load balancer", ErrNLBEvidence)
		}
		g, err := w.retireGraph(ctx, e)
		if err != nil {
			return err
		}
		r.Graph = g
	}
	if err := recheck(ctx); err != nil {
		return fmt.Errorf("recheck before the retirement: %w", err)
	}
	if err := w.Receiver.Retire(ctx, r); err != nil {
		return fmt.Errorf("guarded retirement: %w", err)
	}
	return nil
}

// replayWithdrawn accepts an earlier retirement of wd at its exact marked
// revision under the recorded or a newer grant. The VIP must be closed, and
// no owned row, attachment or scope-tagged load balancer may remain.
func replayWithdrawn(ctx context.Context, e nlbRetirement, wd NLBWithdrawal, grant NLBGrant, recheck func(context.Context) error) error {
	same := grant.Token.Holder == e.prior.holder && grant.Token.Generation == e.prior.generation
	r := e.router
	switch {
	case !e.prior.realized():
		return fmt.Errorf("%w: withdrawn service router stamp is partial", ErrNLBEvidence)
	case e.prior.revision != wd.OwnerRevision:
		return fmt.Errorf("%w: service router was withdrawn at owner revision %d, not %d", ErrNLBEvidence, e.prior.revision, wd.OwnerRevision)
	case !same && grant.Token.Generation <= e.prior.generation:
		return fmt.Errorf("%w: grant %d is not newer than %d", ErrNLBOlder, grant.Token.Generation, e.prior.generation)
	case len(e.owned) != 0:
		return fmt.Errorf("%w: a scope-tagged load balancer remains after the retirement", ErrNLBEvidence)
	case len(r.LoadBalancer)+len(r.LoadBalancerGroup)+len(r.Ports)+len(r.StaticRoutes)+len(r.Policies) != 0:
		return fmt.Errorf("%w: withdrawn service router keeps attachments", ErrNLBEvidence)
	case !e.graph.Empty() || len(e.vip) != 0:
		return fmt.Errorf("%w: owned rows remain after the retirement", ErrNLBEvidence)
	case !e.pub.closed():
		return fmt.Errorf("%w: withdrawn service router has a published VIP", ErrNLBEvidence)
	}
	if err := recheck(ctx); err != nil {
		return fmt.Errorf("recheck before accepting the retirement: %w", err)
	}
	return nil
}

// retireGraph binds the owned topology and policy to the shared parents that
// hold them. A target switch or port group that is gone is accepted only when
// none of its owned children remains.
func (w *GuardedNLBWriter) retireGraph(ctx context.Context, e nlbRetirement) (*ovn.NLBRetireGraph, error) {
	if err := w.Topology.validate(); err != nil {
		return nil, err
	}
	want := w.closedTopology(e.scope, e.c)
	subnet := w.Topology.TargetSubnetID
	switchName := topology.SubnetSwitch(subnet)
	switches, err := w.Receiver.ReadSwitches(ctx, switchName)
	if err != nil {
		return nil, fmt.Errorf("read target switch: %w", err)
	}
	p := nlbParents{tenant: e.tenant}
	switch {
	case len(switches) > 1:
		return nil, fmt.Errorf("%w: %d target switches named %s", ErrNLBEvidence, len(switches), switchName)
	case len(switches) == 1:
		if switches[0].ExternalIDs[keySubnetID] != subnet || switches[0].ExternalIDs[keyVPCID] != e.c.VpcID {
			return nil, fmt.Errorf("%w: target switch identity differs", ErrNLBEvidence)
		}
		p.target = switches[0]
	}
	if err := topologyExact(want, e.graph, e.router, p); err != nil {
		return nil, fmt.Errorf("%w: owned topology is partial or differs: %w", ErrNLBEvidence, err)
	}

	lsps, _ := byName(e.graph.SwitchPorts, func(r nbdb.LogicalSwitchPort) string { return r.Name })
	lrps, _ := byName(e.graph.RouterPorts, func(r nbdb.LogicalRouterPort) string { return r.Name })
	gws := map[string]*nbdb.GatewayChassis{}
	for i := range e.graph.Gateways {
		gws[e.graph.Gateways[i].UUID] = &e.graph.Gateways[i]
	}
	port := func(want ovn.NLBRouterPort) ovn.NLBRouterPort {
		got := ovn.NLBRouterPort{Port: lrps[want.Port.Name]}
		if len(got.Port.GatewayChassis) == 1 {
			got.Gateway = gws[got.Port.GatewayChassis[0]]
		}
		return got
	}
	g := &ovn.NLBRetireGraph{Transit: e.graph.Switches[0], TenantPort: port(want.TenantPort), Routes: e.graph.StaticRoutes,
		TargetSwitchName: switchName, TargetPort: want.TargetPort}
	for _, sp := range want.ServicePorts {
		g.ServicePorts = append(g.ServicePorts, port(sp))
	}
	for _, tp := range want.TransitPorts {
		g.TransitPorts = append(g.TransitPorts, lsps[tp.Name])
	}
	if p.target.UUID != "" {
		g.TargetSwitch, g.TargetPort = &p.target, lsps[want.TargetPort.Name]
	}
	if err := w.retirePolicy(ctx, e, g); err != nil {
		return nil, err
	}
	return g, nil
}

// retirePolicy binds the owned policy rows: the transit ACLs to the transit
// switch, the mark to the target switch, the target ACL to the port group it
// names and the return policy to the tenant router's target subnet port.
func (w *GuardedNLBWriter) retirePolicy(ctx context.Context, e nlbRetirement, g *ovn.NLBRetireGraph) error {
	gr := e.graph
	if len(g.Transit.ACLs) == 0 {
		if !gr.PolicyEmpty() {
			return fmt.Errorf("%w: policy rows exist without the transit ACLs", ErrNLBEvidence)
		}
		return nil
	}
	var others []ovn.NLBACL
	drops, allows := 0, 0
	for _, a := range gr.ACLs {
		if !slices.Contains(g.Transit.ACLs, a.UUID) {
			others = append(others, a)
			continue
		}
		g.TransitACLs = append(g.TransitACLs, a)
		switch {
		case a.Direction == "from-lport" && a.Priority == topology.NLBTransitDropPriority && a.Action == "drop":
			drops++
		case a.Direction == "from-lport" && a.Priority == topology.NLBTransitAllowPriority && a.Action == "allow":
			allows++
		}
	}
	switch {
	case len(g.TransitACLs) != len(g.Transit.ACLs):
		return fmt.Errorf("%w: transit switch holds an ACL outside the owned policy", ErrNLBEvidence)
	case len(g.TransitACLs) != 2 || drops != 1 || allows != 1:
		return fmt.Errorf("%w: transit ACLs are not the VIP drop and the listener allow", ErrNLBEvidence)
	case len(others) > 1 || len(gr.QoS) > 1 || len(gr.Policies) != 1:
		return fmt.Errorf("%w: owned policy is partial or differs", ErrNLBEvidence)
	}

	ret := gr.Policies[0]
	if !strings.HasPrefix(ret.Match, fmt.Sprintf("inport == %q ", topology.SubnetRouterPort(w.Topology.TargetSubnetID))) ||
		!slices.Contains(e.tenant.Policies, ret.UUID) {
		return fmt.Errorf("%w: return policy is not the tenant router's for the target subnet", ErrNLBEvidence)
	}
	g.Return = &ret

	switch {
	case g.TargetSwitch == nil && len(gr.QoS) != 0:
		return fmt.Errorf("%w: reply mark remains after its target switch is gone", ErrNLBEvidence)
	case g.TargetSwitch != nil && (len(gr.QoS) != 1 || !slices.Contains(g.TargetSwitch.QoSRules, gr.QoS[0].UUID)):
		return fmt.Errorf("%w: target switch does not hold the reply mark", ErrNLBEvidence)
	case g.TargetSwitch != nil:
		g.Mark = &gr.QoS[0]
	}

	// The retained ACL names its group, which the retirement detaches it from.
	// With no target ACL, nothing in the group changes and it is not read.
	if len(others) == 0 {
		if w.TargetGroup == "" {
			return fmt.Errorf("%w: target port group identity is unavailable", ErrNLBEvidence)
		}
		g.TargetGroupName = topology.SecurityGroupPortGroup(w.TargetGroup)
		return nil
	}
	g.TargetACL = &others[0]
	rest, ok := strings.CutPrefix(g.TargetACL.Match, "outport == @")
	name, _, _ := strings.Cut(rest, " ")
	if !ok || name == "" || (w.TargetGroup != "" && name != topology.SecurityGroupPortGroup(w.TargetGroup)) {
		return fmt.Errorf("%w: target ACL does not name the target port group", ErrNLBEvidence)
	}
	groups, err := w.Receiver.ReadPortGroups(ctx, name)
	if err != nil {
		return fmt.Errorf("read target port group: %w", err)
	}
	g.TargetGroupName = name
	switch {
	case len(groups) > 1:
		return fmt.Errorf("%w: %d port groups named %s", ErrNLBEvidence, len(groups), name)
	case len(groups) == 0:
		return fmt.Errorf("%w: target ACL remains after its port group is gone", ErrNLBEvidence)
	case !slices.Contains(groups[0].ACLs, g.TargetACL.UUID):
		return fmt.Errorf("%w: target port group does not hold the target ACL", ErrNLBEvidence)
	}
	g.TargetGroup = &groups[0]
	return nil
}

func nlbWithdrawnStamp(scope string, wd NLBWithdrawal, grant NLBGrant) map[string]string {
	s := nlbStamp(scope, wd.AllocationToken, wd.OwnerRevision, grant.Token, grant.Stream)
	s[nlbKeyState] = nlbStateWithdrawn
	return s
}
