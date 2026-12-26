package ochre

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vllmTransport answers both halves of what a serving VM exposes: the
// readiness probe on /v1/models and the reaper's scrape on /metrics. One
// transport serves both because the Service uses one HTTP client for both.
type vllmTransport struct {
	mu         sync.Mutex
	body       string
	fail       bool
	failHealth bool
	scrapes    int
}

func (v *vllmTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if strings.HasSuffix(req.URL.Path, "/metrics") {
		v.scrapes++
		if v.fail {
			return nil, errors.New("connection refused")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(v.body)),
			Header:     make(http.Header),
		}, nil
	}
	if v.failHealth && strings.HasSuffix(req.URL.Path, "/health") {
		return nil, errors.New("connection refused")
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}, nil
}

// serve makes the next scrapes report these queue depths and completed count.
func (v *vllmTransport) serve(running, waiting int, successTotal float64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.fail = false
	v.body = fmt.Sprintf("vllm:num_requests_running %d\nvllm:num_requests_waiting %d\nvllm:request_success_total %v\n",
		running, waiting, successTotal)
}

func (v *vllmTransport) breakScrapes() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.fail = true
}

func (v *vllmTransport) setHealthFailing(failing bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.failHealth = failing
}

func (v *vllmTransport) scrapeCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.scrapes
}

// reaperFixture is a Service with a reaper bound to it and a scriptable
// serving VM behind both.
type reaperFixture struct {
	svc       *Service
	reaper    *Reaper
	harness   *launchHarness
	transport *vllmTransport
	store     *endpointStore
}

func newReaperFixture(t *testing.T, deps ReaperDeps) *reaperFixture {
	t.Helper()
	h := newLaunchHarness()
	transport := &vllmTransport{}
	transport.serve(0, 0, 0)

	_, nc, _ := testutil.StartTestJetStream(t)
	svc := NewService(nc, ServiceDeps{
		Config:         &config.Config{Region: "us-east-1", AZ: "us-east-1a"},
		Launch:         h.deps(),
		GPU:            sufficientGPU(),
		NodeID:         testNodeID,
		StartupTimeout: 2 * time.Second,
		HTTPClient:     &http.Client{Transport: transport},
		PollInterval:   5 * time.Millisecond,
		Replicas:       1,
	})
	return &reaperFixture{
		svc:       svc,
		reaper:    testReaper(t, svc, "node-a", deps),
		harness:   h,
		transport: transport,
		store:     svc.store,
	}
}

// testReaper is holder's reaper on a sync bucket of its own, as a separate
// daemon's would be.
func testReaper(t *testing.T, svc *Service, holder string, deps ReaperDeps) *Reaper {
	t.Helper()
	js, err := jetstream.New(svc.nc)
	require.NoError(t, err)
	return NewReaper(svc, NewReaperLease(kvstore.OpenSyncBucket(js), holder), deps)
}

// lead takes r's lease, and unlocks it when the test ends.
func lead(t *testing.T, r *Reaper) kvsync.Token {
	t.Helper()
	tok, err := r.lease.TryLock(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { r.lease.Unlock(context.Background(), tok) })
	return tok
}

// ready launches testModelID and waits for its record to reach READY.
func (f *reaperFixture) ready(t *testing.T) EndpointRecord {
	t.Helper()
	_, err := f.svc.Ensure(t.Context(), &EnsureEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	f.svc.WaitLaunches()

	desc, err := f.svc.Describe(t.Context(), &DescribeEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	require.Equal(t, StateReady, desc.Endpoint.State)
	return desc.Endpoint
}

// age rewrites the record's timestamps into the past, standing in for an
// endpoint that has been up and quiet for a while.
func (f *reaperFixture) age(t *testing.T, readyAgo, activeAgo time.Duration) EndpointRecord {
	t.Helper()
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	rec, rev, found, err := f.store.getRevision(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)

	now := time.Now().UTC()
	rec.ReadyAt = now.Add(-readyAgo)
	if activeAgo > 0 {
		rec.LastActiveAt = now.Add(-activeAgo)
	}
	_, casErr := f.store.CompareAndSet(t.Context(), key, &rec, rev)
	require.NoError(t, casErr)
	return rec
}

func (f *reaperFixture) current(t *testing.T) (EndpointRecord, bool) {
	t.Helper()
	rec, _, found, err := f.store.getRevision(t.Context(), resolveKey(awsidentifiers.GlobalAccountID, testModelID))
	require.NoError(t, err)
	return rec, found
}

// A freshly READY endpoint that has not yet served its first request is kept.
func TestReaper_FreshQuietEndpointIsKept(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	f.ready(t)
	f.age(t, time.Second, 24*time.Hour)

	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))

	got, found := f.current(t)
	require.True(t, found, "a freshly READY endpoint must survive its first sweep")
	assert.Equal(t, StateReady, got.State)
	assertNothingTornDown(t, f.harness)
}

func TestReaper_NeverReapsPinnedEndpoint(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	f.ready(t)
	f.age(t, time.Hour, time.Hour)

	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	rec, rev, _, err := f.store.getRevision(t.Context(), key)
	require.NoError(t, err)
	rec.Pinned = true
	_, casErr := f.store.CompareAndSet(t.Context(), key, &rec, rev)
	require.NoError(t, casErr)

	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))

	got, found := f.current(t)
	require.True(t, found)
	assert.True(t, got.Pinned)
	assertNothingTornDown(t, f.harness)
}

// A busy endpoint's LastActiveAt is refreshed rather than left to age out.
func TestReaper_BusyEndpointStampsLastActive(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	f.ready(t)
	f.age(t, time.Hour, time.Hour)
	f.transport.serve(2, 1, 5)

	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))

	got, found := f.current(t)
	require.True(t, found, "an endpoint serving traffic must never be reaped")
	assert.WithinDuration(t, time.Now(), got.LastActiveAt, time.Minute)
	assert.Equal(t, 3, got.InFlight)
	assert.InDelta(t, 5.0, got.SuccessTotal, 0)
}

// Both queues empty but the counter advanced means a request landed and
// completed between sweeps, which is activity, not idleness.
func TestReaper_AdvancedCounterCountsAsActivity(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	f.ready(t)
	f.age(t, time.Hour, time.Hour)
	f.transport.serve(0, 0, 12)

	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))

	got, found := f.current(t)
	require.True(t, found)
	assert.WithinDuration(t, time.Now(), got.LastActiveAt, time.Minute)

	// Once that activity has aged out, the same unchanged counter reads as
	// idle: the clock is not refreshed and the endpoint is kept.
	aged := f.age(t, time.Hour, time.Hour)
	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))
	got, found = f.current(t)
	require.True(t, found)
	assert.True(t, got.LastActiveAt.Equal(aged.LastActiveAt), "an idle sample does not refresh the clock")
	assertNothingTornDown(t, f.harness)
}

// repeatedFailedSweeps is past the count at which the reaper once escalated.
const repeatedFailedSweeps = maxScrapeFailures + 2

// TestReaper_ADR0003S7_RepeatedFailedScrapesRetainGenerativeEndpoint: a VM
// that has run is kept through any number of failed scrapes while the reaper
// leads. The count is persisted and nothing is terminated or replaced.
func TestReaper_ADR0003S7_RepeatedFailedScrapesRetainGenerativeEndpoint(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	rec := f.ready(t)
	lead(t, f.reaper)
	f.transport.breakScrapes()

	for i := 1; i <= repeatedFailedSweeps; i++ {
		f.reaper.tick(t.Context())
		f.svc.WaitLaunches()
		got, found := f.current(t)
		require.True(t, found, "sweep %d removed the endpoint", i)
		assert.Equal(t, StateReady, got.State)
		assert.Equal(t, rec.InstanceID, got.InstanceID)
		assert.Equal(t, i, got.ScrapeFailures, "sweep %d must persist the failure count", i)
	}
	assertNothingTornDown(t, f.harness)
	assert.EqualValues(t, 1, f.harness.launcher.launchCount.Load(), "no replacement launch")

	f.transport.serve(0, 0, 0)
	f.reaper.tick(t.Context())
	got, found := f.current(t)
	require.True(t, found)
	assert.Zero(t, got.ScrapeFailures, "a healthy sample clears the count")
	assert.Equal(t, rec.InstanceID, got.InstanceID)
	assert.Empty(t, f.harness.launcher.terminations())
}

// TestReaper_ADR0003S7_RepeatedFailedHealthProbesRetainServiceOnlyEndpoint is
// the same invariant for a service-only group, which is health-probed.
func TestReaper_ADR0003S7_RepeatedFailedHealthProbesRetainServiceOnlyEndpoint(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	const embedModelID = "embed-only-bundle"
	key := resolveKey(awsidentifiers.GlobalAccountID, embedModelID)
	rec := EndpointRecord{
		AccountID:  awsidentifiers.GlobalAccountID,
		ModelID:    embedModelID,
		State:      StateReady,
		InstanceID: "i-embed",
		ENIID:      "eni-embed",
		BaseURL:    "http://10.0.0.1:8001",
		PrivateIP:  "10.0.0.1",
		Members:    map[string]MemberEndpoint{embedModelID: {Port: 8001, Family: FamilyTEI, WeightsVolumeID: "vol-embed"}},
		ReadyAt:    time.Now().Add(-time.Hour),
		Generation: 1,
	}
	_, err := f.store.Create(t.Context(), key, &rec)
	require.NoError(t, err)
	lead(t, f.reaper)
	f.transport.setHealthFailing(true)

	for i := 1; i <= repeatedFailedSweeps; i++ {
		f.reaper.tick(t.Context())
		f.svc.WaitLaunches()
		got, found, err := f.store.get(t.Context(), key)
		require.NoError(t, err)
		require.True(t, found, "sweep %d removed the endpoint", i)
		assert.Equal(t, StateReady, got.State)
		assert.Equal(t, "i-embed", got.InstanceID)
		assert.Equal(t, i, got.ScrapeFailures, "sweep %d must persist the failure count", i)
	}
	assertNothingTornDown(t, f.harness)
	assert.Zero(t, f.harness.launcher.launchCount.Load(), "no replacement launch")

	f.transport.setHealthFailing(false)
	f.reaper.tick(t.Context())
	got, found, err := f.store.get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	assert.Zero(t, got.ScrapeFailures, "a healthy probe clears the count")
	assert.Empty(t, f.harness.launcher.terminations())
}

// A pinned endpoint is operator/commitment-managed: a persistent scrape
// failure must never make the reaper tear it down, exactly as it never
// idle-reclaims one.
func TestReaper_PinnedEndpointNotReapedOnScrapeFailure(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	f.ready(t)

	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	rec, rev, found, err := f.store.getRevision(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	rec.Pinned = true
	_, casErr := f.store.CompareAndSet(t.Context(), key, &rec, rev)
	require.NoError(t, casErr)

	f.transport.breakScrapes()
	for range maxScrapeFailures + 2 {
		require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))
	}

	got, found := f.current(t)
	require.True(t, found, "a pinned endpoint is never reaped on scrape failure")
	assert.Empty(t, f.harness.launcher.terminated)
	assert.Positive(t, got.ScrapeFailures, "the failure is still counted and logged")
}

// A service-only bundle (no generative vLLM member) exposes no vLLM load
// metrics, so it is liveness-probed on /health rather than scraped.
func TestReaper_ServiceOnlyBundleLivenessProbedNotReaped(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})

	const embedModelID = "embed-only-bundle"
	key := resolveKey(awsidentifiers.GlobalAccountID, embedModelID)
	rec := EndpointRecord{
		AccountID:    awsidentifiers.GlobalAccountID,
		ModelID:      embedModelID,
		State:        StateReady,
		BaseURL:      "http://10.0.0.1:8001",
		PrivateIP:    "10.0.0.1",
		Members:      map[string]MemberEndpoint{embedModelID: {Port: 8001, Family: FamilyTEI}},
		ReadyAt:      time.Now().Add(-time.Hour),
		LastActiveAt: time.Now().Add(-time.Hour),
		Generation:   1,
	}
	_, err := f.store.Create(t.Context(), key, &rec)
	require.NoError(t, err)

	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))

	rec, rev, found, err := f.store.getRevision(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found, "a warm service bundle is kept")
	assertNothingTornDown(t, f.harness)
	assert.Zero(t, f.transport.scrapeCount(), "a service-only bundle is never scraped for vLLM metrics")
	assert.Zero(t, rec.ScrapeFailures, "a healthy /health probe leaves no failures")
	_ = rev
}

func TestReaper_SuccessfulScrapeResetsFailureCount(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	f.ready(t)

	f.transport.breakScrapes()
	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))
	got, _ := f.current(t)
	require.Equal(t, 1, got.ScrapeFailures)

	f.transport.serve(1, 0, 0)
	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))
	got, _ = f.current(t)
	assert.Zero(t, got.ScrapeFailures)
}

// A steady-state idle endpoint is the common case and must cost a scrape per
// tick and nothing else; a KV write per endpoint per tick forever is the
// failure mode being guarded against.
func TestReaper_UnchangedObservationWritesNothing(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	f.ready(t)

	before, _ := f.current(t)
	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))
	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))
	after, found := f.current(t)

	require.True(t, found)
	assert.Equal(t, before.Generation, after.Generation, "an unchanged observation must not bump the record")
	assert.Equal(t, 2, f.transport.scrapeCount(), "the endpoint is still scraped every tick")
}

// STARTING belongs to the launch goroutine and DRAINING to Delete; the reaper
// scrapes neither, so a launch in progress cannot be torn down under it.
func TestReaper_SkipsNonReadyRecords(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	key := resolveKey(awsidentifiers.GlobalAccountID, testModelID)
	rec := EndpointRecord{
		AccountID: awsidentifiers.GlobalAccountID, ModelID: testModelID, State: StateStarting, Generation: 1,
	}
	_, err := f.store.Create(t.Context(), key, &rec)
	require.NoError(t, err)

	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))

	_, found := f.current(t)
	assert.True(t, found)
	assert.Zero(t, f.transport.scrapeCount())
}

func TestReaper_LeaseAdmitsOneLeader(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	other := testReaper(t, f.svc, "node-b", ReaperDeps{})

	lead(t, f.reaper)
	_, err := other.lease.TryLock(t.Context())
	require.ErrorAs(t, err, new(*kvsync.HeldError),
		"two nodes must never sweep the same endpoints at once")

	assert.True(t, f.reaper.IsLeader())
	assert.False(t, other.IsLeader())
}

// Releasing on shutdown is what makes a rolling restart cost seconds rather
// than a full lease TTL of no observation.
func TestReaper_ReleaseFreesTheLeaseImmediately(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	other := testReaper(t, f.svc, "node-b", ReaperDeps{})

	tok := lead(t, f.reaper)
	require.True(t, f.reaper.IsLeader())

	f.reaper.lease.Unlock(t.Context(), tok)
	lead(t, other)
	assert.True(t, other.IsLeader())
}

// A node that lost the election does no work at all.
func TestReaper_NonLeaderSweepsNothing(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	f.ready(t)
	f.age(t, time.Hour, time.Hour)

	holder := testReaper(t, f.svc, "node-b", ReaperDeps{})
	lead(t, holder)
	_, err := f.reaper.lease.TryLock(t.Context())
	require.ErrorAs(t, err, new(*kvsync.HeldError), "the election must find the lease held")
	f.reaper.tick(t.Context())

	_, found := f.current(t)
	assert.True(t, found, "a non-leader must not act")
	assert.Zero(t, f.transport.scrapeCount())
}

// LastActive falls back to ReadyAt for an endpoint never sampled busy.
func TestEndpointRecord_LastActive(t *testing.T) {
	t.Parallel()
	ready := time.Now().UTC().Add(-time.Hour)
	active := ready.Add(30 * time.Minute)

	assert.Equal(t, active, EndpointRecord{ReadyAt: ready, LastActiveAt: active}.LastActive())
	assert.Equal(t, ready, EndpointRecord{ReadyAt: ready}.LastActive(),
		"an endpoint quiet since launch is idle since launch, not since the zero time")
}

// Shutdown must delete the lease key before Run returns. The daemon waits on Run
// via its shutdown group, so a key left behind parks the next election for the
// full TTL rather than freeing it immediately.
func TestReaper_RunReleasesLeaseOnShutdown(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{Interval: time.Hour})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.reaper.Run(ctx) }()
	require.Eventually(t, f.reaper.IsLeader, 2*time.Second, 20*time.Millisecond)

	cancel()
	<-done

	other := testReaper(t, f.svc, "node-b", ReaperDeps{})
	tok, err := other.lease.TryLock(t.Context())
	require.NoError(t, err, "Run returned with the lease key still present")
	other.lease.Unlock(t.Context(), tok)
}

// A reaper whose lease is taken over stops observing at once; re-elected, it
// observes again and still keeps the endpoint.
func TestReaper_LosingTheLeaseStopsObservationUntilReElection(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{Interval: 5 * time.Millisecond})
	syncKV := f.shortLease(t)
	f.ready(t)
	lead(t, f.reaper)
	f.stealLease(t, syncKV)

	f.age(t, 2*time.Hour, 2*time.Hour)
	f.transport.serve(1, 0, 0)
	f.reaper.tick(t.Context())
	got, found := f.current(t)
	require.True(t, found)
	assert.Zero(t, got.InFlight, "a reaper that lost the lease must not record an observation")
	assert.Zero(t, f.transport.scrapeCount(), "a reaper that lost the lease must not even scrape")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.reaper.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	require.NoError(t, syncKV.Delete(t.Context(), KeyReaper))
	require.Eventually(t, func() bool { got, found := f.current(t); return found && got.InFlight == 1 },
		5*time.Second, 5*time.Millisecond, "re-elected, the reaper records the observation")
	cancel()
	<-done
	got, found = f.current(t)
	require.True(t, found)
	assert.Equal(t, StateReady, got.State)
	assertNothingTornDown(t, f.harness)
}

// The leading idle sweep, with quiet metrics and no owner decision, keeps the
// aged READY bundle and every child.
// Verifies: ADR-0003:S7.
func TestS7_IdleSweepWithoutDecisionKeepsServingBundle(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	rec := f.ready(t)
	require.NotEmpty(t, rec.InstanceID, "fixture: a VM")
	require.NotEmpty(t, rec.ENIID, "fixture: an ENI")
	require.NotEmpty(t, rec.Members, "fixture: member weights volumes")
	f.age(t, 2*time.Hour, 2*time.Hour)
	lead(t, f.reaper)
	launches := f.harness.launcher.launchCount.Load()

	require.NoError(t, f.reaper.sweepOnce(t.Context(), nil))

	got, found := f.current(t)
	if assert.True(t, found, "ADR-0003:S7: an idle sweep keeps the endpoint record") {
		assert.Equal(t, StateReady, got.State, "ADR-0003:S7: the endpoint stays READY")
		assert.Equal(t, rec.InstanceID, got.InstanceID, "ADR-0003:S7: the serving VM is kept")
		assert.Equal(t, rec.ENIID, got.ENIID, "ADR-0003:S7: the serving ENI is kept")
		assert.Equal(t, rec.Members, got.Members, "ADR-0003:S7: each member keeps its own weights volume")
	}
	assertNothingTornDown(t, f.harness)
	assert.Equal(t, launches, f.harness.launcher.launchCount.Load(), "no replacement launch")
}

func TestReaperLoadMetrics_ByServingEngine(t *testing.T) {
	t.Parallel()
	vllm := engineVLLM.describe().loadMetrics
	tests := []struct {
		name   string
		record string
		want   *loadMetricNames
	}{
		{"record predating members", `{}`, vllm},
		{"vLLM record predating engine", `{"members":{"m":{"port":8000,"family":"meta"}}}`, vllm},
		{"TEI record predating engine", `{"members":{"m":{"port":8001,"family":"tei"}}}`, nil},
		{"vLLM engine", `{"members":{"m":{"port":8000,"family":"meta","engine":"vllm"}}}`, vllm},
		{"TEI engine", `{"members":{"m":{"port":8001,"family":"tei","engine":"tei"}}}`, nil},
		{"engine wins over family", `{"members":{"m":{"port":8000,"family":"meta","engine":"other"}}}`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var rec EndpointRecord
			require.NoError(t, json.Unmarshal([]byte(tt.record), &rec))
			assert.Equal(t, tt.want, reaperLoadMetrics(rec))
		})
	}
}
