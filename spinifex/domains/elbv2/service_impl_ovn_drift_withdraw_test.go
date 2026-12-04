//test:in-package — the elected withdrawal reads the marked owner through the
//unexported projectOVNFixtureWithdrawal and the package ovnCreateHarness.

package elbv2

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/domains/network/policy"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (g *gatedReceiver) Unpublish(ctx context.Context, u ovn.NLBUnpublish) error {
	g.mu.Lock()
	g.unpublishes++
	n := g.unpublishes
	g.mu.Unlock()
	if n == 1 && g.holdUnpublish {
		g.wait(ctx)
	}
	return g.NLBWriter.Unpublish(ctx, u)
}

func (g *gatedReceiver) unpublished() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.unpublishes
}

func (g *gatedReceiver) Retire(ctx context.Context, r ovn.NLBRetire) error {
	g.mu.Lock()
	g.retires++
	g.mu.Unlock()
	return g.NLBWriter.Retire(ctx, r)
}

func (g *gatedReceiver) retired() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.retires
}

// ReadPortGroups holds after the first read when holdGroups is set. It is the
// last read a retirement of a policed mapping prepares before its recheck.
func (g *gatedReceiver) ReadPortGroups(ctx context.Context, name string) ([]nbdb.PortGroup, error) {
	g.mu.Lock()
	g.groupReads++
	n := g.groupReads
	g.mu.Unlock()
	groups, err := g.NLBWriter.ReadPortGroups(ctx, name)
	if n == 1 && g.holdGroups {
		g.wait(ctx)
	}
	return groups, err
}

// lostRetire commits through the real receiver and then loses the first
// successful retirement result.
type lostRetire struct {
	*gatedReceiver

	dropped atomic.Bool
}

var _ reconcile.NLBReceiver = (*lostRetire)(nil)

func (l *lostRetire) Retire(ctx context.Context, r ovn.NLBRetire) error {
	err := l.gatedReceiver.Retire(ctx, r)
	if err == nil && l.dropped.CompareAndSwap(false, true) {
		return fmt.Errorf("%w: result lost after the commit", ovn.ErrNLBWriteUnknown)
	}
	return err
}

// lostUnpublish commits through the real receiver and then loses the first
// successful unpublish result, as a reply dropped after the commit would.
type lostUnpublish struct {
	*gatedReceiver

	dropped atomic.Bool
}

var _ reconcile.NLBReceiver = (*lostUnpublish)(nil)

func (l *lostUnpublish) Unpublish(ctx context.Context, u ovn.NLBUnpublish) error {
	err := l.gatedReceiver.Unpublish(ctx, u)
	if err == nil && l.dropped.CompareAndSwap(false, true) {
		return fmt.Errorf("%w: result lost after the commit", ovn.ErrNLBWriteUnknown)
	}
	return err
}

// unpublishResult is one UnpublishNLB call of an elected pass.
type unpublishResult struct {
	wd    reconcile.NLBWithdrawal
	grant reconcile.NLBGrant
	err   error
}

// resultUnpublisher reports every unpublish of the elected stage.
type resultUnpublisher struct {
	inner   reconcile.NLBUnpublisher
	results chan unpublishResult
}

var _ reconcile.NLBUnpublisher = (*resultUnpublisher)(nil)

func (u *resultUnpublisher) UnpublishNLB(ctx context.Context, wd reconcile.NLBWithdrawal, grant reconcile.NLBGrant,
	recheck func(context.Context) error) error {
	err := u.inner.UnpublishNLB(ctx, wd, grant, recheck)
	select {
	case u.results <- unpublishResult{wd, grant, err}:
	case <-ctx.Done():
	}
	return err
}

func (u *resultUnpublisher) await(t *testing.T, within time.Duration, what string) unpublishResult {
	t.Helper()
	select {
	case r := <-u.results:
		return r
	case <-time.After(within):
		t.Fatalf("%s did not finish", what)
		return unpublishResult{}
	}
}

// withdrawLoop is observedLoop with the withdrawal of marked selected too, as
// one stage: the live write runs for a live candidate, the unpublish without one.
func (h *ovnCreateHarness) withdrawLoop(live reconcile.NLBSource, marked reconcile.NLBWithdrawalSource, rx reconcile.NLBReceiver,
	policy *reconcile.NLBPolicyInput, observed *reconcile.NLBPolicyObservation) (*resultWriter, *resultUnpublisher, stageLoop) {
	topo := fixtureTopology(h)
	w := &resultWriter{inner: &reconcile.GuardedNLBWriter{Receiver: rx, Backends: h.plan().backends, Topology: topo,
		Policy: policy, Observed: observed}, results: make(chan writeResult, 8)}
	u := &resultUnpublisher{inner: &reconcile.GuardedNLBWriter{Receiver: rx, Topology: topo, TargetGroup: h.targetGroup}, results: make(chan unpublishResult, 8)}
	lease := reconcile.NewLeaderLease(kvstore.OpenSyncBucket(h.js), reconcile.KeyVPCDReconcile, "vpcd-a")
	h.warmSync()
	trigger, stop := h.drift(networkReconciler(h.t, &reconcile.NLBStage{Source: live, Writer: w, Withdrawals: marked, Unpublisher: u}), lease)
	return w, u, stageLoop{lease: lease, trigger: trigger, stop: stop}
}

// unpublishedStamp is the service router stamp an unpublish of wd under grant
// leaves, written out key by key.
func unpublishedStamp(scope string, wd reconcile.NLBWithdrawal, grant reconcile.NLBGrant) map[string]string {
	return map[string]string{
		"spinifex:nlb_scope":               scope,
		"spinifex:nlb_allocation":          wd.AllocationToken,
		"spinifex:nlb_owner_revision":      uintString(wd.OwnerRevision),
		"spinifex:nlb_grant_holder":        grant.Token.Holder,
		"spinifex:nlb_grant_generation":    uintString(grant.Token.Generation),
		"spinifex:nlb_sync_stream":         grant.Stream.Stream,
		"spinifex:nlb_sync_stream_created": grant.Stream.Created.UTC().Format(time.RFC3339Nano),
		"spinifex:nlb_state":               "unpublished",
	}
}

func withdrawnStamp(scope string, wd reconcile.NLBWithdrawal, grant reconcile.NLBGrant) map[string]string {
	s := unpublishedStamp(scope, wd, grant)
	s["spinifex:nlb_state"] = "withdrawn"
	return s
}

// requireWithdrawn asserts the router stamp of wd under grant with no
// attachment, no owned row, the VIP closed, the owned rows detached from the
// shared parents of installed, and the control rows unchanged.
func (l *nlbLab) requireWithdrawn(s, installed labState, c *reconcile.NLBCandidate, wd reconcile.NLBWithdrawal, grant reconcile.NLBGrant) {
	t := l.h.t
	t.Helper()
	require.Len(t, s.Routers, 1)
	r := s.Routers[0]
	assert.Equal(t, installed.Routers[0].UUID, r.UUID, "the service router is kept")
	assert.Equal(t, withdrawnStamp(l.scope, wd, grant), r.ExternalIDs)
	assert.Empty(t, r.LoadBalancer)
	assert.Empty(t, r.Ports)
	assert.Empty(t, r.StaticRoutes)
	assert.Empty(t, r.Policies)
	assert.Empty(t, s.LBs, "no scope-tagged load balancer remains")
	assert.True(t, s.Graph.Empty(), "no owned row remains: %+v", s.Graph)
	assert.Empty(t, l.vipRouteRows(c))
	opts, _ := l.mappedOptions().(ovsdb.OvsMap)
	proxy, _ := opts.GoMap["arp_proxy"].(string)
	assert.NotContains(t, strings.Fields(proxy), c.VIP, "the VIP is not in the mapped router port's proxy ARP entry")
	assert.Equal(t, installed.Control, s.Control)
	assert.Equal(t, installed.CtrlLBs, s.CtrlLBs)
	owned := map[string]bool{}
	g := installed.Graph
	for _, p := range g.RouterPorts {
		owned[p.UUID] = true
	}
	for _, p := range g.SwitchPorts {
		owned[p.UUID] = true
	}
	for _, q := range g.QoS {
		owned[q.UUID] = true
	}
	for _, p := range g.Policies {
		owned[p.UUID] = true
	}
	keep := func(ids []string) []string {
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return owned[id] })
	}
	require.Len(t, s.Tenant, 1)
	require.Len(t, installed.Tenant, 1)
	assert.ElementsMatch(t, keep(installed.Tenant[0].Ports), s.Tenant[0].Ports, "the tenant keeps its other ports")
	assert.ElementsMatch(t, keep(installed.Tenant[0].Policies), s.Tenant[0].Policies, "the tenant keeps its other policies")
	assert.ElementsMatch(t, installed.Tenant[0].StaticRoutes, s.Tenant[0].StaticRoutes)
	require.Len(t, s.Target, len(installed.Target))
	for i := range s.Target {
		assert.ElementsMatch(t, keep(installed.Target[i].Ports), s.Target[i].Ports, "the target switch keeps its other ports")
		assert.ElementsMatch(t, keep(installed.Target[i].QoSRules), s.Target[i].QoSRules, "the target switch keeps its other rules")
	}
}

// retained is the marked owner, its two dependency slots and its one VIP
// allocation, which an unpublish keeps.
type retained struct {
	owner fixtureOwner
	slots map[string]string
	ipam  []string
}

func (h *ovnCreateHarness) retained(name, subnetID string) retained {
	h.t.Helper()
	r := retained{owner: *h.owner(name), slots: map[string]string{}}
	for _, key := range h.slots(subnetID) {
		r.slots[key] = h.rawSlotOwner(key)
	}
	row, _ := h.ipamRow(subnetID)
	for _, e := range row.Allocated {
		r.ipam = append(r.ipam, e.IP+" "+e.Purpose+" "+e.OwnerID)
	}
	return r
}

// requireRetained asserts the marked owner, its slots and its reservation of
// vip are as before.
func (h *ovnCreateHarness) requireRetained(before retained, vip string) {
	h.t.Helper()
	require.True(h.t, before.owner.Deleting && before.owner.Sealed)
	id := before.owner.Root.LoadBalancerID
	for key, owner := range before.slots {
		assert.Equal(h.t, id, owner, "%s is held by the owner", key)
	}
	h.requireOneVIP(id, vip)
	assert.Equal(h.t, before, h.retained(before.owner.Root.Name, before.owner.Root.Subnets[0]),
		"the owner, its slots and its address stay")
}

// clearProxy removes the mapped port's proxy ARP key, which holds from, outside the writer.
func (l *nlbLab) clearProxy(from string) {
	rows := l.rawRows("Logical_Switch_Port", "name", l.mapped)
	require.Len(l.h.t, rows, 1)
	lsp := &nbdb.LogicalSwitchPort{UUID: rows[0]["_uuid"].(ovsdb.UUID).GoUUID}
	m, err := l.raw.Where(lsp).Mutate(lsp,
		model.Mutation{Field: &lsp.Options, Mutator: ovsdb.MutateOperationDelete, Value: map[string]string{"arp_proxy": from}})
	require.NoError(l.h.t, err)
	l.must(m...)
}

// requireUnpublished asserts the router stamp of wd under grant, the VIP
// closed and every row of installed except the witness unchanged.
func (l *nlbLab) requireUnpublished(s, installed labState, c *reconcile.NLBCandidate, wd reconcile.NLBWithdrawal, grant reconcile.NLBGrant) {
	t := l.h.t
	t.Helper()
	require.Len(t, s.Routers, 1)
	assert.Equal(t, unpublishedStamp(l.scope, wd, grant), s.Routers[0].ExternalIDs)
	l.requireClosedVIP(c)
	assert.Empty(t, l.vipRouteRows(c), "no route row to the VIP remains")
	s.Routers = installed.Routers
	assert.Equal(t, installed, s, "the load balancer, topology, policy and parents stay")
}

// A reserved listenerless load balancer deleted through the API has a seeded
// router and nothing published. The elected pass changes only the witness to
// unpublished, and the next pass under a newer grant only to withdrawn. A
// further pass submits nothing, and the reservation stays.
func TestOVNFixtureDriftWithdraw_ListenerlessDeleteReachesStampOnly(t *testing.T) {
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	arn := aws.StringValue(h.sealedOVN("ovn-nlb").LoadBalancerArn)
	h.openVIPs()
	vip, err := h.svc.reserveOVNFixtureVIP(t.Context(), arn, testAccountID)
	require.NoError(t, err)
	root := h.owner("ovn-nlb").Root
	live := &fixtureNLBSource{svc: h.svc, arn: arn, accountID: testAccountID}
	marked := &fixtureWithdrawalSource{svc: h.svc, arn: arn, accountID: testAccountID}
	c, err := live.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.Nil(t, c, "a listenerless owner has no live candidate")
	seed := reconcile.NLBCandidate{AccountID: testAccountID, Region: fixtureRegion, LoadBalancerID: root.LoadBalancerID,
		VpcID: h.vpcID, SubnetID: h.subnetID, AllocationToken: root.LoadBalancerID, VIP: vip}
	lab.seed(&seed)

	require.NoError(t, h.deleteLB(arn, testAccountID))
	keep := h.retained("ovn-nlb", h.subnetID)
	wd, err := marked.NLBWithdrawal(t.Context())
	require.NoError(t, err)
	require.NotNil(t, wd)
	assert.Equal(t, keep.owner.OwnerRevision, wd.OwnerRevision)
	before := lab.state(lab.connect())
	require.Empty(t, before.LBs)
	require.True(t, before.Graph.Empty(), "no topology")
	content := lab.content(t.Context())

	rx := lab.receiver()
	_, u, a := h.withdrawLoop(live, marked, rx, nil, nil)
	a.trigger <- struct{}{}
	res := u.await(t, intentDeadline, "the withdrawal pass")
	require.NoError(t, res.err)
	assert.Equal(t, *wd, res.wd)
	assert.Equal(t, 1, rx.unpublished())
	assert.Zero(t, rx.applied(), "no load balancer write")
	after := lab.state(lab.connect())
	lab.requireUnpublished(after, before, &seed, *wd, res.grant)
	changes := lab.content(t.Context()).changes(content)
	require.Len(t, changes, 1, "only the witness changed: %v", changes)
	assert.Equal(t, "Logical_Router", changes[0].Table)
	assert.Equal(t, before.Routers[0].UUID, changes[0].UUID)

	content = lab.content(t.Context())
	a.trigger <- struct{}{}
	again := u.await(t, nextPassDeadline, "the retiring pass")
	require.NoError(t, again.err)
	assert.Greater(t, again.grant.Token.Generation, res.grant.Token.Generation, "a newer acquisition")
	assert.Equal(t, 1, rx.unpublished())
	assert.Equal(t, 1, rx.retired(), "the newer grant retires the unpublished seed")
	withdrawn := lab.state(lab.connect())
	lab.requireWithdrawn(withdrawn, before, &seed, *wd, again.grant)
	changes = lab.content(t.Context()).changes(content)
	require.Len(t, changes, 1, "only the witness changed: %v", changes)
	assert.Equal(t, before.Routers[0].UUID, changes[0].UUID)

	a.trigger <- struct{}{}
	replay := u.await(t, nextPassDeadline, "the replay pass")
	require.NoError(t, replay.err)
	assert.Greater(t, replay.grant.Token.Generation, again.grant.Token.Generation)
	assert.Equal(t, 1, rx.unpublished(), "the replay submits nothing")
	assert.Equal(t, 1, rx.retired(), "the replay submits nothing")
	assert.Equal(t, withdrawn, lab.state(lab.connect()))
	a.stop()
	h.requireRetained(keep, vip)
	t.Logf("stamp-only: router %s state=%s at owner revision %d", lab.scope, withdrawn.Routers[0].ExternalIDs["spinifex:nlb_state"], wd.OwnerRevision)
}

// installedFixture is the fixture with one target, its topology and policy
// installed, the VIP closed and the observation of the installed policy.
type installedFixture struct {
	p         projected
	src       *fixtureNLBSource
	c         *reconcile.NLBCandidate
	in        *reconcile.NLBPolicyInput
	installed labState
	observed  *reconcile.NLBPolicyObservation
}

func (h *ovnCreateHarness) installedFixture(lab *nlbLab) installedFixture {
	h.t.Helper()
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	h.targetGroup = pl.group
	f := installedFixture{p: p, src: src, c: c, in: lab.policyInput(c, pl)}
	f.installed = lab.installed(src, c, pl)
	f.observed = lab.observe(c)
	return f
}

// A publication is held after its final read. The API marks the owner, and a
// withdrawal under a newer grant commits first. The held publication aborts,
// and its stage's retry under a newer grant retires the unpublished mapping:
// no stale reopen.
func TestOVNFixtureDriftWithdraw_UnpublishBeatsAHeldPublication(t *testing.T) {
	slowResync(t)
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	f := h.installedFixture(lab)
	arn := f.p.root.LoadBalancerArn
	marked := &fixtureWithdrawalSource{svc: h.svc, arn: arn, accountID: testAccountID}

	rxA := lab.receiver()
	rxA.holdApply = true
	wA, uA, a := h.withdrawLoop(f.src, marked, rxA, f.in, f.observed)
	a.trigger <- struct{}{}
	awaitClosed(t, rxA.reached, "A's publication")

	require.NoError(t, h.deleteLB(arn, testAccountID))
	keep := h.retained("ovn-nlb", h.subnetID)
	wd, err := marked.NLBWithdrawal(t.Context())
	require.NoError(t, err)
	require.NotNil(t, wd)

	rxB := lab.receiver()
	_, uB, b := h.withdrawLoop(f.src, marked, rxB, f.in, f.observed)
	b.trigger <- struct{}{}
	resB := uB.await(t, intentDeadline, "B's withdrawal")
	require.NoError(t, resB.err)
	b.stop()
	assert.Equal(t, 1, rxB.unpublished())
	unpublished := lab.state(lab.connect())
	lab.requireUnpublished(unpublished, f.installed, f.c, *wd, resB.grant)

	close(rxA.resume)
	resA := wA.await(t, intentDeadline, "A's held publication")
	require.ErrorIs(t, resA.err, ovn.ErrNLBStaleAuthority)
	assert.Greater(t, resB.grant.Token.Generation, resA.grant.Token.Generation, "B holds the newer grant")
	assert.Equal(t, unpublished, lab.state(lab.connect()), "the stale publication changed nothing")
	lab.requireClosedVIP(f.c)

	retry := uA.await(t, nextPassDeadline, "A's retry after the incomplete pass")
	require.NoError(t, retry.err)
	assert.Greater(t, retry.grant.Token.Generation, resB.grant.Token.Generation)
	assert.Equal(t, 1, rxA.applied(), "only the refused publication was submitted")
	assert.Zero(t, rxA.unpublished(), "the retry does not unpublish again")
	assert.Equal(t, 1, rxA.retired(), "the retry retires the unpublished mapping")
	lab.requireWithdrawn(lab.state(lab.connect()), f.installed, f.c, *wd, retry.grant)
	a.stop()
	h.requireRetained(keep, f.p.vip)
}

// A publication is held after its final read and a withdrawal is held at the
// receiver. The older publication commits first, so the prepared withdrawal
// is refused. The withdrawal's retry closes the VIP, its next pass retires
// the mapping, and a further pass submits nothing.
func TestOVNFixtureDriftWithdraw_HeldPublicationWinsThenAWithdrawalCloses(t *testing.T) {
	slowResync(t)
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	f := h.installedFixture(lab)
	arn := f.p.root.LoadBalancerArn
	marked := &fixtureWithdrawalSource{svc: h.svc, arn: arn, accountID: testAccountID}

	rxA := lab.receiver()
	rxA.holdApply = true
	wA, _, a := h.withdrawLoop(f.src, marked, rxA, f.in, f.observed)
	a.trigger <- struct{}{}
	awaitClosed(t, rxA.reached, "A's publication")

	require.NoError(t, h.deleteLB(arn, testAccountID))
	keep := h.retained("ovn-nlb", h.subnetID)
	wd, err := marked.NLBWithdrawal(t.Context())
	require.NoError(t, err)
	require.NotNil(t, wd)

	rxC := lab.receiver()
	rxC.holdUnpublish = true
	_, uC, cl := h.withdrawLoop(f.src, marked, rxC, f.in, f.observed)
	cl.trigger <- struct{}{}
	awaitClosed(t, rxC.reached, "C's unpublish")

	close(rxA.resume)
	resA := wA.await(t, intentDeadline, "A's held publication")
	require.NoError(t, resA.err)
	a.stop()
	published := lab.state(lab.connect())
	rest := lab.requirePublished(published, f.c, seedProxy)
	lab.requireEffect(rest, f.c, resA.grant, lab.policyBackend())

	close(rxC.resume)
	resC := uC.await(t, intentDeadline, "C's held withdrawal")
	require.ErrorIs(t, resC.err, ovn.ErrNLBStaleAuthority)
	assert.Greater(t, resC.grant.Token.Generation, resA.grant.Token.Generation, "C was prepared under the newer grant")
	assert.Equal(t, published, lab.state(lab.connect()), "the stale withdrawal changed nothing")

	retry := uC.await(t, nextPassDeadline, "C's retry after the incomplete pass")
	require.NoError(t, retry.err)
	assert.Equal(t, 2, rxC.unpublished(), "the retry unpublishes once")
	closed := lab.state(lab.connect())
	lab.requireUnpublished(closed, f.installed, f.c, *wd, retry.grant)

	cl.trigger <- struct{}{}
	again := uC.await(t, nextPassDeadline, "the retiring pass")
	require.NoError(t, again.err)
	assert.Equal(t, 2, rxC.unpublished(), "the retiring pass does not unpublish again")
	assert.Equal(t, 1, rxC.retired())
	withdrawn := lab.state(lab.connect())
	lab.requireWithdrawn(withdrawn, f.installed, f.c, *wd, again.grant)

	cl.trigger <- struct{}{}
	converged := uC.await(t, nextPassDeadline, "the converged pass")
	require.NoError(t, converged.err)
	assert.Equal(t, 2, rxC.unpublished(), "the converged pass submits nothing")
	assert.Equal(t, 1, rxC.retired(), "the converged pass submits nothing")
	assert.Equal(t, withdrawn, lab.state(lab.connect()))
	cl.stop()
	h.requireRetained(keep, f.p.vip)
}

// The unpublish of a VIP that is the last proxy ARP token commits and loses
// its reply. After a restart over the same stores the elected pass finds the
// key absent and the stamp unpublished. It does not unpublish again, and its
// newer grant retires the mapping.
func TestOVNFixtureDriftWithdraw_LostUnpublishResultIsRetiredAfterRestart(t *testing.T) {
	slowResync(t)
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	f := h.installedFixture(lab)
	arn := f.p.root.LoadBalancerArn
	lab.clearProxy(seedProxy)
	bare := ovsdb.OvsMap{GoMap: map[any]any{"router-port": topology.SubnetRouterPort(f.c.SubnetID)}}
	require.Equal(t, bare, lab.mappedOptions())

	rxP := lab.receiver()
	wP, pub := h.observedLoop(f.src, rxP, f.in, f.observed)
	pub.trigger <- struct{}{}
	resP := wP.await(t, intentDeadline, "the publication")
	require.NoError(t, resP.err)
	pub.stop()
	require.Equal(t, ovsdb.OvsMap{GoMap: map[any]any{"router-port": topology.SubnetRouterPort(f.c.SubnetID), "arp_proxy": f.c.VIP}},
		lab.mappedOptions(), "the VIP is the only proxy ARP token")
	require.Len(t, lab.vipRouteRows(f.c), 1)

	require.NoError(t, h.deleteLB(arn, testAccountID))
	keep := h.retained("ovn-nlb", h.subnetID)
	marked := &fixtureWithdrawalSource{svc: h.svc, arn: arn, accountID: testAccountID}
	wd, err := marked.NLBWithdrawal(t.Context())
	require.NoError(t, err)
	require.NotNil(t, wd)

	rxA := &lostUnpublish{gatedReceiver: lab.receiver()}
	_, uA, a := h.withdrawLoop(f.src, marked, rxA, f.in, f.observed)
	a.trigger <- struct{}{}
	resA := uA.await(t, intentDeadline, "the unpublish that loses its result")
	require.ErrorIs(t, resA.err, ovn.ErrNLBWriteUnknown)
	a.stop()
	require.Equal(t, 1, rxA.unpublished(), "the stopped loop made no second submission")
	committed := lab.state(lab.connect())
	lab.requireClosedVIPWithout(f.c, bare)
	require.Len(t, committed.Routers, 1)
	assert.Equal(t, unpublishedStamp(lab.scope, *wd, resA.grant), committed.Routers[0].ExternalIDs)
	committed.Routers = f.installed.Routers
	assert.Equal(t, f.installed, committed, "the commit removed only the VIP route and token")
	committed = lab.state(lab.connect())
	content := lab.content(t.Context())

	h.restart()
	h.openVIPs()
	live := &fixtureNLBSource{svc: h.svc, arn: arn, accountID: testAccountID}
	reopened := &fixtureWithdrawalSource{svc: h.svc, arn: arn, accountID: testAccountID}
	again, err := reopened.NLBWithdrawal(t.Context())
	require.NoError(t, err)
	require.Equal(t, wd, again, "the reopened stores hold the marked owner")
	h.takeOps()
	rxB := lab.receiver()
	_, uB, b := h.withdrawLoop(live, reopened, rxB, f.in, f.observed)
	b.trigger <- struct{}{}
	resB := uB.await(t, intentDeadline, "the pass over the reopened stores")
	require.NoError(t, resB.err)
	b.stop()
	assert.Greater(t, resB.grant.Token.Generation, resA.grant.Token.Generation, "a fresh acquisition")
	assert.Zero(t, rxB.unpublished(), "the recovery submits no unpublish")
	assert.Zero(t, rxB.applied(), "the recovery submits no write")
	assert.Equal(t, 1, rxB.retired(), "the fresh acquisition retires the mapping")
	lab.requireWithdrawn(lab.state(lab.connect()), committed, f.c, *wd, resB.grant)
	mapped := lab.rawRows("Logical_Switch_Port", "name", lab.mapped)
	require.Len(t, mapped, 1)
	for _, ch := range lab.content(t.Context()).changes(content) {
		assert.NotEqual(t, mapped[0]["_uuid"].(ovsdb.UUID).GoUUID, ch.UUID, "the mapped port is not changed")
	}
	assert.Equal(t, bare, lab.mappedOptions(), "the proxy ARP key stays absent")
	h.requireOnlyReads()
	h.requireRetained(keep, f.p.vip)
}

// requireClosedVIPWithout asserts that the VIP has no route on the tenant
// router and that the mapped port's options are exactly options.
func (l *nlbLab) requireClosedVIPWithout(c *reconcile.NLBCandidate, options ovsdb.OvsMap) {
	l.h.t.Helper()
	assert.Empty(l.h.t, l.vipRouteRows(c), "no route row to the VIP remains")
	assert.Equal(l.h.t, options, l.mappedOptions())
}

// unpublishedFixture installs the fixture, marks its owner through the API and
// runs one elected pass, which unpublishes the mapping.
func (h *ovnCreateHarness) unpublishedFixture(lab *nlbLab) (installedFixture, *fixtureWithdrawalSource, reconcile.NLBWithdrawal, retained) {
	h.t.Helper()
	f := h.installedFixture(lab)
	arn := f.p.root.LoadBalancerArn
	marked := &fixtureWithdrawalSource{svc: h.svc, arn: arn, accountID: testAccountID}
	require.NoError(h.t, h.deleteLB(arn, testAccountID))
	keep := h.retained("ovn-nlb", h.subnetID)
	wd, err := marked.NLBWithdrawal(h.t.Context())
	require.NoError(h.t, err)
	require.NotNil(h.t, wd)
	rx := lab.receiver()
	_, u, p := h.withdrawLoop(f.src, marked, rx, f.in, f.observed)
	p.trigger <- struct{}{}
	res := u.await(h.t, intentDeadline, "the unpublishing pass")
	require.NoError(h.t, res.err)
	p.stop()
	require.Equal(h.t, 1, rx.unpublished())
	require.Zero(h.t, rx.retired(), "the first pass ends at unpublished")
	lab.requireUnpublished(lab.state(lab.connect()), f.installed, f.c, *wd, res.grant)
	return f, marked, *wd, keep
}

// A retirement commits and loses its reply. After a restart over the same
// stores the elected pass finds the router withdrawn and nothing owned left,
// and accepts it with no submission and no Northbound change.
func TestOVNFixtureDriftWithdraw_LostRetireResultIsAcceptedAfterRestart(t *testing.T) {
	slowResync(t)
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	f, marked, wd, keep := h.unpublishedFixture(lab)
	lbUUID := f.installed.LBs[0].UUID

	rxA := &lostRetire{gatedReceiver: lab.receiver()}
	_, uA, a := h.withdrawLoop(f.src, marked, rxA, f.in, f.observed)
	a.trigger <- struct{}{}
	resA := uA.await(t, intentDeadline, "the retirement that loses its result")
	require.ErrorIs(t, resA.err, ovn.ErrNLBWriteUnknown)
	a.stop()
	require.Equal(t, 1, rxA.retired(), "the stopped loop made no second submission")
	committed := lab.state(lab.connect())
	lab.requireWithdrawn(committed, f.installed, f.c, wd, resA.grant)
	assert.Empty(t, lab.rawRows("Load_Balancer", "_uuid", ovsdb.UUID{GoUUID: lbUUID}), "the original load balancer is gone")
	content := lab.content(t.Context())

	h.restart()
	h.openVIPs()
	live := &fixtureNLBSource{svc: h.svc, arn: f.p.root.LoadBalancerArn, accountID: testAccountID}
	reopened := &fixtureWithdrawalSource{svc: h.svc, arn: f.p.root.LoadBalancerArn, accountID: testAccountID}
	again, err := reopened.NLBWithdrawal(t.Context())
	require.NoError(t, err)
	require.Equal(t, wd, *again, "the reopened stores hold the marked owner")
	h.takeOps()
	rxB := lab.receiver()
	_, uB, b := h.withdrawLoop(live, reopened, rxB, f.in, f.observed)
	b.trigger <- struct{}{}
	resB := uB.await(t, intentDeadline, "the pass over the reopened stores")
	require.NoError(t, resB.err)
	b.stop()
	assert.Greater(t, resB.grant.Token.Generation, resA.grant.Token.Generation, "a fresh acquisition")
	assert.Zero(t, rxB.retired(), "the recovery submits no retirement")
	assert.Zero(t, rxB.unpublished())
	assert.Zero(t, rxB.applied())
	assert.Equal(t, committed, lab.state(lab.connect()), "the same rows and stamp")
	assert.Empty(t, lab.content(t.Context()).changes(content), "no Northbound row or reference changed")
	h.requireOnlyReads()
	h.requireRetained(keep, f.p.vip)
}

// A retirement is held after its graph reads and before its recheck. B, the
// same holder on another handle, retires under a newer grant. A's recheck
// refuses, so A submits nothing, and A's retry accepts B's retirement.
func TestOVNFixtureDriftWithdraw_LeaseTakeoverBeforeTheRecheckRefusesTheRetirement(t *testing.T) {
	slowResync(t)
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	f, marked, wd, keep := h.unpublishedFixture(lab)

	rxA := lab.receiver()
	rxA.holdGroups = true
	_, uA, a := h.withdrawLoop(f.src, marked, rxA, f.in, f.observed)
	a.trigger <- struct{}{}
	awaitClosed(t, rxA.reached, "A's last graph read")

	rxB := lab.receiver()
	_, uB, b := h.withdrawLoop(f.src, marked, rxB, f.in, f.observed)
	b.trigger <- struct{}{}
	resB := uB.await(t, intentDeadline, "B's retirement")
	require.NoError(t, resB.err)
	b.stop()
	assert.Equal(t, 1, rxB.retired())
	withdrawn := lab.state(lab.connect())
	lab.requireWithdrawn(withdrawn, f.installed, f.c, wd, resB.grant)

	close(rxA.resume)
	resA := uA.await(t, intentDeadline, "A's held retirement")
	require.Error(t, resA.err)
	assert.Contains(t, resA.err.Error(), "recheck before the retirement")
	assert.Greater(t, resB.grant.Token.Generation, resA.grant.Token.Generation, "B holds the newer grant")
	assert.Zero(t, rxA.retired(), "A's recheck stopped it before the receiver")
	assert.Equal(t, withdrawn, lab.state(lab.connect()))

	retry := uA.await(t, nextPassDeadline, "A's retry after the incomplete pass")
	require.NoError(t, retry.err)
	assert.Zero(t, rxA.retired(), "the retry accepts B's retirement without a submission")
	assert.Equal(t, withdrawn, lab.state(lab.connect()))
	a.stop()
	h.requireRetained(keep, f.p.vip)
}

// changingWithdrawals answers the call numbered at with the next owner
// revision, as an owner edit between a pass's sample and its recheck would.
type changingWithdrawals struct {
	inner reconcile.NLBWithdrawalSource
	at    int32
	calls atomic.Int32
}

var _ reconcile.NLBWithdrawalSource = (*changingWithdrawals)(nil)

func (c *changingWithdrawals) NLBWithdrawal(ctx context.Context) (*reconcile.NLBWithdrawal, error) {
	wd, err := c.inner.NLBWithdrawal(ctx)
	if err != nil || wd == nil {
		return wd, err
	}
	if c.calls.Add(1) == c.at {
		changed := *wd
		changed.OwnerRevision++
		return &changed, nil
	}
	return wd, nil
}

// An owner change seen at the final recheck stops the retirement before the
// receiver. The next pass, with a stable owner, retires.
func TestOVNFixtureDriftWithdraw_OwnerChangeAtTheRecheckRefusesTheRetirement(t *testing.T) {
	slowResync(t)
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	f, marked, wd, keep := h.unpublishedFixture(lab)
	unpublished := lab.state(lab.connect())

	rx := lab.receiver()
	_, u, a := h.withdrawLoop(f.src, &changingWithdrawals{inner: marked, at: 2}, rx, f.in, f.observed)
	a.trigger <- struct{}{}
	res := u.await(t, intentDeadline, "the pass with a changed owner")
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "recheck before the retirement")
	assert.Zero(t, rx.retired())
	assert.Equal(t, unpublished, lab.state(lab.connect()), "the refused retirement changed nothing")

	retry := u.await(t, nextPassDeadline, "the retry with a stable owner")
	require.NoError(t, retry.err)
	assert.Equal(t, 1, rx.retired())
	lab.requireWithdrawn(lab.state(lab.connect()), f.installed, f.c, wd, retry.grant)
	a.stop()
	h.requireRetained(keep, f.p.vip)
}

// A scope-tagged load balancer that appears detached after the retirement
// refuses the replay, and the replay changes nothing.
func TestOVNFixtureDriftWithdraw_DetachedLoadBalancerRefusesTheReplay(t *testing.T) {
	slowResync(t)
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	f, marked, wd, keep := h.unpublishedFixture(lab)

	rx := lab.receiver()
	_, u, a := h.withdrawLoop(f.src, marked, rx, f.in, f.observed)
	a.trigger <- struct{}{}
	res := u.await(t, intentDeadline, "the retiring pass")
	require.NoError(t, res.err)
	a.stop()
	require.Equal(t, 1, rx.retired())
	lab.requireWithdrawn(lab.state(lab.connect()), f.installed, f.c, wd, res.grant)

	tcp := "tcp"
	lab.must(lab.create(&ovn.NLBLoadBalancer{Name: lab.scope, Vips: map[string]string{f.c.VIP + ":80": "10.81.1.21:8080"}, Protocol: &tcp,
		ExternalIDs: map[string]string{"spinifex:nlb_scope": lab.scope, "spinifex:nlb_digest": "detached", "owner": lab.control}})...)
	detached := lab.state(lab.connect())
	require.Len(t, detached.LBs, 1)

	rxR := lab.receiver()
	_, uR, r := h.withdrawLoop(f.src, marked, rxR, f.in, f.observed)
	r.trigger <- struct{}{}
	replay := uR.await(t, intentDeadline, "the replay pass")
	r.stop()
	require.ErrorIs(t, replay.err, reconcile.ErrNLBEvidence)
	assert.Zero(t, rxR.retired())
	assert.Zero(t, rxR.unpublished())
	assert.Equal(t, detached, lab.state(lab.connect()), "the refused replay changed nothing")
	h.requireRetained(keep, f.p.vip)
}

// collectParent deletes the shared root row of table named name, as a tenant
// deletion would. The database collects the owned rows only it held.
func (l *nlbLab) collectParent(table, name string) {
	l.h.t.Helper()
	l.must(ovsdb.Operation{Op: ovsdb.OperationDelete, Table: table,
		Where: []ovsdb.Condition{{Column: "name", Function: ovsdb.ConditionEqual, Value: name}}})
}

// goneParentRetirement unpublishes the fixture with its targets in the backend
// subnet, deletes one shared parent and runs one elected pass with the target
// group identity set to group.
func goneParentRetirement(t *testing.T, gone func(*nlbLab), group func(*nlbLab) string) (*nlbLab, installedFixture,
	reconcile.NLBWithdrawal, retained, labState, unpublishResult, *gatedReceiver) {
	slowResync(t)
	h := newOVNCreateHarness(t)
	h.backendSubnet = h.subnet2ID
	lab := newNLBLab(h)
	f, marked, wd, keep := h.unpublishedFixture(lab)
	require.NotEqual(t, lab.mapped, topology.SubnetSwitchRouterPort(lab.topo.TargetSubnetID), "the target switch is not the mapped switch")
	gone(lab)
	collected := lab.state(lab.connect())
	h.targetGroup = group(lab)

	rx := lab.receiver()
	_, u, p := h.withdrawLoop(f.src, marked, rx, f.in, f.observed)
	p.trigger <- struct{}{}
	res := u.await(t, intentDeadline, "the pass over the gone parent")
	p.stop()
	return lab, f, wd, keep, collected, res, rx
}

func goneTargetGroup(l *nlbLab) { l.collectParent("Port_Group", l.policy.pg) }

func goneTargetSwitch(l *nlbLab) { l.collectParent("Logical_Switch", l.target) }

func knownGroup(l *nlbLab) string { return l.policy.group }

func unknownGroup(*nlbLab) string { return "" }

// The target port group is deleted while the mapping is unpublished, and its
// target ACL goes with it. The elected pass names the group from the fixed
// target security group and retires the rest of the owned graph.
func TestOVNFixtureDriftWithdraw_GoneTargetGroupRetiresWithItsKnownIdentity(t *testing.T) {
	lab, f, wd, keep, collected, res, rx := goneParentRetirement(t, goneTargetGroup, knownGroup)
	require.Len(t, collected.Graph.ACLs, 2, "only the transit ACLs remain")
	require.NoError(t, res.err)
	assert.Equal(t, 1, rx.retired())
	lab.requireWithdrawn(lab.state(lab.connect()), f.installed, f.c, wd, res.grant)
	lab.h.requireRetained(keep, f.p.vip)
}

// With no fixed target group identity, the same collected group cannot be
// named, and the elected pass refuses before the receiver.
func TestOVNFixtureDriftWithdraw_GoneTargetGroupWithoutIdentityRefuses(t *testing.T) {
	lab, f, _, keep, collected, res, rx := goneParentRetirement(t, goneTargetGroup, unknownGroup)
	require.ErrorIs(t, res.err, reconcile.ErrNLBEvidence)
	assert.Contains(t, res.err.Error(), "target port group identity is unavailable")
	assert.Zero(t, rx.retired())
	assert.Equal(t, collected, lab.state(lab.connect()), "the refused pass changed nothing")
	lab.h.requireRetained(keep, f.p.vip)
}

// The target switch is deleted while the mapping is unpublished, and its
// target port and reply mark go with it. The retained target ACL names its
// group, so the pass retires with no fixed identity.
func TestOVNFixtureDriftWithdraw_GoneTargetSwitchRetires(t *testing.T) {
	lab, f, wd, keep, collected, res, rx := goneParentRetirement(t, goneTargetSwitch, unknownGroup)
	require.Empty(t, collected.Target)
	require.Empty(t, collected.Graph.QoS, "the reply mark went with its switch")
	require.NoError(t, res.err)
	assert.Equal(t, 1, rx.retired())
	base := f.installed
	base.Target = nil
	lab.requireWithdrawn(lab.state(lab.connect()), base, f.c, wd, res.grant)
	lab.h.requireRetained(keep, f.p.vip)
}

// targetGroupACLs reads the target port group and its ACL UUIDs.
func (l *nlbLab) targetGroupACLs() []string {
	groups, err := l.connect().ReadPortGroups(l.h.t.Context(), l.policy.pg)
	require.NoError(l.h.t, err)
	require.Len(l.h.t, groups, 1)
	return slices.Sorted(slices.Values(groups[0].ACLs))
}

// refreshTargetGroup writes the target group's ordinary rules through the
// security group ACL replacement, which deletes every other ACL of the group.
func (l *nlbLab) refreshTargetGroup() {
	t := l.h.t
	c := ovn.NewLiveClient(l.endpoint)
	require.NoError(t, c.Connect(t.Context()))
	t.Cleanup(c.Close)
	require.NoError(t, c.ReplaceACLs(t.Context(), l.policy.pg, policy.InfrastructureACLs(l.policy.pg)))
}

// An ordinary security group refresh while the mapping is unpublished deletes
// its target ACL and keeps the group. The elected pass retires the rest of the
// owned graph and leaves the group and its replacement rules as they are.
func TestOVNFixtureDriftWithdraw_RefreshedTargetGroupRetires(t *testing.T) {
	var refreshed []string
	lab, f, wd, keep, collected, res, rx := goneParentRetirement(t, func(l *nlbLab) {
		before := l.targetGroupACLs()
		l.refreshTargetGroup()
		refreshed = l.targetGroupACLs()
		require.NotEmpty(t, refreshed)
		require.Empty(t, slicesIntersect(before, refreshed), "the replacement wrote new ACL rows")
	}, knownGroup)
	require.Len(t, collected.Graph.ACLs, 2, "only the transit ACLs remain")
	require.NoError(t, res.err)
	assert.Equal(t, 1, rx.retired())
	lab.requireWithdrawn(lab.state(lab.connect()), f.installed, f.c, wd, res.grant)
	assert.Equal(t, refreshed, lab.targetGroupACLs(), "the group keeps its replacement rules")
	lab.h.requireRetained(keep, f.p.vip)
}

func slicesIntersect(a, b []string) []string {
	var out []string
	for _, x := range a {
		if slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

// moveTargetACL makes a new foreign port group the only holder of the target
// ACL, with its match unchanged, in one transaction.
func (l *nlbLab) moveTargetACL() {
	t := l.h.t
	g := l.state(l.connect()).Graph
	transit := g.Switches[0].ACLs
	i := slices.IndexFunc(g.ACLs, func(a ovn.NLBACL) bool { return !slices.Contains(transit, a.UUID) })
	require.GreaterOrEqual(t, i, 0)
	acl := g.ACLs[i]
	require.True(t, strings.HasPrefix(acl.Match, "outport == @"+l.policy.pg+" "))
	pg := &nbdb.PortGroup{Name: l.policy.pg}
	detach, err := l.raw.WhereAll(pg, model.Condition{Field: &pg.Name, Function: ovsdb.ConditionEqual, Value: pg.Name}).
		Mutate(pg, model.Mutation{Field: &pg.ACLs, Mutator: ovsdb.MutateOperationDelete, Value: []string{acl.UUID}})
	require.NoError(t, err)
	l.must(append(detach, l.create(&nbdb.PortGroup{Name: l.scope + "-moved", ACLs: []string{acl.UUID}})...)...)
}

// The target ACL moves, with its match unchanged, to a foreign port group as
// its only holder. The elected pass refuses before the receiver and changes nothing.
func TestOVNFixtureDriftWithdraw_MovedTargetACLRefuses(t *testing.T) {
	lab, f, _, keep, collected, res, rx := goneParentRetirement(t, (*nlbLab).moveTargetACL, knownGroup)
	require.Len(t, collected.Graph.ACLs, 3, "the moved target ACL is still owned")
	require.ErrorIs(t, res.err, reconcile.ErrNLBEvidence)
	assert.Contains(t, res.err.Error(), "target port group does not hold the target ACL")
	assert.Zero(t, rx.retired())
	assert.Equal(t, collected, lab.state(lab.connect()), "the refused pass changed nothing")
	lab.h.requireRetained(keep, f.p.vip)
}

// A row that appears after the elected pass prepares its retirement makes the
// receiver refuse the whole transaction, and no row changes.
func TestOVNFixtureDriftWithdraw_RowAfterPreparationRefusesTheRetirement(t *testing.T) {
	tcp := "tcp"
	for name, tc := range map[string]struct {
		want  error
		named string
		add   func(l *nlbLab, c *reconcile.NLBCandidate)
	}{
		"load balancer group on the service router": {ovn.ErrNLBStaleAuthority, "", func(l *nlbLab, _ *reconcile.NLBCandidate) {
			svc := l.state(l.connect()).Routers[0]
			ops := l.create(&ovn.NLBLoadBalancerGroup{UUID: "lbg", Name: l.scope + "-lbg"})
			r := &ovn.NLBRouter{UUID: svc.UUID}
			m, err := l.raw.Where(r).Mutate(r, model.Mutation{Field: &r.LoadBalancerGroup, Mutator: ovsdb.MutateOperationInsert,
				Value: []string{"lbg"}})
			require.NoError(l.h.t, err)
			l.must(append(ops, m...)...)
		}},
		"detached scoped load balancer": {ovn.ErrNLBParentChanged, ovn.ErrNLBParentChanged.Error() + ": scoped load balancer", func(l *nlbLab, c *reconcile.NLBCandidate) {
			l.must(l.create(&ovn.NLBLoadBalancer{Name: l.scope + "-detached", Vips: map[string]string{c.VIP + ":80": "10.81.1.21:8080"},
				Protocol: &tcp, ExternalIDs: map[string]string{"spinifex:nlb_scope": l.scope, "spinifex:nlb_digest": "detached"}})...)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			slowResync(t)
			h := newOVNCreateHarness(t)
			lab := newNLBLab(h)
			f, marked, _, keep := h.unpublishedFixture(lab)

			rx := lab.receiver()
			rx.holdGroups = true
			_, u, p := h.withdrawLoop(f.src, marked, rx, f.in, f.observed)
			p.trigger <- struct{}{}
			awaitClosed(t, rx.reached, "the last graph read")
			tc.add(lab, f.c)
			added := lab.state(lab.connect())
			close(rx.resume)
			res := u.await(t, intentDeadline, "the held retirement")
			p.stop()
			require.ErrorIs(t, res.err, tc.want)
			assert.Contains(t, res.err.Error(), tc.named)
			assert.Equal(t, 1, rx.retired(), "the receiver refused the submitted retirement")
			assert.Equal(t, added, lab.state(lab.connect()), "the refused retirement changed nothing")
			h.requireRetained(keep, f.p.vip)
		})
	}
}
