//test:in-package — the recovery cases reopen the unexported ELBv2 stores through the
//package ovnCreateHarness and read the candidate through projectOVNFixture.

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
	"github.com/aws/aws-sdk-go/service/elbv2"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/stretchr/testify/require"
)

// lostResult commits through the real receiver and then loses the first
// successful result, as a reply dropped after the commit would.
type lostResult struct {
	*gatedReceiver

	dropped atomic.Bool
}

var _ reconcile.NLBReceiver = (*lostResult)(nil)

func (l *lostResult) Apply(ctx context.Context, wr ovn.NLBWrite) (string, error) {
	uuid, err := l.gatedReceiver.Apply(ctx, wr)
	if err == nil && l.dropped.CompareAndSwap(false, true) {
		return "", fmt.Errorf("%w: result lost after the commit", ovn.ErrNLBWriteUnknown)
	}
	return uuid, err
}

// failedPasses returns each drift pass the loop logged as failed.
func (l *lockedLog) failedPasses() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for line := range strings.SplitSeq(l.buf.String(), "\n") {
		if strings.Contains(line, `msg="reconcile/drift: reconcile failed"`) {
			out = append(out, line)
		}
	}
	return out
}

// slowResync keeps the drift loop from a resync pass until a test sets a
// shorter interval. It changes package defaults, so its callers are serial.
func slowResync(t *testing.T) {
	saved := reconcile.DriftInterval
	t.Cleanup(func() { reconcile.DriftInterval = saved }) //nolint:reassign // restoring the resync interval captured above
	reconcile.DriftInterval = time.Hour                   //nolint:reassign // test-local resync interval, restored in cleanup; the test is serial
}

// A target edit returns with its revision sealed while the writer is held
// before submission. After the stores and the Northbound client reopen, the
// idle resync writes the sealed revision to the same load balancer.
func TestOVNFixtureDriftWrite_APIEditReturnsWhileTheWriterIsHeld(t *testing.T) {
	slowResync(t)
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, c := h.writeFixture()
	lab.seed(c)
	third := h.running(3)

	rxA := lab.receiver()
	rxA.holdApply = true
	wA, a := h.writerLoop(src, rxA)
	a.trigger <- struct{}{}
	awaitClosed(t, rxA.reached, "A's submission")

	ctx, cancel := context.WithTimeout(t.Context(), intentDeadline)
	_, err := h.svc.RegisterTargets(ctx, &elbv2.RegisterTargetsInput{
		TargetGroupArn: aws.String(p.tgArn), Targets: descs(tuple(third, 0)),
	}, testAccountID)
	cancel()
	require.NoError(t, err, "the target edit returns while the writer is held")
	sealed, err := src.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.NotNil(t, sealed)
	require.Equal(t, c.OwnerRevision+1, sealed.OwnerRevision, "the edit sealed a higher revision")
	require.Len(t, sealed.Targets, 3)
	assert.Empty(t, wA.results, "the writer is still held")
	held := lab.state(lab.connect())
	require.Len(t, held.Routers, 1)
	assert.Empty(t, held.Routers[0].LoadBalancer, "nothing is committed while the writer is held")
	assert.Empty(t, held.LBs)

	close(rxA.resume)
	resA := wA.await(t, intentDeadline, "A's held pass")
	require.NoError(t, resA.err, "the prepared write commits before any newer receiver advance")
	a.stop()
	earlier := lab.requireWritten(rxA.NLBWriter, c, resA.grant, firstBackends)

	h.restart()
	h.openVIPs()
	reopened := &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}
	reopenedCandidate, err := reopened.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.Equal(t, sealed, reopenedCandidate, "the reopened stores hold the sealed edit")
	h.takeOps()

	logs := captureDriftLog(t)
	reconcile.DriftInterval = 300 * time.Millisecond //nolint:reassign // test-local resync interval, restored in cleanup; the test is serial
	rxB := lab.receiver()
	rxB.holdApply = true
	wB, b := h.writerLoop(reopened, rxB)
	awaitClosed(t, rxB.reached, "the resync pass's submission")
	assert.Equal(t, []string{"startup"}, logs.driftPasses(), "only the startup seed completed before the write")
	close(rxB.resume)
	resB := wB.await(t, intentDeadline, "the resync pass")
	require.NoError(t, resB.err)
	require.Eventually(t, func() bool { return len(logs.driftPasses()) >= 2 }, intentDeadline, 10*time.Millisecond,
		"the applying pass completes")
	b.stop()
	passes := logs.driftPasses()
	assert.Equal(t, "resync", passes[1], "the applying pass was the resync")
	for _, trigger := range passes[1:] {
		assert.Equal(t, "resync", trigger, "no watched write, retry deadline or explicit trigger woke the loop")
	}
	assert.Empty(t, logs.failedPasses())
	assert.Equal(t, 1, rxB.applied(), "one write of the sealed revision")

	got := lab.requireWritten(lab.connect(), reopenedCandidate, resB.grant, firstBackends+",10.81.1.23:8080")
	assert.Greater(t, resB.grant.Token.Generation, resA.grant.Token.Generation)
	assert.Equal(t, earlier.Routers[0].UUID, got.Routers[0].UUID, "the same service router")
	assert.Equal(t, earlier.LBs[0].UUID, got.LBs[0].UUID, "the same load balancer row")
	assert.Equal(t, earlier.Control, got.Control)
	assert.Equal(t, earlier.CtrlLBs, got.CtrlLBs)
	h.requireOnlyReads()
}

// The real commit succeeds and its result is lost. The elected pass is
// incomplete. After the stores and the Northbound client reopen, the next pass
// finds the committed effect and submits nothing.
func TestOVNFixtureDriftWrite_LostResultRecoversWithoutAMutation(t *testing.T) {
	slowResync(t)
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, c := h.writeFixture()
	lab.seed(c)

	logs := captureDriftLog(t)
	rxA := &lostResult{gatedReceiver: lab.receiver()}
	wA, a := h.writerLoop(src, rxA)
	a.trigger <- struct{}{}
	resA := wA.await(t, intentDeadline, "the write that loses its result")
	require.ErrorIs(t, resA.err, ovn.ErrNLBWriteUnknown)
	require.Eventually(t, func() bool { return len(logs.failedPasses()) > 0 }, intentDeadline, 10*time.Millisecond,
		"the elected pass reports its outcome")
	a.stop()
	failed := logs.failedPasses()
	require.Len(t, failed, 1)
	assert.Contains(t, failed[0], reconcile.ErrPassIncomplete.Error(), "the elected pass is incomplete")
	assert.Len(t, logs.driftPasses(), 2, "the startup seed and the one elected pass")
	assert.Empty(t, wA.results, "that pass made the only write call")
	assert.Equal(t, 1, rxA.applied())

	committed := lab.requireWritten(lab.connect(), c, resA.grant, firstBackends)
	t.Logf("committed before reopening: router %s attaches %v, load balancer %s vips %v stamp %v",
		committed.Routers[0].UUID, committed.Routers[0].LoadBalancer, committed.LBs[0].UUID, committed.LBs[0].Vips,
		committed.Routers[0].ExternalIDs)

	h.restart()
	h.openVIPs()
	reopened := &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}
	h.takeOps()
	rxB := lab.receiver()
	wB, b := h.writerLoop(reopened, rxB)
	b.trigger <- struct{}{}
	resB := wB.await(t, intentDeadline, "the pass over the reopened stores")
	require.NoError(t, resB.err)
	b.stop()
	assert.Greater(t, resB.grant.Token.Generation, resA.grant.Token.Generation, "a fresh acquisition")
	assert.Zero(t, rxB.applied(), "the recovery submits no mutation")

	after := lab.state(lab.connect())
	assert.Equal(t, committed, after, "the same rows, contents, attachment and stamp")
	require.Len(t, after.LBs, 1, "exactly one scoped load balancer")
	assert.Equal(t, committed.LBs[0].UUID, after.LBs[0].UUID)
	assert.Equal(t, []string{committed.LBs[0].UUID}, after.Routers[0].LoadBalancer)
	h.requireOnlyReads()
}

// The guarded publication commits the VIP route and the proxy ARP entry, and
// its result is lost. After the stores and the Northbound client reopen, a
// fresh elected pass with the same observation finds the published VIP and
// submits nothing. The withdrawal keeps the seeded proxy entry and routes.
func TestOVNFixtureDriftPublish_LostResultRecoversWithoutAMutation(t *testing.T) {
	slowResync(t)
	h := newOVNCreateHarness(t)
	lab := newNLBLab(h)
	p, src, _ := h.writeFixture()
	c := h.oneTarget(p, src)
	lab.seed(c)
	pl := lab.seedPolicy(c)
	in := lab.policyInput(c, pl)
	installed := lab.installed(src, c, pl)
	observed := lab.observe(c)

	logs := captureDriftLog(t)
	rxA := &lostResult{gatedReceiver: lab.receiver()}
	wA, a := h.observedLoop(src, rxA, in, observed)
	a.trigger <- struct{}{}
	resA := wA.await(t, intentDeadline, "the publication that loses its result")
	require.ErrorIs(t, resA.err, ovn.ErrNLBWriteUnknown)
	require.Eventually(t, func() bool { return len(logs.failedPasses()) > 0 }, intentDeadline, 10*time.Millisecond,
		"the elected pass reports its outcome")
	a.stop()
	failed := logs.failedPasses()
	require.Len(t, failed, 1)
	assert.Contains(t, failed[0], reconcile.ErrPassIncomplete.Error(), "the elected pass is incomplete")
	assert.Empty(t, wA.results, "that pass made the only write call")
	assert.Equal(t, 1, rxA.applied())

	committed := lab.state(lab.connect())
	rest := lab.requirePublished(committed, c, seedProxy)
	lab.requireEffect(rest, c, resA.grant, lab.policyBackend())
	assert.Equal(t, installed.Graph, rest.Graph, "the commit added only the VIP route to the scoped rows")
	assert.Equal(t, installed.Tenant, rest.Tenant, "the tenant router gained only the VIP route")
	route := lab.vipRouteRows(c)
	require.Len(t, route, 1)
	content := lab.content(t.Context())
	t.Logf("committed before reopening: route %v on %s, mapped port arp_proxy=%q", route[0]["_uuid"], lab.tenant,
		lab.mappedOptions().(ovsdb.OvsMap).GoMap["arp_proxy"])

	h.restart()
	h.openVIPs()
	reopened := &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}
	again, err := reopened.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.Equal(t, c, again, "the reopened stores hold the published candidate")
	require.Equal(t, observed, lab.observe(c), "the observation still matches the installed policy")
	h.takeOps()
	rxB := lab.receiver()
	wB, b := h.observedLoop(reopened, rxB, in, observed)
	b.trigger <- struct{}{}
	resB := wB.await(t, intentDeadline, "the pass over the reopened stores")
	require.NoError(t, resB.err)
	b.stop()
	assert.Greater(t, resB.grant.Token.Generation, resA.grant.Token.Generation, "a fresh acquisition")
	assert.Zero(t, rxB.applied(), "the recovery submits no mutation")

	after := lab.state(lab.connect())
	assert.Equal(t, committed, after, "the same rows, contents, attachments and stamp")
	assert.Empty(t, lab.content(t.Context()).changes(content), "no Northbound row or reference changed")
	assert.Equal(t, route, lab.vipRouteRows(c), "the same single VIP route row")
	require.Len(t, after.Tenant, 1)
	vip := route[0]["_uuid"].(ovsdb.UUID).GoUUID
	assert.Len(t, slices.DeleteFunc(slices.Clone(after.Tenant[0].StaticRoutes), func(id string) bool { return id != vip }), 1,
		"the tenant router attaches the VIP route once")
	assert.Len(t, after.Tenant[0].StaticRoutes, len(installed.Tenant[0].StaticRoutes)+1, "no duplicate tenant route")
	assert.Equal(t, lab.proxyOptions(c, seedProxy+" "+c.VIP), lab.mappedOptions(), "the proxy ARP value holds the VIP once")
	require.Len(t, after.LBs, 1, "exactly one scoped load balancer")
	assert.Equal(t, []string{after.LBs[0].UUID}, after.Routers[0].LoadBalancer, "the original attachment")
	h.requireOnlyReads()

	ordinary := lab.rawRows("Logical_Router_Static_Route", "_uuid", ovsdb.UUID{GoUUID: lab.tenantRoute(installed)})
	lab.withdrawVIP(after, c)
	lab.requireClosedVIP(c)
	assert.Empty(t, lab.vipRouteRows(c), "the withdrawal leaves no route row to the VIP")
	assert.Equal(t, lab.proxyOptions(c, seedProxy), lab.mappedOptions(), "the seeded proxy entry and the router port option stay")
	assert.Equal(t, ordinary, lab.rawRows("Logical_Router_Static_Route", "_uuid", ovsdb.UUID{GoUUID: lab.tenantRoute(installed)}),
		"the unrelated tenant route stays")
	withdrawn := lab.state(lab.connect())
	assert.Equal(t, after.Routers, withdrawn.Routers, "the withdrawal keeps the witness")
	withdrawn.Routers = installed.Routers
	assert.Equal(t, installed, withdrawn, "the withdrawal removes only the test-owned VIP route and responder")
}
