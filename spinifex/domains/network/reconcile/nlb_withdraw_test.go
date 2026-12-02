//test:in-package — the withdrawal cases build the receiver from the unexported
//stamp helpers and run the stage through the unexported pass authority.

package reconcile

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// marked is the withdrawal of the test mapping at owner revision rev.
func marked(rev uint64) NLBWithdrawal {
	c := nlbCandidate(rev)
	return NLBWithdrawal{AccountID: c.AccountID, Region: c.Region, LoadBalancerID: c.LoadBalancerID, VpcID: c.VpcID,
		SubnetID: c.SubnetID, OwnerRevision: rev, AllocationToken: c.AllocationToken, VIP: c.VIP}
}

// livePublished is the receiver after a live write of revision 3 under grant
// 30 that published the VIP beside an unrelated proxy entry.
func livePublished() *fakeReceiver {
	c := *nlbCandidate(3)
	return published(publishable(c, proxyOptions(c, "10.81.1.77 10.81.1.4")), c)
}

// unpublishedAt gives rx the stamp an unpublish of wd under grant leaves.
func unpublishedAt(rx *fakeReceiver, wd NLBWithdrawal, grant NLBGrant) *fakeReceiver {
	rx.routers[0].ExternalIDs = nlbUnpublishedStamp(nlbScope(wd.candidate()), wd, grant)
	return rx
}

// closedVIP removes the owned VIP route and the VIP's proxy entry from rx.
func closedVIP(rx *fakeReceiver) *fakeReceiver {
	rx.routes = slices.DeleteFunc(rx.routes, func(r nbdb.LogicalRouterStaticRoute) bool { return r.UUID == "vip-route" })
	rx.graph.StaticRoutes = slices.DeleteFunc(slices.Clone(rx.graph.StaticRoutes), func(r nbdb.LogicalRouterStaticRoute) bool {
		return r.UUID == "vip-route"
	})
	rx.routers[1].StaticRoutes = slices.DeleteFunc(slices.Clone(rx.routers[1].StaticRoutes), func(id string) bool { return id == "vip-route" })
	rx.ports[len(rx.ports)-1].Options = proxyOptions(*nlbCandidate(3), "10.81.1.77")
	return rx
}

func withdrawer(rx NLBReceiver) *GuardedNLBWriter {
	return &GuardedNLBWriter{Receiver: rx, Topology: testTopology}
}

func TestGuardedNLBWriter_UnpublishesTheMarkedMapping(t *testing.T) {
	wd := marked(4)
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	seed := func() *fakeReceiver { return seededReceiver(*nlbCandidate(3), testStream) }
	for name, tc := range map[string]struct {
		rx        *fakeReceiver
		route, lb bool
	}{
		"shared proxy value": {livePublished(), true, true},
		"last proxy token": {func() *fakeReceiver {
			rx := livePublished()
			rx.ports[len(rx.ports)-1].Options = proxyOptions(*nlbCandidate(3), "10.81.1.4")
			return rx
		}(), true, true},
		"route-only remainder": {func() *fakeReceiver {
			rx := livePublished()
			rx.ports[len(rx.ports)-1].Options = proxyOptions(*nlbCandidate(3), "10.81.1.77")
			return rx
		}(), true, true},
		"closed realized effect": {closedVIP(livePublished()), false, true},
		"listenerless seed":      {seed(), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			before := tc.rx.routers[0]
			rechecks := 0
			err := withdrawer(tc.rx).UnpublishNLB(t.Context(), wd, grant, func(context.Context) error {
				rechecks++
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, 1, rechecks)
			assert.Empty(t, tc.rx.writes(), "an unpublish is not a load balancer write")
			require.Len(t, tc.rx.unpublished, 1)
			u := tc.rx.unpublished[0]
			assert.Equal(t, before, u.Router, "the router is compared as read")
			want := nlbStamp(nlbScope(wd.candidate()), wd.AllocationToken, 4, grant.Token, testStream)
			want[nlbKeyState] = "unpublished"
			assert.Equal(t, want, u.Stamp)
			assert.Equal(t, "10.81.1.4/32", u.Prefix)
			assert.Equal(t, "tenant-uuid", u.TenantRouter.UUID)
			assert.Equal(t, "mapped-switch", u.MappedSwitch.UUID)
			assert.Equal(t, "mapped-port", u.MappedPort.UUID)
			assert.Equal(t, "mapped-rport", u.MappedRouterPort.UUID)
			if tc.route {
				require.NotNil(t, u.Route)
				assert.Equal(t, "vip-route", u.Route.UUID)
			} else {
				assert.Nil(t, u.Route)
			}
			if tc.lb {
				require.NotNil(t, u.Current)
				assert.Equal(t, "lb-1", u.Current.UUID)
			} else {
				assert.Nil(t, u.Current)
			}
		})
	}
}

// The unpublisher compiles no target, topology or policy, so it reads no
// target switch, port group or target port.
func TestGuardedNLBWriter_UnpublishReadsNoTarget(t *testing.T) {
	rx := livePublished()
	rx.switches = slices.DeleteFunc(rx.switches, func(s ovn.NLBSwitch) bool { return s.UUID == "target-uuid" })
	rx.groups, rx.ports = nil, rx.ports[len(rx.ports)-1:]
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	require.NoError(t, withdrawer(rx).UnpublishNLB(t.Context(), marked(4), grant, noRecheck))
	assert.Len(t, rx.unpublished, 1)
}

func TestGuardedNLBWriter_UnpublishDecisions(t *testing.T) {
	grant := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	edit := func(rx *fakeReceiver, f func(*fakeReceiver)) *fakeReceiver {
		f(rx)
		return rx
	}
	live := func(f func(*fakeReceiver)) *fakeReceiver { return edit(livePublished(), f) }
	seed := func(f func(*fakeReceiver)) *fakeReceiver {
		return edit(seededReceiver(*nlbCandidate(3), testStream), f)
	}
	recreated := testStream
	recreated.Created = recreated.Created.Add(time.Hour)
	for name, tc := range map[string]struct {
		rx    *fakeReceiver
		wd    NLBWithdrawal
		grant NLBGrant
		want  error
	}{
		"no service router":        {live(func(rx *fakeReceiver) { rx.routers[0].Name = "other" }), marked(4), grant, ErrNLBEvidence},
		"two service routers":      {live(func(rx *fakeReceiver) { rx.routers = append(rx.routers, rx.routers[0]) }), marked(4), grant, ErrNLBEvidence},
		"stamp without a key":      {live(func(rx *fakeReceiver) { delete(rx.routers[0].ExternalIDs, nlbKeyStream) }), marked(4), grant, ErrNLBEvidence},
		"another allocation":       {livePublished(), func() NLBWithdrawal { wd := marked(4); wd.AllocationToken += "-reused"; return wd }(), grant, ErrNLBEvidence},
		"another stream":           {livePublished(), marked(4), NLBGrant{Token: grant.Token, Stream: kvsync.StreamStamp{Stream: "KV_other", Created: testStream.Created}}, ErrNLBEvidence},
		"stream recreated by name": {livePublished(), marked(4), NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 2}, Stream: recreated}, ErrNLBEvidence},
		"withdrawn router": {live(func(rx *fakeReceiver) { rx.routers[0].ExternalIDs[nlbKeyState] = nlbStateWithdrawn }),
			marked(4), grant, ErrNLBEvidence},
		"unknown router state": {live(func(rx *fakeReceiver) { rx.routers[0].ExternalIDs[nlbKeyState] = "closing" }), marked(4), grant, ErrNLBEvidence},
		"partial stamp":        {live(func(rx *fakeReceiver) { rx.routers[0].ExternalIDs[nlbKeyGrantHolder] = "" }), marked(4), grant, ErrNLBEvidence},
		"two owned load balancers": {live(func(rx *fakeReceiver) {
			rx.lbs = append(rx.lbs, ovn.NLBLoadBalancer{UUID: "lb-2", ExternalIDs: maps.Clone(rx.lbs[0].ExternalIDs)})
		}),
			marked(4), grant, ErrNLBEvidence},
		"owned load balancer detached": {live(func(rx *fakeReceiver) { rx.routers[0].LoadBalancer = nil }), marked(4), grant, ErrNLBEvidence},
		"foreign load balancer":        {live(func(rx *fakeReceiver) { rx.routers[0].LoadBalancer = []string{"foreign"} }), marked(4), grant, ErrNLBEvidence},
		"owned load balancer without digest": {live(func(rx *fakeReceiver) { delete(rx.lbs[0].ExternalIDs, nlbKeyDigest) }),
			marked(4), grant, ErrNLBEvidence},
		"marked revision realized live": {livePublished(), marked(3), grant, ErrNLBEvidence},
		"older marked revision":         {livePublished(), marked(2), grant, ErrNLBOlder},
		"recorded grant":                {livePublished(), marked(4), NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 30}, Stream: testStream}, ErrNLBOlder},
		"older grant":                   {livePublished(), marked(4), NLBGrant{Token: kvsync.Token{Holder: "node-2", Generation: 20}, Stream: testStream}, ErrNLBOlder},
		"seed holding a load balancer": {seed(func(rx *fakeReceiver) {
			rx.lbs = []ovn.NLBLoadBalancer{{UUID: "lb-1", ExternalIDs: map[string]string{nlbKeyScope: rx.routers[0].Name, nlbKeyDigest: "d"}}}
			rx.routers[0].LoadBalancer = []string{"lb-1"}
		}), marked(4), grant, ErrNLBEvidence},
		"seed with a service port": {seed(func(rx *fakeReceiver) { rx.routers[0].Ports = []string{"service-port"} }), marked(4), grant, ErrNLBEvidence},
		"seed with a return route": {seed(func(rx *fakeReceiver) { rx.routers[0].StaticRoutes = []string{"return-route"} }), marked(4), grant, ErrNLBEvidence},
		"realized load balancer row deleted": {live(func(rx *fakeReceiver) {
			rx.lbs, rx.routers[0].LoadBalancer = nil, nil
			rx.routers[0].Ports = []string{"service-port"}
		}), marked(4), grant, ErrNLBEvidence},
		"seed with a published VIP": {seed(func(rx *fakeReceiver) {
			published(rx, *nlbCandidate(3))
			rx.ports[len(rx.ports)-1].Options = proxyOptions(*nlbCandidate(3), "10.81.1.4")
		}), marked(4), grant, ErrNLBEvidence},
		"proxy-only remainder": {closedVIP(live(func(rx *fakeReceiver) {})).withProxy("10.81.1.77 10.81.1.4"), marked(4), grant, ErrNLBEvidence},
		"foreign route to the VIP": {live(func(rx *fakeReceiver) {
			rx.routes = append(rx.routes, nbdb.LogicalRouterStaticRoute{UUID: "foreign-route", IPPrefix: "10.81.1.4", Nexthop: "10.81.1.9"})
			rx.routers[1].StaticRoutes = append(rx.routers[1].StaticRoutes, "foreign-route")
		}), marked(4), grant, ErrNLBEvidence},
		"route of another allocation": {live(func(rx *fakeReceiver) {
			r := &rx.routes[len(rx.routes)-1]
			r.ExternalIDs = maps.Clone(r.ExternalIDs)
			r.ExternalIDs[nlbKeyAllocation] = "other"
		}), marked(4), grant, ErrNLBEvidence},
		"duplicate owned VIP route": {live(func(rx *fakeReceiver) {
			r := rx.graph.StaticRoutes[len(rx.graph.StaticRoutes)-1]
			r.UUID = "vip-route-2"
			rx.graph.StaticRoutes = append(rx.graph.StaticRoutes, r)
		}), marked(4), grant, ErrNLBEvidence},
		"malformed proxy value": {live(func(rx *fakeReceiver) {}).withProxy("10.81.1.4  10.81.1.77"), marked(4), grant, ErrNLBEvidence},
		"no mapped switch port": {live(func(rx *fakeReceiver) { rx.ports = rx.ports[:len(rx.ports)-1] }), marked(4), grant, ErrNLBEvidence},
		"no tenant router":      {live(func(rx *fakeReceiver) { rx.routers[1].ExternalIDs = nil }), marked(4), grant, ErrNLBEvidence},
		"no marked revision":    {livePublished(), marked(0), grant, ErrNLBEvidence},
		"no VIP":                {livePublished(), func() NLBWithdrawal { wd := marked(4); wd.VIP = ""; return wd }(), grant, ErrNLBEvidence},
		"no allocation":         {livePublished(), func() NLBWithdrawal { wd := marked(4); wd.AllocationToken = ""; return wd }(), grant, ErrNLBEvidence},
	} {
		t.Run(name, func(t *testing.T) {
			err := withdrawer(tc.rx).UnpublishNLB(t.Context(), tc.wd, tc.grant, noRecheck)
			require.ErrorIs(t, err, tc.want)
			assert.Empty(t, tc.rx.unpublished)
			assert.Empty(t, tc.rx.writes())
		})
	}

	t.Run("only the service transit input", func(t *testing.T) {
		rx := livePublished()
		w := withdrawer(rx)
		w.Topology = NLBTopologyInput{TransitService: testTopology.TransitService}
		require.NoError(t, w.UnpublishNLB(t.Context(), marked(4), grant, noRecheck))
		require.Len(t, rx.unpublished, 1)
		assert.NotNil(t, rx.unpublished[0].Route, "the owned VIP route is removed")
	})
	t.Run("invalid service transit input", func(t *testing.T) {
		rx := livePublished()
		w := withdrawer(rx)
		w.Topology.TransitService = netip.MustParsePrefix("169.254.0.3/30")
		require.ErrorIs(t, w.UnpublishNLB(t.Context(), marked(4), grant, noRecheck), ErrNLBEvidence)
		assert.Zero(t, rx.reads, "an invalid input reads nothing")
		assert.Empty(t, rx.unpublished)
	})
	t.Run("another service transit next hop", func(t *testing.T) {
		rx := livePublished()
		w := withdrawer(rx)
		w.Topology.TransitService = netip.MustParsePrefix("169.254.9.2/30")
		require.ErrorIs(t, w.UnpublishNLB(t.Context(), marked(4), grant, noRecheck), ErrNLBEvidence)
		assert.Empty(t, rx.unpublished)
	})
	t.Run("failed recheck submits nothing", func(t *testing.T) {
		rx := livePublished()
		lost := errors.New("lost")
		require.ErrorIs(t, withdrawer(rx).UnpublishNLB(t.Context(), marked(4), grant, func(context.Context) error { return lost }), lost)
		assert.Empty(t, rx.unpublished)
	})
	t.Run("receiver refusal", func(t *testing.T) {
		rx := livePublished()
		rx.unpublishErr = ovn.ErrNLBStaleAuthority
		require.ErrorIs(t, withdrawer(rx).UnpublishNLB(t.Context(), marked(4), grant, noRecheck), ovn.ErrNLBStaleAuthority)
		assert.Len(t, rx.unpublished, 1)
	})
}

// withProxy sets the mapped port's proxy value of rx.
func (f *fakeReceiver) withProxy(proxy string) *fakeReceiver {
	f.ports[len(f.ports)-1].Options = proxyOptions(*nlbCandidate(3), proxy)
	return f
}

// A committed unpublish whose reply was lost is accepted, without a write,
// only at its exact revision and allocation, under the same or a newer
// grant, with the VIP still closed.
func TestGuardedNLBWriter_UnpublishReplay(t *testing.T) {
	recorded := NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream}
	retained := func() *fakeReceiver { return unpublishedAt(closedVIP(livePublished()), marked(4), recorded) }
	seedDerived := func() *fakeReceiver {
		rx := seededReceiver(*nlbCandidate(3), testStream)
		return unpublishedAt(rx, marked(4), recorded)
	}
	at := func(holder string, gen uint64) NLBGrant {
		return NLBGrant{Token: kvsync.Token{Holder: holder, Generation: gen}, Stream: testStream}
	}
	for name, tc := range map[string]struct {
		rx    *fakeReceiver
		wd    NLBWithdrawal
		grant NLBGrant
		want  error
	}{
		"same grant, retained effect":   {retained(), marked(4), recorded, nil},
		"newer grant, retained effect":  {retained(), marked(4), at("node-2", 41), nil},
		"same grant, no load balancer":  {seedDerived(), marked(4), recorded, nil},
		"newer grant, no load balancer": {seedDerived(), marked(4), at("node-2", 41), nil},
		"older grant":                   {retained(), marked(4), at("node-1", 39), ErrNLBOlder},
		"same generation, other holder": {retained(), marked(4), at("node-2", 40), ErrNLBOlder},
		"later marked revision":         {retained(), marked(5), recorded, ErrNLBEvidence},
		"earlier marked revision":       {retained(), marked(3), recorded, ErrNLBEvidence},
		"another allocation":            {retained(), func() NLBWithdrawal { wd := marked(4); wd.AllocationToken += "-reused"; return wd }(), recorded, ErrNLBEvidence},
		"route reopened":                {unpublishedAt(livePublished(), marked(4), recorded), marked(4), recorded, ErrNLBEvidence},
		"responder reopened":            {retained().withProxy("10.81.1.77 10.81.1.4"), marked(4), recorded, ErrNLBEvidence},
		"route-only reopened":           {unpublishedAt(livePublished().withProxy("10.81.1.77"), marked(4), recorded), marked(4), recorded, ErrNLBEvidence},
		"load balancer detached":        {edited(retained(), func(rx *fakeReceiver) { rx.routers[0].LoadBalancer = nil }), marked(4), recorded, ErrNLBEvidence},
		"retained load balancer row deleted, service port kept": {edited(retained(), func(rx *fakeReceiver) {
			rx.lbs, rx.routers[0].LoadBalancer = nil, nil
			rx.routers[0].Ports = []string{"service-port"}
		}), marked(4), recorded, ErrNLBEvidence},
		"retained load balancer row deleted, return route kept": {edited(retained(), func(rx *fakeReceiver) {
			rx.lbs, rx.routers[0].LoadBalancer = nil, nil
			rx.routers[0].StaticRoutes = []string{"return-route"}
		}), marked(4), recorded, ErrNLBEvidence},
		"retained load balancer without a digest": {edited(retained(), func(rx *fakeReceiver) { delete(rx.lbs[0].ExternalIDs, nlbKeyDigest) }), marked(4), recorded, ErrNLBEvidence},
		"stamp without a grant":                   {edited(retained(), func(rx *fakeReceiver) { rx.routers[0].ExternalIDs[nlbKeyGrantHolder] = "" }), marked(4), at("node-2", 41), ErrNLBEvidence},
		"recreated stream, newer grant":           {retained(), marked(4), NLBGrant{Token: at("node-2", 41).Token, Stream: kvsync.StreamStamp{Stream: testStream.Stream, Created: testStream.Created.Add(time.Hour)}}, ErrNLBEvidence},
	} {
		t.Run(name, func(t *testing.T) {
			rechecks := 0
			err := withdrawer(tc.rx).UnpublishNLB(t.Context(), tc.wd, tc.grant, func(context.Context) error {
				rechecks++
				return nil
			})
			if tc.want == nil {
				require.NoError(t, err)
				assert.Equal(t, 1, rechecks, "acceptance follows a recheck")
			} else {
				require.ErrorIs(t, err, tc.want)
				assert.Zero(t, rechecks)
			}
			assert.Empty(t, tc.rx.unpublished, "replay submits nothing")
			assert.Empty(t, tc.rx.writes())
		})
	}

	t.Run("failed recheck refuses acceptance", func(t *testing.T) {
		lost := errors.New("lost")
		err := withdrawer(retained()).UnpublishNLB(t.Context(), marked(4), recorded, func(context.Context) error { return lost })
		require.ErrorIs(t, err, lost)
	})
}

func edited(rx *fakeReceiver, f func(*fakeReceiver)) *fakeReceiver {
	f(rx)
	return rx
}

// A live write after the unpublish refuses the unpublished router, so a stale
// live candidate cannot reopen the VIP.
func TestGuardedNLBWriter_LiveWriteRefusesAnUnpublishedRouter(t *testing.T) {
	c := *nlbCandidate(3)
	rx := unpublishedAt(closedVIP(livePublished()), marked(4), NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 40}, Stream: testStream})
	err := publisher(rx, observed(rx, c)).WriteNLB(t.Context(), c,
		NLBGrant{Token: kvsync.Token{Holder: "node-1", Generation: 50}, Stream: testStream}, noRecheck)
	require.ErrorIs(t, err, ErrNLBEvidence)
	assert.Empty(t, rx.writes())
}

// withdrawalSource answers each read from next, and counts the reads.
type withdrawalSource struct {
	mu    sync.Mutex
	next  func(call int) (*NLBWithdrawal, error)
	calls int
}

var _ NLBWithdrawalSource = (*withdrawalSource)(nil)

func (s *withdrawalSource) NLBWithdrawal(context.Context) (*NLBWithdrawal, error) {
	s.mu.Lock()
	s.calls++
	call, next := s.calls, s.next
	s.mu.Unlock()
	return next(call)
}

func (s *withdrawalSource) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func steadyWithdrawal(wd *NLBWithdrawal, err error) *withdrawalSource {
	return &withdrawalSource{next: func(int) (*NLBWithdrawal, error) { return wd, err }}
}

// recordingUnpublisher keeps what the stage hands it, runs its recheck and
// answers with err when set.
type recordingUnpublisher struct {
	mu      sync.Mutex
	got     []NLBWithdrawal
	grants  []NLBGrant
	results []error
	err     error
	before  func()
}

var _ NLBUnpublisher = (*recordingUnpublisher)(nil)

func (u *recordingUnpublisher) UnpublishNLB(ctx context.Context, wd NLBWithdrawal, grant NLBGrant, recheck func(context.Context) error) error {
	if u.before != nil {
		u.before()
	}
	err := recheck(ctx)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.got, u.grants, u.results = append(u.got, wd), append(u.grants, grant), append(u.results, err)
	if err != nil {
		return err
	}
	return u.err
}

func withdrawalReconciler(t *testing.T, live NLBSource, wds NLBWithdrawalSource, u NLBUnpublisher) *reconciler {
	t.Helper()
	r, _ := newTestReconciler(t)
	r.nlb = &NLBStage{Source: live, Writer: &recordingWriter{}, Withdrawals: wds, Unpublisher: u}
	return r
}

func TestNLBStage_WithdrawalRunsOnlyWithoutALiveCandidate(t *testing.T) {
	_, js := nlbJetStream(t)
	warmSync(t, js)
	wd := marked(4)

	t.Run("marked owner", func(t *testing.T) {
		lease := vpcdLease(js, "node-1")
		var holder string
		var rev uint64
		src := steadyWithdrawal(&wd, nil)
		u := &recordingUnpublisher{before: func() { holder, rev = holderAt(t, kvstore.OpenSyncBucket(js), KeyVPCDReconcile) }}
		_, err := runDriftCycle(t.Context(), withdrawalReconciler(t, steady(nil, nil), src, u), lease, js, "us-east-1a")
		require.NoError(t, err)
		require.Len(t, u.got, 1)
		assert.Equal(t, wd, u.got[0])
		require.NoError(t, u.results[0], "the recheck before the unpublish passed")
		assert.Equal(t, kvsync.Token{Holder: holder, Generation: rev}, u.grants[0].Token)
		stamp, err := lease.StreamStamp(t.Context())
		require.NoError(t, err)
		assert.True(t, stamp.Matches(u.grants[0].Stream), "the grant carries the bound sync stream")
		assert.Equal(t, 2, src.count(), "one preparation sample and one recheck")
	})

	t.Run("live candidate", func(t *testing.T) {
		lease := vpcdLease(js, "node-1")
		src, u := steadyWithdrawal(&wd, nil), &recordingUnpublisher{}
		_, err := runDriftCycle(t.Context(), withdrawalReconciler(t, steady(nlbCandidate(3), nil), src, u), lease, js, "us-east-1a")
		require.NoError(t, err)
		assert.Zero(t, src.count(), "a live candidate leaves the withdrawal unread")
		assert.Empty(t, u.got)
	})

	t.Run("unreadable live candidate", func(t *testing.T) {
		lease := vpcdLease(js, "node-1")
		src, u := steadyWithdrawal(&wd, nil), &recordingUnpublisher{}
		_, err := runDriftCycle(t.Context(), withdrawalReconciler(t, steady(nil, errors.New("unreadable")), src, u), lease, js, "us-east-1a")
		require.ErrorIs(t, err, ErrPassIncomplete)
		assert.Zero(t, src.count())
	})

	t.Run("no marked owner", func(t *testing.T) {
		lease := vpcdLease(js, "node-1")
		src, u := steadyWithdrawal(nil, nil), &recordingUnpublisher{}
		_, err := runDriftCycle(t.Context(), withdrawalReconciler(t, steady(nil, nil), src, u), lease, js, "us-east-1a")
		require.NoError(t, err)
		assert.Equal(t, 1, src.count())
		assert.Empty(t, u.got, "a marked owner with no reservation submits nothing")
	})
}

// A withdrawal source without an unpublisher, or the reverse, would accept a
// delete and leave the VIP open, so New refuses either half alone.
func TestNew_NLBWithdrawalNeedsBothHalves(t *testing.T) {
	t.Parallel()
	wd := marked(4)
	for name, tc := range map[string]struct {
		withdrawals NLBWithdrawalSource
		unpublisher NLBUnpublisher
		ok          bool
	}{
		"neither":          {nil, nil, true},
		"both":             {steadyWithdrawal(&wd, nil), &recordingUnpublisher{}, true},
		"source only":      {steadyWithdrawal(&wd, nil), nil, false},
		"unpublisher only": {nil, &recordingUnpublisher{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, _ := newTestConfig(t)
			stage := &NLBStage{Source: steady(nil, nil), Writer: &recordingWriter{}, Withdrawals: tc.withdrawals, Unpublisher: tc.unpublisher}
			cfg.NLB = stage
			rec, err := New(cfg)
			if !tc.ok {
				require.ErrorContains(t, err, "needs both a withdrawal source and an unpublisher")
				assert.Nil(t, rec)
				return
			}
			require.NoError(t, err)
			assert.Same(t, stage, rec.(*reconciler).nlb)
		})
	}
}

func TestNLBStage_WithdrawalFailuresLeaveThePassIncomplete(t *testing.T) {
	_, js := nlbJetStream(t)
	warmSync(t, js)
	wd := marked(4)
	changed := marked(5)

	for name, tc := range map[string]struct {
		src     *withdrawalSource
		err     error
		calls   int
		results int
		want    error
	}{
		"unreadable withdrawal": {steadyWithdrawal(nil, errors.New("unreadable")), nil, 0, 0, nil},
		"withdrawal changed before the unpublish": {&withdrawalSource{next: func(call int) (*NLBWithdrawal, error) {
			if call == 1 {
				return &wd, nil
			}
			return &changed, nil
		}}, nil, 1, 1, errNLBChanged},
		"withdrawal gone before the unpublish": {&withdrawalSource{next: func(call int) (*NLBWithdrawal, error) {
			if call == 1 {
				return &wd, nil
			}
			return nil, nil
		}}, nil, 1, 1, errNLBChanged},
		"unpublisher refusal": {steadyWithdrawal(&wd, nil), ErrNLBOlder, 1, 1, nil},
	} {
		t.Run(name, func(t *testing.T) {
			lease := vpcdLease(js, "node-1")
			u := &recordingUnpublisher{err: tc.err}
			_, err := runDriftCycle(t.Context(), withdrawalReconciler(t, steady(nil, nil), tc.src, u), lease, js, "us-east-1a")
			require.ErrorIs(t, err, ErrPassIncomplete)
			require.Len(t, u.results, tc.results)
			if tc.want != nil {
				require.ErrorIs(t, u.results[0], tc.want)
			}
		})
	}

	t.Run("earlier acquisition", func(t *testing.T) {
		src, u := steadyWithdrawal(&wd, nil), &recordingUnpublisher{}
		r := withdrawalReconciler(t, steady(nil, nil), src, u)
		lease := NewLeaderLease(kvstore.OpenSyncBucket(js), "test.nlb.withdraw.stale", "node-1")
		old, err := lease.TryLock(t.Context())
		require.NoError(t, err)
		lease.Unlock(t.Context(), old)
		heldAuthority(t, lease)
		err = r.reconcileElected(t.Context(), freshIntent(t), passAuthority{lease: lease, token: old})
		require.ErrorIs(t, err, ErrPassIncomplete)
		assert.Empty(t, u.got, "an unconfirmed acquisition prepares nothing")
	})

	t.Run("grant adopted before the unpublish", func(t *testing.T) {
		lease := vpcdLease(js, "node-1")
		other := vpcdLease(js, "node-1")
		src := &withdrawalSource{next: func(call int) (*NLBWithdrawal, error) {
			if call == 2 {
				tok, err := other.TryLock(t.Context())
				require.NoError(t, err)
				t.Cleanup(func() { other.Unlock(context.Background(), tok) })
			}
			return &wd, nil
		}}
		u := &recordingUnpublisher{}
		_, err := runDriftCycle(t.Context(), withdrawalReconciler(t, steady(nil, nil), src, u), lease, js, "us-east-1a")
		require.ErrorIs(t, err, ErrPassIncomplete)
		require.Len(t, u.results, 1)
		require.ErrorIs(t, u.results[0], kvsync.ErrLost)
	})
}
