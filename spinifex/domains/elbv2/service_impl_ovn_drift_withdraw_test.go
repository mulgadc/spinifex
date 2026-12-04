//test:in-package — the elected withdrawal reads the marked owner through the
//unexported projectOVNFixtureWithdrawal and the package ovnCreateHarness.

package elbv2

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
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
	u := &resultUnpublisher{inner: &reconcile.GuardedNLBWriter{Receiver: rx, Topology: topo}, results: make(chan unpublishResult, 8)}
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
// unpublished, the next pass submits nothing, and the reservation stays.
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

	a.trigger <- struct{}{}
	again := u.await(t, nextPassDeadline, "the replay pass")
	require.NoError(t, again.err)
	assert.Greater(t, again.grant.Token.Generation, res.grant.Token.Generation, "a newer acquisition")
	assert.Equal(t, 1, rx.unpublished(), "the replay submits nothing")
	assert.Equal(t, after, lab.state(lab.connect()))
	a.stop()
	h.requireRetained(keep, vip)
	t.Logf("stamp-only: router %s state=%s at owner revision %d", lab.scope, after.Routers[0].ExternalIDs["spinifex:nlb_state"], wd.OwnerRevision)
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
	f := installedFixture{p: p, src: src, c: c, in: lab.policyInput(c, pl)}
	f.installed = lab.installed(src, c, pl)
	f.observed = lab.observe(c)
	return f
}

// A publication is held after its final read. The API marks the owner, and a
// withdrawal under a newer grant commits first. The held publication aborts,
// and its stage's retry accepts the unpublish with no write: no stale reopen.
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
	assert.Zero(t, rxA.unpublished(), "the retry accepts the unpublish without a write")
	assert.Equal(t, unpublished, lab.state(lab.connect()))
	a.stop()
	h.requireRetained(keep, f.p.vip)
}

// A publication is held after its final read and a withdrawal is held at the
// receiver. The older publication commits first, so the prepared withdrawal
// is refused. The withdrawal's retry closes the VIP, and its next pass
// submits nothing.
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
	again := uC.await(t, nextPassDeadline, "the converged pass")
	require.NoError(t, again.err)
	assert.Equal(t, 2, rxC.unpublished(), "the converged pass submits nothing")
	assert.Equal(t, closed, lab.state(lab.connect()))
	cl.stop()
	h.requireRetained(keep, f.p.vip)
}

// The unpublish of a VIP that is the last proxy ARP token commits and loses
// its reply. After a restart over the same stores the elected pass finds the
// key absent and the stamp unpublished, and accepts it with no submission.
func TestOVNFixtureDriftWithdraw_LostUnpublishResultIsAcceptedAfterRestart(t *testing.T) {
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
	assert.Equal(t, committed, lab.state(lab.connect()), "the same rows, contents, attachments and stamp")
	assert.Empty(t, lab.content(t.Context()).changes(content), "no Northbound row or reference changed")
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
