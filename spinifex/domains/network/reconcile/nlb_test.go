//test:in-package — the stage takes the unexported pass authority, and the
//drift tests drive runDriftCycle and driftLoop with compressed timings.

package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/mock"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nlbSource answers each read from next, and counts the reads.
type nlbSource struct {
	mu    sync.Mutex
	next  func(call int) (*NLBCandidate, error)
	calls int
}

func (s *nlbSource) NLBCandidate(context.Context) (*NLBCandidate, error) {
	s.mu.Lock()
	s.calls++
	call, next := s.calls, s.next
	s.mu.Unlock()
	return next(call)
}

func (s *nlbSource) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func steady(c *NLBCandidate, err error) *nlbSource {
	return &nlbSource{next: func(int) (*NLBCandidate, error) { return c, err }}
}

// nlbRecorder keeps every observed candidate and signals each one.
type nlbRecorder struct {
	mu   sync.Mutex
	seen []NLBCandidate
	ch   chan NLBCandidate
}

func newNLBRecorder() *nlbRecorder { return &nlbRecorder{ch: make(chan NLBCandidate, 16)} }

func (o *nlbRecorder) ObserveNLB(_ context.Context, c NLBCandidate) {
	o.mu.Lock()
	o.seen = append(o.seen, c)
	o.mu.Unlock()
	o.ch <- c
}

func (o *nlbRecorder) observed() []NLBCandidate {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]NLBCandidate(nil), o.seen...)
}

func (o *nlbRecorder) await(t *testing.T) NLBCandidate {
	t.Helper()
	select {
	case c := <-o.ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("no candidate was observed")
		return NLBCandidate{}
	}
}

func nlbCandidate(revision uint64) *NLBCandidate {
	return &NLBCandidate{
		AccountID: "000000000001", Region: "ap-southeast-2", LoadBalancerID: "0123456789abcdef",
		VpcID: "vpc-0a1b2c3d4e5f60718", SubnetID: "subnet-0a1b2c3d4e5f60718", OwnerRevision: revision,
		AllocationToken: "0123456789abcdef", VIP: "10.81.1.4",
		ListenerArn:    "arn:aws:elasticloadbalancing:ap-southeast-2:000000000001:listener/net/ovn-nlb/0123456789abcdef/fedcba9876543210",
		ListenerPort:   80,
		TargetGroupArn: "arn:aws:elasticloadbalancing:ap-southeast-2:000000000001:targetgroup/ovn-tg/0123456789abcdef",
		TargetPort:     8080, Digest: "digest-" + string(rune('a'+revision)),
		Targets:        []NLBTarget{{InstanceID: "i-00000000000000001", Port: 8080}},
		SecurityGroups: []string{"sg-0a1b2c3d4e5f60718"},
	}
}

// nlbJetStream is a server whose empty intent is complete, so only the stage
// under test can leave a pass incomplete.
func nlbJetStream(t *testing.T) (*nats.Conn, jetstream.JetStream) {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	seedTopologyBuckets(t, js)
	return nc, js
}

func nlbReconciler(t *testing.T, src NLBSource, obs NLBObserver) *reconciler {
	t.Helper()
	r, _ := newTestReconciler(t)
	r.nlb = &NLBStage{Source: src, Observer: obs}
	return r
}

// heldAuthority wins lease and returns the authority of that acquisition,
// bound to the sync stream it landed on.
func heldAuthority(t *testing.T, lease *kvsync.Lease) passAuthority {
	t.Helper()
	tok, err := lease.TryLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { lease.Unlock(context.Background(), tok) })
	stamp, err := lease.StreamStamp(t.Context())
	require.NoError(t, err)
	return passAuthority{lease: lease, token: tok, stream: stamp}
}

// warmSync opens the sync bucket as an earlier lease user on the node would.
func warmSync(t *testing.T, js jetstream.JetStream) {
	t.Helper()
	_, err := kvstore.OpenSyncBucket(js).KV(t.Context())
	require.NoError(t, err)
}

func TestNLBStage_ElectedDriftPassObservesTheConfirmedCandidate(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	src, obs := steady(nlbCandidate(3), nil), newNLBRecorder()

	_, err := runDriftCycle(t.Context(), nlbReconciler(t, src, obs), vpcdLease(js, "node-1"), js, "us-east-1a")
	require.NoError(t, err)
	require.Len(t, obs.observed(), 1)
	assert.Equal(t, *nlbCandidate(3), obs.observed()[0])
	assert.Equal(t, 2, src.count(), "one read and one re-read before the observation")
}

func TestNLBStage_MissingCandidateObservesNothing(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	src, obs := steady(nil, nil), newNLBRecorder()

	_, err := runDriftCycle(t.Context(), nlbReconciler(t, src, obs), vpcdLease(js, "node-1"), js, "us-east-1a")
	require.NoError(t, err, "a known missing candidate is not an incomplete pass")
	assert.Empty(t, obs.observed())
	assert.Equal(t, 1, src.count())
}

func TestNLBStage_ElectionLoserNeverReads(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	release, ok := AcquireLeader(t.Context(), vpcdLease(js, "other-node"))
	require.True(t, ok)
	defer release()
	src, obs := steady(nlbCandidate(3), nil), newNLBRecorder()

	_, err := runDriftCycle(t.Context(), nlbReconciler(t, src, obs), vpcdLease(js, "node-1"), js, "us-east-1a")
	require.NoError(t, err)
	assert.Zero(t, src.count())
	assert.Empty(t, obs.observed())
}

// Startup and the other unelected entry points carry no pass acquisition.
func TestNLBStage_NoAuthorityOutsideTheElectedPass(t *testing.T) {
	t.Parallel()
	src, obs := steady(nlbCandidate(3), nil), newNLBRecorder()
	r := nlbReconciler(t, src, obs)

	require.NoError(t, r.Reconcile(t.Context(), freshIntent(t)))
	require.NoError(t, r.ReconcileApplyOnly(t.Context(), freshIntent(t)))
	assert.Zero(t, src.count())
	assert.Empty(t, obs.observed())
}

// Incomplete input keeps the ordinary stages' effects and reports the pass
// incomplete, so the drift loop backs off.
func TestNLBStage_IncompleteInputKeepsOrdinaryWork(t *testing.T) {
	_, js := nlbJetStream(t)
	cases := map[string]*nlbSource{
		"unreadable": steady(nil, errors.New("injected owner failure")),
		"changed between reads": {next: func(call int) (*NLBCandidate, error) {
			return nlbCandidate(uint64(2 + call)), nil
		}},
		"gone on the re-read": {next: func(call int) (*NLBCandidate, error) {
			if call == 1 {
				return nlbCandidate(3), nil
			}
			return nil, nil
		}},
		"re-read fails": {next: func(call int) (*NLBCandidate, error) {
			if call == 1 {
				return nlbCandidate(3), nil
			}
			return nil, errors.New("injected re-read failure")
		}},
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			obs := newNLBRecorder()
			r, m := newTestReconciler(t)
			r.nlb = &NLBStage{Source: src, Observer: obs}
			intent := freshIntent(t)

			err := r.reconcileElected(t.Context(), intent, heldAuthority(t, NewLeaderLease(kvstore.OpenSyncBucket(js), KeyVPCDReconcile, "node-"+name)))
			require.ErrorIs(t, err, ErrPassIncomplete)
			assert.Contains(t, m.Routers, "vpc-"+intent.VPCs["vpc-a"].VPCID, "the VPC stage still ran")
			assert.Empty(t, obs.observed())
			assert.Equal(t, 5*time.Millisecond, shrunkDriftTiming(time.Second, 5*time.Millisecond).nextBackoff(0, err))
		})
	}
}

// syncOnly hides the leader sequence read of the bucket.
type syncOnly struct{ kvsync.KVStore }

func TestNLBStage_ConfirmsThePassAcquisition(t *testing.T) {
	_, js := nlbJetStream(t)

	t.Run("current", func(t *testing.T) {
		obs := newNLBRecorder()
		r := nlbReconciler(t, steady(nlbCandidate(3), nil), obs)
		auth := heldAuthority(t, NewLeaderLease(kvstore.OpenSyncBucket(js), "test.nlb.current", "node-1"))
		require.NoError(t, r.reconcileElected(t.Context(), freshIntent(t), auth))
		assert.Len(t, obs.observed(), 1)
	})

	t.Run("earlier acquisition", func(t *testing.T) {
		obs := newNLBRecorder()
		r := nlbReconciler(t, steady(nlbCandidate(3), nil), obs)
		lease := NewLeaderLease(kvstore.OpenSyncBucket(js), "test.nlb.stale", "node-1")
		old, err := lease.TryLock(t.Context())
		require.NoError(t, err)
		lease.Unlock(t.Context(), old)
		heldAuthority(t, lease)
		err = r.reconcileElected(t.Context(), freshIntent(t), passAuthority{lease: lease, token: old})
		require.ErrorIs(t, err, ErrPassIncomplete)
		assert.Empty(t, obs.observed())
	})

	t.Run("adopted by another process", func(t *testing.T) {
		obs := newNLBRecorder()
		r := nlbReconciler(t, steady(nlbCandidate(3), nil), obs)
		auth := heldAuthority(t, NewLeaderLease(kvstore.OpenSyncBucket(js), "test.nlb.adopted", "node-1"))
		heldAuthority(t, NewLeaderLease(kvstore.OpenSyncBucket(js), "test.nlb.adopted", "node-1"))
		err := r.reconcileElected(t.Context(), freshIntent(t), auth)
		require.ErrorIs(t, err, ErrPassIncomplete)
		assert.Empty(t, obs.observed())
	})

	t.Run("no leader authority", func(t *testing.T) {
		obs := newNLBRecorder()
		r := nlbReconciler(t, steady(nlbCandidate(3), nil), obs)
		lease := NewLeaderLease(&syncOnly{KVStore: kvstore.OpenSyncBucket(js)}, "test.nlb.unavailable", "node-1")
		tok, err := lease.TryLock(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { lease.Unlock(context.Background(), tok) })
		stamp, err := kvstore.OpenSyncBucket(js).StreamCreated(t.Context())
		require.NoError(t, err)
		err = r.reconcileElected(t.Context(), freshIntent(t), passAuthority{lease: lease, token: tok, stream: stamp})
		require.ErrorIs(t, err, ErrPassIncomplete)
		assert.Empty(t, obs.observed())
	})
}

// runNLBLoop runs the drift loop on tm with a lease of its own and returns a
// stop that waits for the loop to return.
func runNLBLoop(t *testing.T, rec Reconciler, nc *nats.Conn, startup error, tm driftTiming) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	lease := vpcdLease(testutil.NewJetStream(t, nc), "node-1")
	go func() {
		defer close(done)
		driftLoop(ctx, rec, nc, lease, "us-east-1a", startup, nil, tm)
	}()
	stop := sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(stop)
	return stop
}

func TestNLBStage_IncompleteInputRequeuesOnTheBackoff(t *testing.T) {
	t.Parallel()
	nc, _ := nlbJetStream(t)
	src := steady(nil, errors.New("injected owner failure"))
	runNLBLoop(t, nlbReconciler(t, src, newNLBRecorder()), nc, incompleteErr(), shrunkDriftTiming(10*time.Second, time.Millisecond))

	deadline := time.Now().Add(5 * time.Second)
	for src.count() < 4 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	assert.GreaterOrEqual(t, src.count(), 4, "an incomplete stage requeues on the backoff, not the resync")
}

// With no trigger and no intent change, the resync alone reads the newer
// snapshot after a restart.
func TestNLBStage_IdleResyncReadsTheNewerSnapshotAfterRestart(t *testing.T) {
	t.Parallel()
	nc, _ := nlbJetStream(t)
	tm := shrunkDriftTiming(50*time.Millisecond, time.Millisecond)

	obs := newNLBRecorder()
	stop := runNLBLoop(t, nlbReconciler(t, steady(nlbCandidate(3), nil), obs), nc, nil, tm)
	assert.Equal(t, uint64(3), obs.await(t).OwnerRevision)
	stop()

	restarted := newNLBRecorder()
	runNLBLoop(t, nlbReconciler(t, steady(nlbCandidate(4), nil), restarted), nc, nil, tm)
	got := restarted.await(t)
	assert.Equal(t, *nlbCandidate(4), got)
}

// sequenceHook calls before immediately ahead of the leader sequence read.
type sequenceHook struct {
	*kvstore.Bucket

	before func()
}

func (s *sequenceHook) LastSequence(ctx context.Context, key string) (uint64, error) {
	s.before()
	return s.Bucket.LastSequence(ctx, key)
}

// A source that hands out one object it keeps changing cannot pass the
// comparison, or change the value after the comparison.
func TestNLBStage_ComparesAndDeliversIndependentSamples(t *testing.T) {
	_, js := nlbJetStream(t)

	t.Run("changed in place on the re-read", func(t *testing.T) {
		shared, obs := nlbCandidate(3), newNLBRecorder()
		src := &nlbSource{next: func(call int) (*NLBCandidate, error) {
			if call == 2 {
				shared.Targets[0].Port = 1
			}
			return shared, nil
		}}
		r := nlbReconciler(t, src, obs)
		auth := heldAuthority(t, NewLeaderLease(kvstore.OpenSyncBucket(js), "test.nlb.in-place", "node-1"))
		require.ErrorIs(t, r.reconcileElected(t.Context(), freshIntent(t), auth), ErrPassIncomplete)
		assert.Empty(t, obs.observed())
	})

	t.Run("changed during the lease check", func(t *testing.T) {
		shared, obs := nlbCandidate(3), newNLBRecorder()
		r := nlbReconciler(t, &nlbSource{next: func(int) (*NLBCandidate, error) { return shared, nil }}, obs)
		store := &sequenceHook{Bucket: kvstore.OpenSyncBucket(js), before: func() {
			shared.OwnerRevision = 4
			shared.Targets[0].Port = 1
			shared.SecurityGroups[0] = "sg-0123456789abcdef0"
		}}
		auth := heldAuthority(t, NewLeaderLease(store, "test.nlb.during-check", "node-1"))
		require.NoError(t, r.reconcileElected(t.Context(), freshIntent(t), auth))
		require.Len(t, obs.observed(), 1)
		assert.Equal(t, *nlbCandidate(3), obs.observed()[0], "the observer gets the compared copy")
	})
}

// ovnState is a detached copy of the in-memory OVN rows and write counters.
type ovnState struct {
	rows     string
	routers  []string
	counters map[string]int
}

func snapshotOVN(t *testing.T, m *mock.Client) ovnState {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	rows, err := json.Marshal(map[string]any{
		"switches": m.Switches, "ports": m.Ports, "routers": m.Routers, "routerPorts": m.RouterPorts,
		"dhcp": m.DHCPOpts, "nats": m.NATs, "routes": m.StaticRoutes, "policies": m.LRPolicies,
		"portGroups": m.PortGroups, "acls": m.ACLs, "chassis": m.GatewayChassis, "addressSets": m.AddressSets,
	})
	assert.NoError(t, err)
	routers := make([]string, 0, len(m.Routers))
	for name := range m.Routers {
		routers = append(routers, name)
	}
	return ovnState{rows: string(rows), routers: routers, counters: map[string]int{
		"UpdateLogicalSwitchPort": m.UpdateLogicalSwitchPortCalls, "UpdateLogicalRouterPort": m.UpdateLogicalRouterPortCalls,
		"SetGatewayChassis": m.SetGatewayChassisCalls, "SetGatewayChassisPriorities": m.SetGatewayChassisPrioritiesCalls, "DeleteGatewayChassis": m.DeleteGatewayChassisCalls,
		"UpdateGatewayChassisPriority": m.UpdateGatewayChassisPriorityCalls, "AddACL": m.AddACLCalls,
		"ClearACL": m.ClearACLCalls, "ReplaceACL": m.ReplaceACLCalls, "EnsurePeeringLink": m.EnsurePeeringLinkCalls,
		"EnsureTransitGatewayLink": m.EnsureTransitGatewayLinkWrites, "SyncInterfaceRouteEntries": m.SyncInterfaceRouteEntriesWrites,
	}}
}

// The stage leaves the OVN as the ordinary stages left it, from its first read
// to the end of the pass, whether it observes or refuses the candidate.
func TestNLBStage_LeavesTheOVNAsTheOrdinaryStagesLeftIt(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		second     *NLBCandidate
		incomplete bool
		observed   int
	}{
		"accepted":              {second: nlbCandidate(3), observed: 1},
		"changed second sample": {second: nlbCandidate(4), incomplete: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, js := nlbJetStream(t)
			warmSync(t, js)
			seedKV(t, js, ec2vpc.KVBucketVPCs, "000000000001.vpc-state", ec2vpc.VPCRecord{
				VpcId: "vpc-state", CidrBlock: "10.9.0.0/16", AZ: "us-east-1a", VNI: 109,
			})
			r, m := newTestReconciler(t)
			var base ovnState
			src := &nlbSource{next: func(call int) (*NLBCandidate, error) {
				if call == 1 {
					base = snapshotOVN(t, m)
					return nlbCandidate(3), nil
				}
				return tc.second, nil
			}}
			obs := newNLBRecorder()
			r.nlb = &NLBStage{Source: src, Observer: obs}

			_, err := runDriftCycle(t.Context(), r, vpcdLease(js, "node-1"), js, "us-east-1a")
			if tc.incomplete {
				require.ErrorIs(t, err, ErrPassIncomplete)
			} else {
				require.NoError(t, err)
			}
			assert.Len(t, obs.observed(), tc.observed)
			assert.Equal(t, 2, src.count())
			assert.Contains(t, base.routers, "vpc-vpc-state", "the ordinary stages ran before the first read")
			final := snapshotOVN(t, m)
			assert.Equal(t, base.rows, final.rows, "the stage writes no OVN row")
			assert.Equal(t, base.counters, final.counters, "the stage makes no counted OVN write")
		})
	}
}
