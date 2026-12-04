package reconcile

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
)

// Keys of the service router stamp and of the owned load balancer.
const (
	nlbKeyScope           = "spinifex:nlb_scope"
	nlbKeyAllocation      = "spinifex:nlb_allocation"
	nlbKeyOwnerRevision   = "spinifex:nlb_owner_revision"
	nlbKeyGrantHolder     = "spinifex:nlb_grant_holder"
	nlbKeyGrantGeneration = "spinifex:nlb_grant_generation"
	nlbKeyStream          = "spinifex:nlb_sync_stream"
	nlbKeyStreamCreated   = "spinifex:nlb_sync_stream_created"
	nlbKeyState           = "spinifex:nlb_state"
	nlbKeyDigest          = "spinifex:nlb_digest"
)

// nlbStateWithdrawn marks a retained router whose effect was withdrawn.
const nlbStateWithdrawn = "withdrawn"

var (
	// ErrNLBEvidence: the service router or the owned load balancer is missing,
	// withdrawn, foreign or contradictory, so the stage writes nothing.
	ErrNLBEvidence = errors.New("reconcile: load balancer receiver evidence is missing or inconsistent")
	// ErrNLBOlder: the receiver records a newer grant or owner revision.
	ErrNLBOlder = errors.New("reconcile: load balancer receiver records newer authority")
)

// NLBGrant is the pass acquisition and the sync stream it is bound to.
type NLBGrant struct {
	Token  kvsync.Token
	Stream kvsync.StreamStamp
}

// NLBWriter realizes a candidate confirmed under grant. recheck reads the
// candidate and confirms the grant again; a writer calls it after it prepares
// and before it submits, and keeps its prepared state through the write.
type NLBWriter interface {
	WriteNLB(ctx context.Context, c NLBCandidate, grant NLBGrant, recheck func(context.Context) error) error
}

// NLBReceiver is the guarded Northbound connection that the writer reads and
// writes through.
type NLBReceiver interface {
	ReadRouters(ctx context.Context, name string) ([]ovn.NLBRouter, error)
	ReadSwitches(ctx context.Context, name string) ([]ovn.NLBSwitch, error)
	ReadLoadBalancers(ctx context.Context, key, value string) ([]ovn.NLBLoadBalancer, error)
	ReadGraph(ctx context.Context, key, value string) (ovn.NLBGraph, error)
	ReadSwitchPorts(ctx context.Context, name string) ([]nbdb.LogicalSwitchPort, error)
	ReadRouterPorts(ctx context.Context, name string) ([]nbdb.LogicalRouterPort, error)
	ReadPortGroups(ctx context.Context, name string) ([]nbdb.PortGroup, error)
	ReadStaticRoutes(ctx context.Context, prefix string) ([]nbdb.LogicalRouterStaticRoute, error)
	Apply(ctx context.Context, wr ovn.NLBWrite) (string, error)
	Unpublish(ctx context.Context, u ovn.NLBUnpublish) error
	Retire(ctx context.Context, r ovn.NLBRetire) error
}

var _ NLBReceiver = (*ovn.NLBWriter)(nil)

// GuardedNLBWriter writes one TCP load balancer on the mapping's isolated
// service router, closes the router's topology to the target switch and
// installs the path's policy when Policy is set. Without it the writer
// refuses any policy row. With Observed also set, it publishes the VIP once
// the observation names the installed policy. Backends gives each admitted
// instance its IPv4 address.
type GuardedNLBWriter struct {
	Receiver NLBReceiver
	Backends map[string]string
	Topology NLBTopologyInput
	Policy   *NLBPolicyInput
	Observed *NLBPolicyObservation
	// TargetGroup is the target's security group. A retirement needs it only
	// when the installed target ACL is gone and no longer names its group.
	TargetGroup string
}

var _ NLBWriter = (*GuardedNLBWriter)(nil)

// NLBServiceRouterSeed is the name and the initial stamp of the service
// router for c on stream: owner revision 0 and no writer grant.
func NLBServiceRouterSeed(c NLBCandidate, stream kvsync.StreamStamp) (string, map[string]string) {
	name := nlbScope(c)
	return name, nlbStamp(name, c.AllocationToken, 0, kvsync.Token{}, stream)
}

func nlbScope(c NLBCandidate) string {
	return topology.NLBServiceRouter(c.AccountID, c.VpcID, c.SubnetID, c.VIP)
}

func nlbStamp(scope, allocation string, revision uint64, tok kvsync.Token, stream kvsync.StreamStamp) map[string]string {
	return map[string]string{
		nlbKeyScope:           scope,
		nlbKeyAllocation:      allocation,
		nlbKeyOwnerRevision:   strconv.FormatUint(revision, 10),
		nlbKeyGrantHolder:     tok.Holder,
		nlbKeyGrantGeneration: strconv.FormatUint(tok.Generation, 10),
		nlbKeyStream:          stream.Stream,
		nlbKeyStreamCreated:   stream.Created.UTC().Format(time.RFC3339Nano),
	}
}

// routerStamp is the parsed stamp of a service router.
type routerStamp struct {
	scope, allocation, holder, state string
	revision, generation             uint64
	stream                           kvsync.StreamStamp
}

// seed reports an unwritten router: no owner revision and no grant holder.
func (s routerStamp) seed() bool {
	return s.revision == 0 && s.generation == 0 && s.holder == ""
}

// realized reports a router stamped by a write.
func (s routerStamp) realized() bool {
	return s.revision > 0 && s.generation > 0 && s.holder != ""
}

func parseRouterStamp(ids map[string]string) (routerStamp, error) {
	var s routerStamp
	var err error
	for _, k := range []string{nlbKeyScope, nlbKeyAllocation, nlbKeyOwnerRevision, nlbKeyGrantHolder,
		nlbKeyGrantGeneration, nlbKeyStream, nlbKeyStreamCreated} {
		if _, ok := ids[k]; !ok {
			return s, fmt.Errorf("router stamp has no %s", k)
		}
	}
	s.scope, s.allocation, s.holder, s.state = ids[nlbKeyScope], ids[nlbKeyAllocation], ids[nlbKeyGrantHolder], ids[nlbKeyState]
	if s.revision, err = strconv.ParseUint(ids[nlbKeyOwnerRevision], 10, 64); err != nil {
		return s, fmt.Errorf("router stamp owner revision: %w", err)
	}
	if s.generation, err = strconv.ParseUint(ids[nlbKeyGrantGeneration], 10, 64); err != nil {
		return s, fmt.Errorf("router stamp grant generation: %w", err)
	}
	s.stream.Stream = ids[nlbKeyStream]
	if s.stream.Created, err = time.Parse(time.RFC3339Nano, ids[nlbKeyStreamCreated]); err != nil {
		return s, fmt.Errorf("router stamp stream creation: %w", err)
	}
	return s, nil
}

// compile gives the load balancer for c: one IPv4 TCP VIP to every admitted
// target at its port, in target order, and no VIP when no target is admitted.
func (w *GuardedNLBWriter) compile(scope string, c NLBCandidate) (ovn.NLBLoadBalancer, error) {
	backends := make([]string, 0, len(c.Targets))
	for _, t := range c.Targets {
		ip, ok := w.Backends[t.InstanceID]
		if !ok {
			return ovn.NLBLoadBalancer{}, fmt.Errorf("%w: no backend address for %s", ErrNLBEvidence, t.InstanceID)
		}
		backends = append(backends, ip+":"+strconv.FormatInt(t.Port, 10))
	}
	vips := map[string]string{}
	if len(backends) > 0 {
		vips[c.VIP+":"+strconv.FormatInt(c.ListenerPort, 10)] = strings.Join(backends, ",")
	}
	protocol := "tcp"
	return ovn.NLBLoadBalancer{
		Name:        scope,
		Vips:        vips,
		Protocol:    &protocol,
		ExternalIDs: map[string]string{nlbKeyScope: scope, nlbKeyDigest: c.Digest},
	}, nil
}

// WriteNLB prepares the write from live reads of the router and its owned load
// balancer, refuses any evidence it cannot order after, and skips the write
// when the exact effect is already present. A topology or policy write needs
// the VIP closed, and compares that read in its transaction. It publishes the
// VIP only in a pass that finds the rest of the effect exact and the VIP closed.
func (w *GuardedNLBWriter) WriteNLB(ctx context.Context, c NLBCandidate, grant NLBGrant, recheck func(context.Context) error) error {
	scope := nlbScope(c)
	if err := w.Topology.validate(); err != nil {
		return err
	}
	if w.Policy != nil {
		if err := w.Policy.validate(c, w.Backends); err != nil {
			return err
		}
	}
	if w.Observed != nil {
		if w.Policy == nil {
			return fmt.Errorf("%w: policy observation without a policy input", ErrNLBEvidence)
		}
		if err := w.Observed.validate(scope, c); err != nil {
			return err
		}
	}
	effect, err := w.compile(scope, c)
	if err != nil {
		return err
	}
	routers, err := w.Receiver.ReadRouters(ctx, scope)
	if err != nil {
		return fmt.Errorf("read service router: %w", err)
	}
	if len(routers) != 1 {
		return fmt.Errorf("%w: %d service routers named %s", ErrNLBEvidence, len(routers), scope)
	}
	router := routers[0]
	owned, err := w.Receiver.ReadLoadBalancers(ctx, nlbKeyScope, scope)
	if err != nil {
		return fmt.Errorf("read owned load balancers: %w", err)
	}
	prior, err := parseRouterStamp(router.ExternalIDs)
	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", ErrNLBEvidence, err)
	case prior.state == nlbStateWithdrawn:
		return fmt.Errorf("%w: service router is withdrawn", ErrNLBEvidence)
	case prior.state != "":
		return fmt.Errorf("%w: service router state %q is not known", ErrNLBEvidence, prior.state)
	case prior.scope != scope || prior.allocation != c.AllocationToken:
		return fmt.Errorf("%w: service router belongs to another mapping or allocation", ErrNLBEvidence)
	case !grant.Stream.Matches(prior.stream):
		return fmt.Errorf("%w: service router records another sync stream", ErrNLBEvidence)
	case len(owned) > 1:
		return fmt.Errorf("%w: %d load balancers carry the mapping scope", ErrNLBEvidence, len(owned))
	}
	parents, err := w.readParents(ctx, c)
	if err != nil {
		return err
	}
	graph, err := w.Receiver.ReadGraph(ctx, nlbKeyScope, scope)
	if err != nil {
		return fmt.Errorf("read owned topology: %w", err)
	}
	graph, vipRoutes := splitVIPRoutes(graph)
	topo := w.closedTopology(scope, c)
	present, err := topologyPresent(topo, graph, router, parents)
	if err != nil {
		return err
	}
	var transit *ovn.NLBSwitch
	if present {
		transit = &graph.Switches[0]
	}
	var policy ovn.NLBPolicy
	installed := true
	switch {
	case w.Policy != nil:
		policy = w.servicePolicy(scope, c)
		if installed, err = policyPresent(policy, graph, parents, transit); err != nil {
			return err
		}
	case !graph.PolicyEmpty() || (transit != nil && len(transit.ACLs) != 0):
		return fmt.Errorf("%w: policy rows exist without a policy input", ErrNLBEvidence)
	}
	// A topology or policy write first proves the exact VIP closed.
	shaping := !present || !installed
	var pub nlbPublication
	switch {
	case w.Observed == nil && len(vipRoutes) != 0:
		return fmt.Errorf("%w: VIP route exists without a policy observation", ErrNLBEvidence)
	case w.Observed != nil || shaping:
		if pub, err = w.readPublication(ctx, c, parents.tenant, w.vipRoute(scope, c), vipRoutes); err != nil {
			return err
		}
	}
	switch {
	case shaping && !pub.closed() && w.Observed == nil:
		return fmt.Errorf("%w: VIP is not closed before the topology or policy write", ErrNLBEvidence)
	case w.Observed != nil && !pub.closed() && !pub.published():
		return fmt.Errorf("%w: VIP publication is partial", ErrNLBEvidence)
	case shaping && !pub.closed():
		return fmt.Errorf("%w: VIP is published without the topology and policy", ErrNLBEvidence)
	}

	// A seed has no effect; a realized stamp has exactly its attached effect.
	var current *ovn.NLBLoadBalancer
	converged := false
	switch {
	case prior.seed():
		if len(owned) != 0 || len(router.LoadBalancer) != 0 {
			return fmt.Errorf("%w: unwritten service router already holds a load balancer", ErrNLBEvidence)
		}
		if present {
			return fmt.Errorf("%w: unwritten service router already holds a topology", ErrNLBEvidence)
		}
	case prior.realized():
		if len(owned) != 1 {
			return fmt.Errorf("%w: written service router has no owned load balancer", ErrNLBEvidence)
		}
		lb := owned[0]
		if !slices.Equal(router.LoadBalancer, []string{lb.UUID}) {
			return fmt.Errorf("%w: service router does not hold exactly the owned load balancer", ErrNLBEvidence)
		}
		if lb.ExternalIDs[nlbKeyDigest] == "" {
			return fmt.Errorf("%w: owned load balancer has no digest", ErrNLBEvidence)
		}
		if c.OwnerRevision < prior.revision {
			return fmt.Errorf("%w: owner revision %d is older than %d", ErrNLBOlder, c.OwnerRevision, prior.revision)
		}
		if c.OwnerRevision == prior.revision && lb.ExternalIDs[nlbKeyDigest] != c.Digest {
			return fmt.Errorf("%w: owner revision %d has another digest", ErrNLBEvidence, c.OwnerRevision)
		}
		converged = c.OwnerRevision == prior.revision && nlbEffectMatches(lb, effect) && present && installed
		current = &lb
	default:
		return fmt.Errorf("%w: service router stamp is partial", ErrNLBEvidence)
	}
	publish := converged && w.Observed != nil && pub.closed()
	if converged && !publish {
		return nil
	}
	if publish {
		// The observation binds the contents of each row, not only its UUID.
		digest, err := NLBPolicyDigest(graph)
		if err != nil {
			return err
		}
		if w.Observed.Policy != digest {
			return fmt.Errorf("%w: policy observation is not of the installed policy", ErrNLBEvidence)
		}
	}
	if grant.Token.Generation <= prior.generation {
		return fmt.Errorf("%w: grant %d is not newer than %d", ErrNLBOlder, grant.Token.Generation, prior.generation)
	}

	wr := ovn.NLBWrite{
		Router:  router,
		Stamp:   nlbStamp(scope, c.AllocationToken, c.OwnerRevision, grant.Token, grant.Stream),
		Current: current,
		Effect:  effect,
	}
	if shaping {
		wr.TenantRouter, wr.TargetSwitch = &parents.tenant, &parents.target
		wr.Closed = &ovn.NLBVIPClosure{Prefix: w.vipRoute(scope, c).IPPrefix, MappedSwitch: pub.sw, MappedPort: pub.port,
			MappedRouterPort: pub.router}
	}
	if !present {
		wr.Topology = &topo
	}
	if !installed {
		wr.Policy, wr.TargetGroup, wr.Transit = &policy, &parents.group, transit
		wr.TargetPort, wr.ReturnPort = &parents.port, &parents.ret
	}
	if publish {
		wr.TenantRouter, wr.TargetSwitch, wr.TargetGroup, wr.Transit = &parents.tenant, &parents.target, &parents.group, transit
		wr.TargetPort, wr.ReturnPort = &parents.port, &parents.ret
		wr.Publish = &ovn.NLBPublish{Route: w.vipRoute(scope, c), MappedSwitch: pub.sw, MappedPort: pub.port, Proxy: pub.proxy,
			MappedRouterPort: pub.router, ACLs: graph.ACLs, QoS: graph.QoS, Policies: graph.Policies}
	}
	if err := recheck(ctx); err != nil {
		return fmt.Errorf("recheck before the write: %w", err)
	}
	if _, err := w.Receiver.Apply(ctx, wr); err != nil {
		return fmt.Errorf("guarded load balancer write: %w", err)
	}
	return nil
}

func nlbEffectMatches(lb, want ovn.NLBLoadBalancer) bool {
	return lb.ExternalIDs[nlbKeyDigest] == want.ExternalIDs[nlbKeyDigest] &&
		maps.Equal(lb.Vips, want.Vips) &&
		lb.Protocol != nil && want.Protocol != nil && *lb.Protocol == *want.Protocol
}
