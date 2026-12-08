//test:in-package — the stage source reads the unexported projectOVNFixture through the
//package ovnCreateHarness and its operation recorder.

package elbv2

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/reconcile"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nextPassDeadline bounds a wait for the drift loop's own next pass, which
// follows the loop's backoff floor after an incomplete pass.
const nextPassDeadline = 20 * time.Second

// heldSource blocks the read numbered holdAt until resume closes or the pass
// ends, after it closes reached. It counts every read and every read that
// returned without error.
type heldSource struct {
	inner   *fixtureNLBSource
	holdAt  int
	reached chan struct{}
	resume  chan struct{}

	mu    sync.Mutex
	calls int
	done  int
}

var _ reconcile.NLBSource = (*heldSource)(nil)

func newHeldSource(inner *fixtureNLBSource, holdAt int) *heldSource {
	return &heldSource{inner: inner, holdAt: holdAt, reached: make(chan struct{}), resume: make(chan struct{})}
}

func (s *heldSource) NLBCandidate(ctx context.Context) (*reconcile.NLBCandidate, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if call == s.holdAt {
		close(s.reached)
		select {
		case <-s.resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c, err := s.inner.NLBCandidate(ctx)
	if err == nil {
		s.mu.Lock()
		s.done++
		s.mu.Unlock()
	}
	return c, err
}

func (s *heldSource) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// completed is the number of reads that returned without error.
func (s *heldSource) completed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

// sequenceStore is the real sync bucket with its leader sequence reads counted.
// hook, when set, answers the next read in place of the bucket.
type sequenceStore struct {
	*kvstore.Bucket

	mu    sync.Mutex
	reads int
	hook  func(ctx context.Context, key string) (uint64, error)
}

func (s *sequenceStore) LastSequence(ctx context.Context, key string) (uint64, error) {
	s.mu.Lock()
	s.reads++
	hook := s.hook
	s.hook = nil
	s.mu.Unlock()
	if hook != nil {
		return hook(ctx, key)
	}
	return s.Bucket.LastSequence(ctx, key)
}

// sequenceRead is one leader sequence read that a hook reports to the test.
type sequenceRead struct {
	seq uint64
	err error
}

func (s *sequenceStore) readCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

// holdingRecorder records each observation and, when hold is set, blocks the
// observing pass until hold closes or the pass ends.
type holdingRecorder struct {
	seen chan reconcile.NLBCandidate
	hold chan struct{}
}

var _ reconcile.NLBObserver = (*holdingRecorder)(nil)

func newHoldingRecorder() *holdingRecorder {
	return &holdingRecorder{seen: make(chan reconcile.NLBCandidate, 8)}
}

func (r *holdingRecorder) ObserveNLB(ctx context.Context, c reconcile.NLBCandidate) {
	select {
	case r.seen <- c:
	case <-ctx.Done():
		return
	}
	if r.hold != nil {
		select {
		case <-r.hold:
		case <-ctx.Done():
		}
	}
}

func (r *holdingRecorder) await(t *testing.T, within time.Duration) reconcile.NLBCandidate {
	t.Helper()
	select {
	case c := <-r.seen:
		return c
	case <-time.After(within):
		t.Fatal("no candidate was observed")
		return reconcile.NLBCandidate{}
	}
}

func (r *holdingRecorder) requireNone(t *testing.T) {
	t.Helper()
	select {
	case c := <-r.seen:
		t.Fatalf("observed revision %d, want no observation", c.OwnerRevision)
	default:
	}
}

func awaitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(intentDeadline):
		t.Fatalf("%s did not happen", what)
	}
}

// requireOnlyReads asserts the calls since the last take only read the owner,
// slot and parent buckets.
func (h *ovnCreateHarness) requireOnlyReads() {
	h.t.Helper()
	for bucket, ops := range h.takeOps() {
		for _, op := range ops {
			assert.True(h.t, strings.HasPrefix(op, "Get ") || strings.HasPrefix(op, "LeaderGet "), "%s: %s is not a read", bucket, op)
		}
	}
}

// stageLoop is one drift loop of the concrete reconciler with the selected
// load balancer stage, under a vpcd lease over store.
type stageLoop struct {
	lease   *kvsync.Lease
	trigger chan<- struct{}
	stop    func()
}

func (h *ovnCreateHarness) stageLoop(src reconcile.NLBSource, obs reconcile.NLBObserver, store kvsync.KVStore) stageLoop {
	lease := reconcile.NewLeaderLease(store, reconcile.KeyVPCDReconcile, "vpcd-a")
	h.warmSync()
	trigger, stop := h.drift(networkReconciler(h.t, &reconcile.NLBStage{Source: src, Observer: obs}), lease)
	return stageLoop{lease: lease, trigger: trigger, stop: stop}
}

// An owner edit sealed between the two reads of a pass keeps the earlier
// revision from the observer, and the next pass gives the complete edit.
func TestOVNFixtureDriftStage_HeldOwnerEditIsNotObserved(t *testing.T) {
	h := newOVNCreateHarness(t)
	p := h.projected(true)
	h.restart()
	ipamKV := h.openVIPs()
	fixture := &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}
	first, err := fixture.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.NotNil(t, first)
	require.Equal(t, uint64(3), first.OwnerRevision)

	src := newHeldSource(fixture, 2)
	obs := newHoldingRecorder()
	store := &sequenceStore{Bucket: kvstore.OpenSyncBucket(h.js)}
	a := h.stageLoop(src, obs, store)
	h.takeOps()
	a.trigger <- struct{}{}
	awaitClosed(t, src.reached, "the first read of revision 3")
	h.requireOnlyReads()

	require.NoError(t, h.register(p.tgArn, tuple(h.running(3), 0)))
	edited := h.takeOps()[KVBucketELBv2]
	assert.Contains(t, strings.Join(edited, "\n"), "Update ", "the API edit wrote the owner")
	want, err := fixture.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.NotNil(t, want)
	require.Equal(t, uint64(4), want.OwnerRevision)
	require.Len(t, want.Targets, 3)
	h.takeOps()

	close(src.resume)
	got := obs.await(t, nextPassDeadline)
	assert.Equal(t, *want, got, "the next pass gives the complete edit")
	assert.GreaterOrEqual(t, src.count(), 4, "the edit was observed by a later pass, not the held one")
	assert.Equal(t, 1, store.readCount(), "the held pass refused before its lease check")
	a.stop()
	obs.requireNone(t)
	h.requireOnlyReads()
	assert.Zero(t, ipamKV.writeCount(), "the stage writes no IPAM")
}

// A newer acquisition by the same holder on another handle, held through the
// check of A, makes A record nothing while B observes the current candidate.
func TestOVNFixtureDriftStage_AdoptedLeaseRefusesTheEarlierPass(t *testing.T) {
	h := newOVNCreateHarness(t)
	p := h.projected(true)
	h.restart()
	ipamKV := h.openVIPs()
	fixture := &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}
	want, err := fixture.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.NotNil(t, want)

	ctx := t.Context()
	leader := kvstore.OpenSyncBucket(h.js)
	storeA := &sequenceStore{Bucket: kvstore.OpenSyncBucket(h.js)}
	checking, resumeA := make(chan sequenceRead, 1), make(chan struct{})
	checked := make(chan sequenceRead, 1)
	storeA.hook = func(ctx context.Context, key string) (uint64, error) {
		held, err := storeA.Bucket.LastSequence(ctx, key)
		checking <- sequenceRead{held, err}
		if err != nil {
			return 0, err
		}
		select {
		case <-resumeA:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		seq, err := storeA.Bucket.LastSequence(ctx, key)
		checked <- sequenceRead{seq, err}
		return seq, err
	}
	obsA := newHoldingRecorder()
	a := h.stageLoop(fixture, obsA, storeA)
	a.trigger <- struct{}{}
	var grantA uint64
	select {
	case read := <-checking:
		require.NoError(t, read.err, "the leader sequence at A's check")
		grantA = read.seq
	case <-time.After(intentDeadline):
		t.Fatal("A did not reach its lease check")
	}

	obsB := newHoldingRecorder()
	obsB.hold = make(chan struct{})
	releaseB := sync.OnceFunc(func() { close(obsB.hold) })
	defer releaseB()
	b := h.stageLoop(fixture, obsB, kvstore.OpenSyncBucket(h.js))
	b.trigger <- struct{}{}
	gotB := obsB.await(t, intentDeadline)
	assert.Equal(t, *want, gotB, "B observes the exact current candidate")
	assert.Equal(t, want.OwnerRevision, gotB.OwnerRevision)

	grantB, err := leader.LastSequence(ctx, reconcile.KeyVPCDReconcile)
	require.NoError(t, err)
	assert.Greater(t, grantB, grantA, "the leader holds B's newer grant")
	select {
	case <-a.lease.Lost():
		t.Fatal("A's loss channel closed; the adoption must not be visible to A locally")
	default:
	}
	assert.True(t, a.lease.Held(), "A still holds its acquisition locally")

	close(resumeA)
	select {
	case read := <-checked:
		require.NoError(t, read.err)
		assert.Equal(t, grantB, read.seq, "A checked while B held its grant")
	case <-time.After(intentDeadline):
		t.Fatal("A did not finish its lease check")
	}
	require.Eventually(t, func() bool { return !a.lease.Held() }, intentDeadline, 10*time.Millisecond, "A ends its pass")
	after, err := leader.LastSequence(ctx, reconcile.KeyVPCDReconcile)
	require.NoError(t, err)
	assert.Equal(t, grantB, after, "the release of A leaves the grant of B in place")
	a.stop()
	obsA.requireNone(t)

	releaseB()
	b.stop()
	obsB.requireNone(t)
	assert.Zero(t, ipamKV.writeCount(), "the stage writes no IPAM")
}

// A failed leader sequence read refuses the pass, and the next pass under the
// same lease observes the candidate.
func TestOVNFixtureDriftStage_SequenceReadFailureRefuses(t *testing.T) {
	h := newOVNCreateHarness(t)
	p := h.projected(true)
	h.restart()
	ipamKV := h.openVIPs()
	fixture := &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}
	want, err := fixture.NLBCandidate(t.Context())
	require.NoError(t, err)
	require.NotNil(t, want)

	store := &sequenceStore{Bucket: kvstore.OpenSyncBucket(h.js)}
	failed := make(chan error, 1)
	store.hook = func(_ context.Context, key string) (uint64, error) {
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := store.Bucket.LastSequence(gone, key)
		failed <- err
		return 0, err
	}
	obs := newHoldingRecorder()
	a := h.stageLoop(fixture, obs, store)
	h.takeOps()
	a.trigger <- struct{}{}
	select {
	case err := <-failed:
		require.Error(t, err, "the bucket refused the leader read")
	case <-time.After(intentDeadline):
		t.Fatal("the pass did not reach its lease check")
	}
	got := obs.await(t, nextPassDeadline)
	assert.Equal(t, *want, got)
	assert.Equal(t, 2, store.readCount(), "only the later pass confirmed its acquisition")
	a.stop()
	obs.requireNone(t)
	h.requireOnlyReads()
	assert.Zero(t, ipamKV.writeCount(), "the stage writes no IPAM")
}

// The same address released and reserved under another token while A is held
// is not the reservation A read, so A records nothing and leaves it alone.
func TestOVNFixtureDriftStage_ReusedAddressRefuses(t *testing.T) {
	h := newOVNCreateHarness(t)
	p := h.projected(true)
	h.restart()
	ipamKV := h.openVIPs()
	fixture := &fixtureNLBSource{svc: h.svc, arn: p.root.LoadBalancerArn, accountID: testAccountID}

	src := newHeldSource(fixture, 2)
	obs := newHoldingRecorder()
	store := &sequenceStore{Bucket: kvstore.OpenSyncBucket(h.js)}
	a := h.stageLoop(src, obs, store)
	a.trigger <- struct{}{}
	awaitClosed(t, src.reached, "the first read")

	ctx := t.Context()
	require.NoError(t, h.svc.ovn.vips.ReleaseVIP(ctx, h.subnetID, p.vip, p.root.LoadBalancerID))
	reused, err := h.svc.ovn.vips.ReserveVIP(ctx, h.subnetID, "10.81.1.0/24", "replacement-token")
	require.NoError(t, err)
	require.Equal(t, p.vip, reused, "the replacement holds the same address")
	require.Equal(t, 2, ipamKV.writeCount(), "the release and the reservation are the only setup writes")
	row, rev := h.ipamRow(h.subnetID)
	h.takeOps()

	close(src.resume)
	require.Eventually(t, func() bool { return src.count() >= 3 }, nextPassDeadline, 10*time.Millisecond, "the loop runs its next pass")
	a.stop()
	obs.requireNone(t)
	assert.Zero(t, store.readCount(), "no pass reached its lease check")
	assert.Equal(t, 2, ipamKV.writeCount(), "the stage writes no IPAM")
	after, afterRev := h.ipamRow(h.subnetID)
	assert.Equal(t, rev, afterRev, "the replacement is undisturbed")
	assert.Equal(t, row, after)
	assert.Equal(t, []ec2vpc.IPEntry{{IP: p.vip, Purpose: ec2vpc.PurposeLBVIP, OwnerID: "replacement-token"}}, after.Allocated)
	h.requireOnlyReads()
}
