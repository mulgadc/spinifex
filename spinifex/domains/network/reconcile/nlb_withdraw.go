package reconcile

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
)

// nlbStateUnpublished marks a retained router whose VIP route and responder
// were removed after its owner was marked for deletion.
const nlbStateUnpublished = "unpublished"

// NLBWithdrawal is the mapping of one sealed owner marked for deletion at its
// marked owner revision, with the VIP allocation it still holds.
type NLBWithdrawal struct {
	AccountID       string
	Region          string
	LoadBalancerID  string
	VpcID           string
	SubnetID        string
	OwnerRevision   uint64
	AllocationToken string
	VIP             string
}

func (wd NLBWithdrawal) validate() error {
	vip, err := netip.ParseAddr(wd.VIP)
	switch {
	case wd.AccountID == "" || wd.LoadBalancerID == "" || wd.VpcID == "" || wd.SubnetID == "" || wd.AllocationToken == "":
		return fmt.Errorf("%w: withdrawal does not name its mapping and allocation", ErrNLBEvidence)
	case wd.OwnerRevision == 0:
		return fmt.Errorf("%w: withdrawal has no marked owner revision", ErrNLBEvidence)
	case err != nil || !vip.Is4() || vip.String() != wd.VIP:
		return fmt.Errorf("%w: withdrawal VIP %q is not one IPv4 address", ErrNLBEvidence, wd.VIP)
	}
	return nil
}

// candidate gives the mapping fields of wd, which name its scope and VIP route.
func (wd NLBWithdrawal) candidate() NLBCandidate {
	return NLBCandidate{AccountID: wd.AccountID, Region: wd.Region, LoadBalancerID: wd.LoadBalancerID,
		VpcID: wd.VpcID, SubnetID: wd.SubnetID, OwnerRevision: wd.OwnerRevision,
		AllocationToken: wd.AllocationToken, VIP: wd.VIP}
}

// NLBWithdrawalSource reads the marked owner a stage is configured for. nil
// with no error is an owner that is not marked or holds no VIP; an error
// leaves the stage incomplete.
type NLBWithdrawalSource interface {
	NLBWithdrawal(ctx context.Context) (*NLBWithdrawal, error)
}

// NLBUnpublisher closes the VIP of wd under grant and, under a later grant,
// retires the closed mapping. recheck reads the
// withdrawal and confirms the grant again; it is called after the unpublisher
// prepares and before it submits or accepts an earlier unpublish.
type NLBUnpublisher interface {
	UnpublishNLB(ctx context.Context, wd NLBWithdrawal, grant NLBGrant, recheck func(context.Context) error) error
}

var _ NLBUnpublisher = (*GuardedNLBWriter)(nil)

// withdrawNLB samples the marked owner once and confirms the pass acquisition
// before the unpublisher prepares; the recheck compares an exact new sample.
func (r *reconciler) withdrawNLB(ctx context.Context, auth *passAuthority, res *passResult) {
	if r.nlb.Withdrawals == nil || r.nlb.Unpublisher == nil {
		return
	}
	first, err := r.nlb.Withdrawals.NLBWithdrawal(ctx)
	if err != nil {
		res.fail(classNLB, "withdrawal", err)
		return
	}
	if first == nil {
		return
	}
	marked := *first
	if err := auth.confirm(ctx); err != nil {
		res.fail(classNLB, marked.LoadBalancerID, fmt.Errorf("confirm pass acquisition: %w", err))
		return
	}
	recheck := func(ctx context.Context) error {
		again, err := r.nlb.Withdrawals.NLBWithdrawal(ctx)
		if err != nil {
			return err
		}
		if again == nil || *again != marked {
			return errNLBChanged
		}
		return auth.confirm(ctx)
	}
	grant := NLBGrant{Token: auth.token, Stream: auth.stream}
	if err := r.nlb.Unpublisher.UnpublishNLB(ctx, marked, grant, recheck); err != nil {
		res.fail(classNLB, marked.LoadBalancerID, err)
	}
}

// UnpublishNLB removes the owned VIP route and the VIP's responder of the
// marked mapping and stamps the router unpublished at the marked revision. It
// keeps the load balancer, the topology, the policy and the reservation. An
// earlier unpublish is accepted under its own grant; a newer grant retires the
// owned graph, and a withdrawn router is accepted when nothing owned remains.
// It reads no target and needs no policy input.
func (w *GuardedNLBWriter) UnpublishNLB(ctx context.Context, wd NLBWithdrawal, grant NLBGrant, recheck func(context.Context) error) error {
	if err := w.Topology.validateServiceTransit(); err != nil {
		return err
	}
	if err := wd.validate(); err != nil {
		return err
	}
	c := wd.candidate()
	scope := nlbScope(c)
	routers, err := w.Receiver.ReadRouters(ctx, scope)
	if err != nil {
		return fmt.Errorf("read service router: %w", err)
	}
	if len(routers) != 1 {
		return fmt.Errorf("%w: %d service routers named %s", ErrNLBEvidence, len(routers), scope)
	}
	router := routers[0]
	prior, err := parseRouterStamp(router.ExternalIDs)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", ErrNLBEvidence, err)
	case prior.scope != scope || prior.allocation != wd.AllocationToken:
		return fmt.Errorf("%w: service router belongs to another mapping or allocation", ErrNLBEvidence)
	case !grant.Stream.Matches(prior.stream):
		return fmt.Errorf("%w: service router records another sync stream", ErrNLBEvidence)
	}
	owned, err := w.Receiver.ReadLoadBalancers(ctx, nlbKeyScope, scope)
	if err != nil {
		return fmt.Errorf("read owned load balancers: %w", err)
	}
	current, err := ownedAttachment(router, owned)
	if err != nil {
		return err
	}
	// A deleted load balancer row also clears its weak router reference, so a
	// router with no load balancer must hold no service port or return route.
	if current == nil && (len(router.Ports) != 0 || len(router.StaticRoutes) != 0) {
		return fmt.Errorf("%w: service router keeps ports or routes with no owned load balancer", ErrNLBEvidence)
	}
	tenant, err := w.readTenant(ctx, wd.VpcID)
	if err != nil {
		return err
	}
	graph, err := w.Receiver.ReadGraph(ctx, nlbKeyScope, scope)
	if err != nil {
		return fmt.Errorf("read owned topology: %w", err)
	}
	graph, vipRoutes := splitVIPRoutes(graph)
	want := w.vipRoute(scope, c)
	pub, err := w.readPublication(ctx, c, tenant, want, vipRoutes)
	if err != nil {
		return err
	}
	if pub.responder && pub.route == nil {
		return fmt.Errorf("%w: VIP responder remains with no owned route", ErrNLBEvidence)
	}
	if current != nil && current.ExternalIDs[nlbKeyDigest] == "" {
		return fmt.Errorf("%w: attached load balancer has no digest", ErrNLBEvidence)
	}

	e := nlbRetirement{scope: scope, c: c, router: router, prior: prior, current: current, owned: owned, tenant: tenant,
		graph: graph, vip: vipRoutes, pub: pub}
	switch prior.state {
	case nlbStateUnpublished:
		if grant.Token.Holder == prior.holder && grant.Token.Generation == prior.generation {
			return adoptUnpublished(ctx, prior, router, wd, pub, recheck)
		}
		return w.retireUnpublished(ctx, e, wd, grant, recheck)
	case nlbStateWithdrawn:
		return replayWithdrawn(ctx, e, wd, grant, recheck)
	case "":
	default:
		return fmt.Errorf("%w: service router state %q is not known", ErrNLBEvidence, prior.state)
	}
	switch {
	case prior.seed():
		if current != nil {
			return fmt.Errorf("%w: unwritten service router already holds a load balancer", ErrNLBEvidence)
		}
		if !pub.closed() {
			return fmt.Errorf("%w: unwritten service router has a published VIP", ErrNLBEvidence)
		}
	case prior.realized():
		if current == nil {
			return fmt.Errorf("%w: written service router has no complete owned load balancer", ErrNLBEvidence)
		}
		if prior.revision > wd.OwnerRevision {
			return fmt.Errorf("%w: owner revision %d is older than %d", ErrNLBOlder, wd.OwnerRevision, prior.revision)
		}
		if prior.revision == wd.OwnerRevision {
			return fmt.Errorf("%w: marked owner revision %d was realized live", ErrNLBEvidence, wd.OwnerRevision)
		}
	default:
		return fmt.Errorf("%w: service router stamp is partial", ErrNLBEvidence)
	}
	if grant.Token.Generation <= prior.generation {
		return fmt.Errorf("%w: grant %d is not newer than %d", ErrNLBOlder, grant.Token.Generation, prior.generation)
	}
	u := ovn.NLBUnpublish{
		Router:           router,
		Stamp:            nlbUnpublishedStamp(scope, wd, grant),
		Current:          current,
		Prefix:           want.IPPrefix,
		TenantRouter:     tenant,
		MappedSwitch:     pub.sw,
		MappedPort:       pub.port,
		MappedRouterPort: pub.router,
		Route:            pub.route,
	}
	if err := recheck(ctx); err != nil {
		return fmt.Errorf("recheck before the unpublish: %w", err)
	}
	if err := w.Receiver.Unpublish(ctx, u); err != nil {
		return fmt.Errorf("guarded VIP unpublish: %w", err)
	}
	return nil
}

// ownedAttachment gives the owned load balancer when the router holds exactly
// it, nil when the router holds none and none is owned, or why neither holds.
func ownedAttachment(router ovn.NLBRouter, owned []ovn.NLBLoadBalancer) (*ovn.NLBLoadBalancer, error) {
	switch {
	case len(owned) > 1:
		return nil, fmt.Errorf("%w: %d load balancers carry the mapping scope", ErrNLBEvidence, len(owned))
	case len(owned) == 0 && len(router.LoadBalancer) == 0:
		return nil, nil
	case len(owned) == 1 && slices.Equal(router.LoadBalancer, []string{owned[0].UUID}):
		lb := owned[0]
		lb.Vips, lb.ExternalIDs = maps.Clone(lb.Vips), maps.Clone(lb.ExternalIDs)
		return &lb, nil
	}
	return nil, fmt.Errorf("%w: service router does not hold exactly the owned load balancer", ErrNLBEvidence)
}

// adoptUnpublished accepts an earlier unpublish of wd at its exact marked
// revision under the recorded grant when the VIP is closed. A newer grant
// retires the mapping instead.
func adoptUnpublished(ctx context.Context, prior routerStamp, router ovn.NLBRouter, wd NLBWithdrawal, pub nlbPublication,
	recheck func(context.Context) error) error {
	switch {
	case !prior.realized():
		return fmt.Errorf("%w: unpublished service router stamp is partial", ErrNLBEvidence)
	case prior.revision != wd.OwnerRevision:
		return fmt.Errorf("%w: service router was unpublished at owner revision %d, not %d", ErrNLBEvidence, prior.revision, wd.OwnerRevision)
	case !pub.closed():
		return fmt.Errorf("%w: unpublished service router has a published VIP", ErrNLBEvidence)
	case len(router.LoadBalancerGroup) != 0:
		return fmt.Errorf("%w: unpublished service router holds a load balancer group", ErrNLBEvidence)
	}
	if err := recheck(ctx); err != nil {
		return fmt.Errorf("recheck before accepting the unpublish: %w", err)
	}
	return nil
}

func nlbUnpublishedStamp(scope string, wd NLBWithdrawal, grant NLBGrant) map[string]string {
	s := nlbStamp(scope, wd.AllocationToken, wd.OwnerRevision, grant.Token, grant.Stream)
	s[nlbKeyState] = nlbStateUnpublished
	return s
}
