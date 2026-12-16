package ochre

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedTransport holds the first /metrics scrape after arm until release
// closes, so a test can change the world while a sweep is mid-scrape.
type gatedTransport struct {
	inner   http.RoundTripper
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (f *reaperFixture) gateNextScrape() *gatedTransport {
	g := &gatedTransport{inner: f.transport, entered: make(chan struct{}), release: make(chan struct{})}
	g.armed.Store(true)
	f.svc.deps.HTTPClient = &http.Client{Transport: g}
	return g
}

func (g *gatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/metrics") && g.armed.CompareAndSwap(true, false) {
		close(g.entered)
		select {
		case <-g.release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	return g.inner.RoundTrip(req)
}

// shortLease gives the fixture's reaper a 300 ms lease, so a renewal notices a
// taken key within a test, and returns the sync bucket the lease lives in.
func (f *reaperFixture) shortLease(t *testing.T) jetstream.KeyValue {
	t.Helper()
	js, err := jetstream.New(f.svc.nc)
	require.NoError(t, err)
	store := kvstore.OpenSyncBucket(js)
	f.reaper = NewReaper(f.svc, kvsync.NewLease(store, KeyReaper, "node-a", 300*time.Millisecond), f.reaper.deps)
	syncKV, err := store.KV(t.Context())
	require.NoError(t, err)
	return syncKV
}

// stealLease hands the reaper key to another holder and waits for the
// fixture's reaper to notice.
func (f *reaperFixture) stealLease(t *testing.T, syncKV jetstream.KeyValue) {
	t.Helper()
	_, err := syncKV.Put(t.Context(), KeyReaper, []byte(`{"holder":"node-b","generation":0}`))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !f.reaper.IsLeader() }, 5*time.Second, time.Millisecond)
}

// sweepAcrossALeaseLoss runs one leader's tick whose scrape is held while the
// lease is released and taken by node-b, then lets the scrape answer and waits
// for the tick to finish.
func (f *reaperFixture) sweepAcrossALeaseLoss(t *testing.T) {
	t.Helper()
	tok := lead(t, f.reaper)
	gate := f.gateNextScrape()
	swept := make(chan struct{})
	go func() { defer close(swept); f.reaper.tick(t.Context()) }()
	awaitClosed(t, gate.entered, "the leader's tick to reach its scrape")

	f.reaper.lease.Unlock(t.Context(), tok)
	lead(t, testReaper(t, f.svc, "node-b", ReaperDeps{}))
	require.False(t, f.reaper.IsLeader(), "fixture: node-b leads")
	close(gate.release)
	awaitClosed(t, swept, "the gated tick to finish")
}

func awaitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// ADR-0003:S7 invariant: a sweep that read an idle endpoint as leader and
// lost the lease mid-scrape tears nothing down.
func TestReaper_ADR0003S7_LeaseLostMidSweepKeepsEndpoint(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	rec := f.ready(t)
	f.age(t, 2*time.Hour, 2*time.Hour)

	f.sweepAcrossALeaseLoss(t)

	got, found := f.current(t)
	require.True(t, found, "a sweep that lost the lease must keep the endpoint")
	assert.Equal(t, rec.InstanceID, got.InstanceID)
	assertNothingTornDown(t, f.harness)
}

// replace deletes the endpoint and launches it again, returning the old and
// new records, which a launch numbers with the same generation.
func (f *reaperFixture) replace(t *testing.T) (old, replacement EndpointRecord) {
	t.Helper()
	old, _ = f.current(t)
	_, err := f.svc.Delete(t.Context(), &DeleteEndpointInput{ModelID: testModelID}, "")
	require.NoError(t, err)
	f.ready(t)
	replacement, _ = f.current(t)
	require.NotEqual(t, old.InstanceID, replacement.InstanceID)
	require.Equal(t, old.Generation, replacement.Generation, "the generation alone must not tell the two apart")
	return old, replacement
}

// An observation read before the endpoint was relaunched must not land on the
// replacement, which would restore the old VM's identity over the new one.
func TestReaper_StaleObservationDoesNotOverwriteAReplacement(t *testing.T) {
	t.Parallel()
	f := newReaperFixture(t, ReaperDeps{})
	f.ready(t)
	f.transport.serve(1, 0, 0)
	gate := f.gateNextScrape()

	swept := make(chan struct{})
	go func() { defer close(swept); assert.NoError(t, f.reaper.sweepOnce(t.Context(), nil)) }()
	awaitClosed(t, gate.entered, "the sweep to reach its scrape")
	_, replacement := f.replace(t)
	close(gate.release)
	awaitClosed(t, swept, "the sweep to finish")

	cur, found := f.current(t)
	require.True(t, found)
	assert.Equal(t, replacement.InstanceID, cur.InstanceID)
	assert.Equal(t, replacement.Generation, cur.Generation)
	assert.Zero(t, cur.InFlight, "the stale sweep's observation must not be written")
}
