//test:in-package — the stage takes the unexported pass authority and
//runDriftCycle, and the writer cases read the unexported stamp keys.

package reconcile

import (
	"context"
	"errors"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeReceiver answers reads from fixed rows and records each write.
type fakeReceiver struct {
	mu       sync.Mutex
	routers  []ovn.NLBRouter
	lbs      []ovn.NLBLoadBalancer
	applyErr error
	applied  []ovn.NLBWrite
}

var _ NLBReceiver = (*fakeReceiver)(nil)

func (f *fakeReceiver) ReadRouters(_ context.Context, name string) ([]ovn.NLBRouter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ovn.NLBRouter
	for _, r := range f.routers {
		if r.Name == name {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeReceiver) ReadLoadBalancers(_ context.Context, key, value string) ([]ovn.NLBLoadBalancer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ovn.NLBLoadBalancer
	for _, lb := range f.lbs {
		if lb.ExternalIDs[key] == value {
			out = append(out, lb)
		}
	}
	return out, nil
}

func (f *fakeReceiver) Apply(_ context.Context, wr ovn.NLBWrite) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = append(f.applied, wr)
	return "lb-uuid", f.applyErr
}

func (f *fakeReceiver) writes() []ovn.NLBWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ovn.NLBWrite(nil), f.applied...)
}

var testStream = kvsync.StreamStamp{Stream: "KV_spinifex-sync", Created: time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)}

const testBackend = "10.81.1.21"

// seededReceiver holds the service router of c as the fixture seeds it.
func seededReceiver(c NLBCandidate, stream kvsync.StreamStamp) *fakeReceiver {
	name, ids := NLBServiceRouterSeed(c, stream)
	return &fakeReceiver{routers: []ovn.NLBRouter{{UUID: "router-uuid", Name: name, ExternalIDs: ids}}}
}

func guardedWriter(rx NLBReceiver) *GuardedNLBWriter {
	return &GuardedNLBWriter{Receiver: rx, Backends: map[string]string{"i-00000000000000001": testBackend}}
}

// recordingWriter keeps what the stage hands it and answers with err after
// running before, when set.
type recordingWriter struct {
	mu      sync.Mutex
	got     []NLBCandidate
	grants  []NLBGrant
	before  func(recheck func(context.Context) error) error
	results []error
}

func (w *recordingWriter) WriteNLB(ctx context.Context, c NLBCandidate, grant NLBGrant, recheck func(context.Context) error) error {
	var err error
	if w.before != nil {
		err = w.before(recheck)
	} else {
		err = recheck(ctx)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.got, w.grants, w.results = append(w.got, c), append(w.grants, grant), append(w.results, err)
	return err
}

func writerReconciler(t *testing.T, src NLBSource, w NLBWriter) *reconciler {
	t.Helper()
	r, _ := newTestReconciler(t)
	r.nlb = &NLBStage{Source: src, Writer: w}
	return r
}

func TestNLBStage_WriterGetsTheConfirmedCandidateAndGrant(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	lease := vpcdLease(js, "node-1")
	var holder string
	var rev uint64
	w := &recordingWriter{before: func(recheck func(context.Context) error) error {
		holder, rev = holderAt(t, kvstore.OpenSyncBucket(js), KeyVPCDReconcile)
		return recheck(t.Context())
	}}

	_, err := runDriftCycle(t.Context(), writerReconciler(t, steady(nlbCandidate(3), nil), w), lease, js, "us-east-1a")
	require.NoError(t, err)
	require.Len(t, w.got, 1)
	assert.Equal(t, *nlbCandidate(3), w.got[0])
	require.NoError(t, w.results[0], "the recheck before the write passed")

	assert.Equal(t, kvsync.Token{Holder: holder, Generation: rev}, w.grants[0].Token)
	stamp, err := lease.StreamStamp(t.Context())
	require.NoError(t, err)
	assert.True(t, stamp.Matches(w.grants[0].Stream), "the grant carries the bound sync stream")
}

// Each refusal from the guarded writer, including both receiver guards,
// leaves the elected pass incomplete.
func TestNLBStage_WriterRefusalLeavesThePassIncomplete(t *testing.T) {
	t.Parallel()
	for _, refusal := range []error{ovn.ErrNLBStaleAuthority, ovn.ErrNLBEffectDrift, ovn.ErrNLBWriteUnknown} {
		t.Run(refusal.Error(), func(t *testing.T) {
			t.Parallel()
			_, js := nlbJetStream(t)
			warmSync(t, js)
			lease := vpcdLease(js, "node-1")
			stream, err := lease.StreamStamp(t.Context())
			require.NoError(t, err)
			rx := seededReceiver(*nlbCandidate(3), stream)
			rx.applyErr = refusal

			_, err = runDriftCycle(t.Context(), writerReconciler(t, steady(nlbCandidate(3), nil), guardedWriter(rx)), lease, js, "us-east-1a")
			require.ErrorIs(t, err, ErrPassIncomplete)
			require.Len(t, rx.writes(), 1, "the refusal came from the submitted write")
		})
	}
}

// A candidate that changes after preparation fails the recheck, so the
// prepared write is never submitted.
func TestNLBStage_RecheckRefusesACandidateChangedBeforeTheWrite(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	lease := vpcdLease(js, "node-1")
	stream, err := lease.StreamStamp(t.Context())
	require.NoError(t, err)
	rx := seededReceiver(*nlbCandidate(3), stream)
	src := &nlbSource{next: func(call int) (*NLBCandidate, error) {
		if call <= 2 {
			return nlbCandidate(3), nil
		}
		return nlbCandidate(4), nil
	}}

	_, err = runDriftCycle(t.Context(), writerReconciler(t, src, guardedWriter(rx)), lease, js, "us-east-1a")
	require.ErrorIs(t, err, ErrPassIncomplete)
	assert.Equal(t, 3, src.count(), "two samples and the recheck")
	assert.Empty(t, rx.writes())
}

// A newer acquisition by the same holder on another handle after the first
// confirmation fails the recheck.
func TestNLBStage_RecheckRefusesAnAdoptedGrant(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	lease := vpcdLease(js, "node-1")
	other := vpcdLease(js, "node-1")
	w := &recordingWriter{before: func(recheck func(context.Context) error) error {
		tok, err := other.TryLock(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { other.Unlock(context.Background(), tok) })
		return recheck(t.Context())
	}}

	_, err := runDriftCycle(t.Context(), writerReconciler(t, steady(nlbCandidate(3), nil), w), lease, js, "us-east-1a")
	require.ErrorIs(t, err, ErrPassIncomplete)
	require.Len(t, w.results, 1)
	require.ErrorIs(t, w.results[0], kvsync.ErrLost)
}

func TestNLBStage_ObserverAndWriterBothRun(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	obs, w := newNLBRecorder(), &recordingWriter{}
	r, _ := newTestReconciler(t)
	r.nlb = &NLBStage{Source: steady(nlbCandidate(3), nil), Observer: obs, Writer: w}

	_, err := runDriftCycle(t.Context(), r, vpcdLease(js, "node-1"), js, "us-east-1a")
	require.NoError(t, err)
	assert.Equal(t, []NLBCandidate{*nlbCandidate(3)}, obs.observed())
	assert.Equal(t, []NLBCandidate{*nlbCandidate(3)}, w.got)
}

// editingObserver changes the slices of each candidate it receives.
type editingObserver struct{}

func (editingObserver) ObserveNLB(_ context.Context, c NLBCandidate) {
	c.Targets[0].Port = 9999
	c.SecurityGroups[0] = "sg-edited"
}

func TestNLBStage_ObserverEditCannotChangeTheWrite(t *testing.T) {
	t.Parallel()
	_, js := nlbJetStream(t)
	warmSync(t, js)
	w := &recordingWriter{}
	r, _ := newTestReconciler(t)
	r.nlb = &NLBStage{Source: steady(nlbCandidate(3), nil), Observer: editingObserver{}, Writer: w}

	_, err := runDriftCycle(t.Context(), r, vpcdLease(js, "node-1"), js, "us-east-1a")
	require.NoError(t, err)
	require.Len(t, w.got, 1)
	assert.Equal(t, *nlbCandidate(3), w.got[0], "the writer gets the checked candidate")
	require.NoError(t, w.results[0], "the recheck compares the checked candidate")
}

// The guarded writer prepares from its reads and refuses evidence it cannot
// order after, before it rechecks or submits anything.
func TestGuardedNLBWriter_Decisions(t *testing.T) {
	c := *nlbCandidate(3)
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	name, _ := NLBServiceRouterSeed(c, testStream)
	effect := func(digest, backend string) ovn.NLBLoadBalancer {
		tcp := "tcp"
		return ovn.NLBLoadBalancer{
			UUID: "lb-1", Name: name, Vips: map[string]string{"10.81.1.4:80": backend + ":8080"}, Protocol: &tcp,
			ExternalIDs: map[string]string{nlbKeyScope: name, nlbKeyDigest: digest},
		}
	}
	// written is the receiver after a write of c at generation gen.
	written := func(gen uint64, lb ovn.NLBLoadBalancer) *fakeReceiver {
		rev := c.OwnerRevision
		if lb.ExternalIDs[nlbKeyDigest] == nlbCandidate(2).Digest {
			rev = 2
		}
		ids := nlbStamp(name, c.AllocationToken, rev, kvsync.Token{Holder: "node-1", Generation: gen}, testStream)
		return &fakeReceiver{
			routers: []ovn.NLBRouter{{UUID: "router-uuid", Name: name, LoadBalancer: []string{lb.UUID}, ExternalIDs: ids}},
			lbs:     []ovn.NLBLoadBalancer{lb},
		}
	}
	// empty is c with no targets, sealed at the same revision with its own digest.
	empty := c.clone()
	empty.Targets, empty.Digest = nil, "digest-empty"
	emptyLB := effect(empty.Digest, testBackend)
	emptyLB.Vips = map[string]string{}
	noDigest := effect(c.Digest, testBackend)
	delete(noDigest.ExternalIDs, nlbKeyDigest)
	editStamp := func(rx *fakeReceiver, edit func(map[string]string)) *fakeReceiver {
		ids := maps.Clone(rx.routers[0].ExternalIDs)
		edit(ids)
		rx.routers[0].ExternalIDs = ids
		return rx
	}

	tests := []struct {
		name  string
		rx    *fakeReceiver
		cand  NLBCandidate
		grant NLBGrant
		want  error
		write bool
	}{
		{"create on the seeded router", seededReceiver(c, testStream), c, grant, nil, true},
		{"update drifted content at the same revision", written(30, effect(c.Digest, "10.81.1.99")), c, grant, nil, true},
		{"update to a newer revision", written(30, effect(nlbCandidate(2).Digest, testBackend)), c, grant, nil, true},
		{"exact effect present", written(30, effect(c.Digest, testBackend)), c, grant, nil, false},
		{"exact effect present under a newer grant", written(50, effect(c.Digest, testBackend)), c, grant, nil, false},
		{"missing router", &fakeReceiver{}, c, grant, ErrNLBEvidence, false},
		{"two routers with the name", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.routers = append(rx.routers, rx.routers[0])
			rx.routers[1].UUID = "router-2"
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"withdrawn router", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyState] = nlbStateWithdrawn }), c, grant, ErrNLBEvidence, false},
		{"foreign scope", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyScope] = "other" }), c, grant, ErrNLBEvidence, false},
		{"another allocation", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyAllocation] = "other" }), c, grant, ErrNLBEvidence, false},
		{"another sync stream", seededReceiver(c, kvsync.StreamStamp{Stream: testStream.Stream, Created: testStream.Created.Add(time.Second)}), c, grant, ErrNLBEvidence, false},
		{"malformed stamp", editStamp(seededReceiver(c, testStream), func(m map[string]string) { delete(m, nlbKeyGrantGeneration) }), c, grant, ErrNLBEvidence, false},
		{"older owner revision", written(30, effect(c.Digest, testBackend)), *nlbCandidate(2), grant, ErrNLBOlder, false},
		{"same revision with another digest", written(30, effect("other-digest", testBackend)), c, grant, ErrNLBEvidence, false},
		{"router occupied on create", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.routers[0].LoadBalancer = []string{"foreign-lb"}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"two scoped load balancers", func() *fakeReceiver {
			rx := written(30, effect(c.Digest, "10.81.1.99"))
			second := effect(c.Digest, "10.81.1.99")
			second.UUID = "lb-2"
			rx.lbs = append(rx.lbs, second)
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"scoped load balancer not exactly attached", func() *fakeReceiver {
			rx := written(30, effect(c.Digest, "10.81.1.99"))
			rx.routers[0].LoadBalancer = []string{"lb-1", "foreign-lb"}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"grant not newer than the stamp", written(40, effect(c.Digest, "10.81.1.99")), c, grant, ErrNLBOlder, false},
		{"realized stamp with its load balancer and attachment missing", func() *fakeReceiver {
			rx := written(30, effect(c.Digest, testBackend))
			rx.routers[0].LoadBalancer, rx.lbs = nil, nil
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"effect attached to a seeded router", func() *fakeReceiver {
			rx := seededReceiver(c, testStream)
			rx.routers[0].LoadBalancer = []string{"lb-1"}
			rx.lbs = []ovn.NLBLoadBalancer{effect(c.Digest, "10.81.1.99")}
			return rx
		}(), c, grant, ErrNLBEvidence, false},
		{"seed stamp with a grant holder", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyGrantHolder] = "node-1" }), c, grant, ErrNLBEvidence, false},
		{"owner revision without a grant", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyOwnerRevision] = "3" }), c, grant, ErrNLBEvidence, false},
		{"unrecognized router state", editStamp(seededReceiver(c, testStream), func(m map[string]string) { m[nlbKeyState] = "draining" }), c, grant, ErrNLBEvidence, false},
		{"update to an empty target set", written(30, effect(nlbCandidate(2).Digest, testBackend)), empty, grant, nil, true},
		{"create with an empty first snapshot", seededReceiver(c, testStream), empty, grant, nil, true},
		{"empty target set already present", written(30, emptyLB), empty, grant, nil, false},
		{"newer candidate over an attached load balancer with no digest", written(30, noDigest), *nlbCandidate(4), grant, ErrNLBEvidence, false},
		{"same revision over an attached load balancer with no digest", written(30, noDigest), c, grant, ErrNLBEvidence, false},
		{"target without a backend address", seededReceiver(c, testStream), func() NLBCandidate {
			o := c.clone()
			o.Targets = append(o.Targets, NLBTarget{InstanceID: "i-00000000000000009", Port: 8080})
			return o
		}(), grant, ErrNLBEvidence, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rechecks := 0
			before := receiverRows(tt.rx)
			err := guardedWriter(tt.rx).WriteNLB(t.Context(), tt.cand, tt.grant, func(context.Context) error {
				rechecks++
				return nil
			})
			if tt.want != nil {
				require.ErrorIs(t, err, tt.want)
				for _, other := range []error{ErrNLBEvidence, ErrNLBOlder} {
					if !errors.Is(other, tt.want) {
						require.NotErrorIs(t, err, other)
					}
				}
			} else {
				require.NoError(t, err)
			}
			writes := tt.rx.writes()
			if !tt.write {
				assert.Empty(t, writes)
				assert.Zero(t, rechecks, "no write, no recheck")
				return
			}
			require.Len(t, writes, 1)
			assert.Equal(t, 1, rechecks)
			wr := writes[0]
			assert.Equal(t, before.routers[0], wr.Router, "the write is guarded by the router as read")
			assert.Equal(t, nlbStamp(name, c.AllocationToken, tt.cand.OwnerRevision, grant.Token, testStream), wr.Stamp)
			wantVips := map[string]string{"10.81.1.4:80": testBackend + ":8080"}
			if len(tt.cand.Targets) == 0 {
				wantVips = map[string]string{}
			}
			assert.Equal(t, wantVips, wr.Effect.Vips)
			assert.Equal(t, map[string]string{nlbKeyScope: name, nlbKeyDigest: tt.cand.Digest}, wr.Effect.ExternalIDs)
			if len(before.lbs) == 0 {
				assert.Nil(t, wr.Current)
			} else {
				require.NotNil(t, wr.Current)
				assert.Equal(t, before.lbs[0], *wr.Current, "an update is guarded by the load balancer as read")
			}
		})
	}
}

func receiverRows(f *fakeReceiver) fakeReceiver {
	return fakeReceiver{routers: append([]ovn.NLBRouter(nil), f.routers...), lbs: append([]ovn.NLBLoadBalancer(nil), f.lbs...)}
}

// A failed recheck stops the prepared write.
func TestGuardedNLBWriter_RecheckFailureSubmitsNothing(t *testing.T) {
	c := *nlbCandidate(3)
	rx := seededReceiver(c, testStream)
	lost := errors.New("lost")
	err := guardedWriter(rx).WriteNLB(t.Context(), c, NLBGrant{Token: kvsync.Token{Generation: 9}, Stream: testStream},
		func(context.Context) error { return lost })
	require.ErrorIs(t, err, lost)
	assert.Empty(t, rx.writes())
}
