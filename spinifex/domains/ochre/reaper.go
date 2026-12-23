package ochre

import (
	"context"
	"errors"
	"fmt"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"log/slog"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
)

// KeyReaper is the reaper's leader lease in the sync bucket.
const KeyReaper = "ochre.reaper"

// Sweep and lease timing. A leader that dies is replaced within about one TTL.
const (
	reaperLeaseTTL        = 60 * time.Second
	defaultReaperInterval = 30 * time.Second
	maxScrapeFailures     = 5               // Consecutive failed observations after which an unreachable endpoint is logged for owner action.
	defaultScrapeTimeout  = 5 * time.Second // Per-scrape budget.
)

// ReaperDeps are the reaper's overridable knobs. Every zero value takes the
// constant above; they exist so a test does not wait out production cadence.
type ReaperDeps struct {
	Interval      time.Duration
	ScrapeTimeout time.Duration
}

// Reaper is the leader-elected observation loop. One node holds the lease and
// records each READY endpoint's load and liveness; it never tears one down.
// Every node keeps serving the API, so a leaderless gap only delays a sample.
type Reaper struct {
	svc   *Service
	deps  ReaperDeps
	lease *kvsync.Lease
}

// NewReaperLease returns the reaper's leader lease for holder.
func NewReaperLease(store kvsync.KVStore, holder string) *kvsync.Lease {
	return kvsync.NewLease(store, KeyReaper, holder, reaperLeaseTTL)
}

// NewReaper builds the reaper for svc, which leads while it holds lease.
func NewReaper(svc *Service, lease *kvsync.Lease, deps ReaperDeps) *Reaper {
	return &Reaper{svc: svc, deps: deps, lease: lease}
}

func (r *Reaper) interval() time.Duration {
	if r.deps.Interval > 0 {
		return r.deps.Interval
	}
	return defaultReaperInterval
}

func (r *Reaper) scrapeTimeout() time.Duration {
	if r.deps.ScrapeTimeout > 0 {
		return r.deps.ScrapeTimeout
	}
	return defaultScrapeTimeout
}

// Run drives the leadership and sweep loop until ctx is cancelled. Intended as
// a daemon-boot goroutine; panics are the caller's recover concern.
func (r *Reaper) Run(ctx context.Context) {
	sweepTicker := time.NewTicker(r.interval())
	defer sweepTicker.Stop()

	leaseDone := make(chan struct{})
	go func() {
		defer close(leaseDone)
		kvsync.RunElection(ctx, r.lease, nil, nil)
	}()

	for {
		select {
		case <-ctx.Done():
			<-leaseDone
			return
		case <-sweepTicker.C:
			r.tick(ctx)
		}
	}
}

// tick sweeps once if this node leads. Lost is read before Held, so a lease
// gained in between yields the previous, closed channel and the sweep acts on
// nothing; a lease lost after the check closes the channel the sweep holds.
func (r *Reaper) tick(ctx context.Context) {
	lost := r.lease.Lost()
	if !r.IsLeader() {
		return
	}
	if err := r.sweepOnce(ctx, lost); err != nil {
		slog.ErrorContext(ctx, "bedrock reaper: sweep failed", "key", r.lease.Key(), "err", err)
	}
}

// leading reports whether the acquisition whose Lost channel is lost still
// holds. A nil lost never closes.
func leading(lost <-chan struct{}) bool {
	select {
	case <-lost:
		return false
	default:
		return true
	}
}

// IsLeader reports whether this node currently holds the reaper lease.
func (r *Reaper) IsLeader() bool {
	return r.lease.Held()
}

// sweepOnce observes every READY endpoint once, while the acquisition lost
// belongs to holds. One endpoint's failure does not stop the pass: the others
// still need observing.
func (r *Reaper) sweepOnce(ctx context.Context, lost <-chan struct{}) error {
	recs, err := r.svc.store.list(ctx, awsidentifiers.GlobalAccountID)
	if err != nil {
		return err
	}
	var failures []error
	for _, rec := range recs {
		// STARTING and DRAINING belong to the launch goroutine and to Delete
		// respectively; both are mid-transition and neither is ours to judge.
		if rec.State != StateReady {
			continue
		}
		if !leading(lost) {
			slog.InfoContext(ctx, "bedrock reaper: lease lost; ending the sweep", "key", r.lease.Key())
			break
		}
		if err := r.sweepEndpoint(ctx, rec); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", rec.ModelID, err))
		}
	}
	return errors.Join(failures...)
}

// reaperLoadMetrics returns the load series the reaper scrapes from rec's
// generative member, or nil for a service-only bundle, which is
// liveness-probed. A record with no members (one predating the Members field)
// counts as vLLM.
func reaperLoadMetrics(rec EndpointRecord) *loadMetricNames {
	if len(rec.Members) == 0 {
		return engineVLLM.describe().loadMetrics
	}
	for _, m := range rec.Members {
		if names := m.servingEngine().describe().loadMetrics; names != nil {
			return names
		}
	}
	return nil
}

// sweepEndpoint records one endpoint's observation from a single probe.
func (r *Reaper) sweepEndpoint(ctx context.Context, rec EndpointRecord) error {
	scrapeCtx, cancel := context.WithTimeout(ctx, r.scrapeTimeout())
	defer cancel()

	// A bundle with no generative member exposes no load metrics, so it is
	// only liveness-probed.
	names := reaperLoadMetrics(rec)
	if names == nil {
		return r.sweepLiveness(scrapeCtx, rec)
	}

	sample, err := scrapeMetrics(scrapeCtx, r.svc.httpClient(), rec.BaseURL, *names)
	if err != nil {
		return r.recordScrapeFailure(ctx, rec, err)
	}

	now := time.Now().UTC()
	updated := rec
	updated.ScrapeFailures = 0
	updated.InFlight = sample.inFlight()
	updated.SuccessTotal = sample.successTotal
	if !sample.idle(rec.SuccessTotal) {
		updated.LastActiveAt = now
	}
	return r.persistObservation(ctx, rec, updated)
}

// sweepLiveness probes a service-only bundle's /health and records the result.
// A healthy probe refreshes the warm clock.
func (r *Reaper) sweepLiveness(ctx context.Context, rec EndpointRecord) error {
	if !probeOnce(ctx, r.svc.httpClient(), rec.BaseURL+"/health") {
		return r.recordScrapeFailure(ctx, rec, fmt.Errorf("liveness probe of %s/health failed", rec.BaseURL))
	}
	updated := rec
	updated.ScrapeFailures = 0
	updated.LastActiveAt = time.Now().UTC()
	return r.persistObservation(ctx, rec, updated)
}

// recordScrapeFailure counts an unknown sample and keeps the endpoint. A VM
// that has run is never torn down for being unreachable, and a failure is
// never treated as idleness: a wedged VM must not be mistaken for a quiet one.
func (r *Reaper) recordScrapeFailure(ctx context.Context, rec EndpointRecord, cause error) error {
	updated := rec
	updated.ScrapeFailures = rec.ScrapeFailures + 1

	if updated.ScrapeFailures == maxScrapeFailures {
		slog.ErrorContext(ctx, "bedrock reaper: endpoint unreachable; keeping its VM for owner action",
			"model", rec.ModelID, "instanceId", rec.InstanceID, "pinned", rec.Pinned,
			"consecutiveFailures", updated.ScrapeFailures, "err", cause)
	} else {
		slog.WarnContext(ctx, "bedrock reaper: endpoint observation failed",
			"model", rec.ModelID, "instanceId", rec.InstanceID, "pinned", rec.Pinned,
			"consecutiveFailures", updated.ScrapeFailures, "err", cause)
	}
	return r.persistObservation(ctx, rec, updated)
}

// persistObservation CAS-writes the sweep's findings, and only when they
// changed: a steady-state idle endpoint would otherwise cost a KV write per
// tick per endpoint forever.
func (r *Reaper) persistObservation(ctx context.Context, prev, next EndpointRecord) error {
	if prev.LastActiveAt.Equal(next.LastActiveAt) && prev.InFlight == next.InFlight &&
		prev.SuccessTotal == next.SuccessTotal && prev.ScrapeFailures == next.ScrapeFailures {
		return nil
	}
	key := resolveKey(awsidentifiers.GlobalAccountID, next.ModelID)
	current, rev, found, err := r.svc.store.getRevision(ctx, key)
	if err != nil {
		return err
	}
	if !found || current.Generation != prev.Generation || current.State != StateReady || !sameIncarnation(current, prev) {
		// The record moved since this pass read it — a delete, or a relaunch that
		// reused the key. The next sweep re-reads rather than clobbering it.
		return nil
	}
	next.Generation = current.Generation + 1
	if _, err := r.svc.store.CompareAndSet(ctx, key, &next, rev); err != nil {
		if errors.Is(err, kvstore.ErrConflict) {
			return nil
		}
		return err
	}
	return nil
}
