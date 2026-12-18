package viperblock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	ec2v1 "github.com/mulgadc/spinifex/contracts/ec2/v1"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/clustersize"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs/viperblock/dirty"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// volumeLeaseBucket holds one entry per volume that some node has a viperblock
// engine open on. JetStream serialises the create, so the entry is the
// exclusion rather than a record of it.
const volumeLeaseBucket = "VIPERBLOCK_VOLUME_LEASES"

// volumeLeaseStream is the JetStream stream behind the lease bucket.
const volumeLeaseStream = "KV_" + volumeLeaseBucket

// ErrLeaseStoreUnavailable marks a lease claim that failed because JetStream
// could not be reached, as distinct from one that failed on its merits. The
// two are opposite conclusions: unreachable means try again shortly, whereas
// a refused claim means somebody else holds the volume.
//
// It exists because they were previously indistinguishable to the caller. A
// node restarting alongside NATS claims a lease before JetStream is serving,
// gets a deadline, and the mount is reported permanent — so a guest that only
// needed a few more seconds is failed and latched out of recovery instead.
var ErrLeaseStoreUnavailable = errors.New("volume lease store unavailable")

// leaseStoreUnavailable reports whether err means the lease store could not be
// reached at all. Deliberately a closed list of transport failures: anything
// unrecognised stays permanent, because retrying a claim that was genuinely
// refused would keep a volume wedged behind a node that cannot have it.
func leaseStoreUnavailable(err error) bool {
	switch {
	case errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, nats.ErrNoResponders),
		errors.Is(err, nats.ErrTimeout),
		errors.Is(err, nats.ErrConnectionClosed),
		errors.Is(err, nats.ErrConnectionDraining),
		errors.Is(err, nats.ErrNoServers),
		errors.Is(err, jetstream.ErrBucketNotFound):
		return true
	}
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode == jsErrCodeClusterNotAvailable
}

// jsErrCodeClusterNotAvailable is the JetStream API error for a stream with no
// leader, which a later request can reach.
const jsErrCodeClusterNotAvailable jetstream.ErrorCode = 10008

// volumeLeaseTTL is how long a lease outlives the node holding it. A node that
// dies mid-mount leaves its entry behind and nothing else may open the volume
// until the entry ages out.
const volumeLeaseTTL = 125 * time.Second

// volumeLeaseRenewInterval keeps a live holder's entry young. It also bounds
// how stale a confirmation can be when an outage starts, which is subtracted
// from validity to give the outage this lease survives.
const volumeLeaseRenewInterval = 10 * time.Second

// volumeLeaseRenewTimeout bounds one renewal attempt, and is set above
// deviceStallBound so a renewal that begins inside a stall can still be
// answered once the stall clears instead of being certain to fail.
const volumeLeaseRenewTimeout = 12 * time.Second

// volumeLeaseValidity is how long a holder may keep writing after its last
// *confirmed* renewal. Set volumeLeaseAcquireMargin below volumeLeaseTTL: a
// server-side TTL is not a lease unless the holder stops before the re-grant.
const volumeLeaseValidity = 40 * time.Second

// volumeLeaseAcquireMargin is the gap left between validity and the server TTL.
// Validity counts from when a write is sent, so request latency cannot use it
// up; it covers scheduling delay in fencing the export on this side.
const volumeLeaseAcquireMargin = 5 * time.Second

// deviceStallBound is the longest one stalled I/O lasts under JetStream, from
// nvme_core.io_timeout on the hosts we run. Measured as a late completion and
// never a controller reset, so a renewal that waits one out is answered.
const deviceStallBound = 10 * time.Second

// jetstreamOutageBound is the longest window of unwritable JetStream observed
// on those hosts, and the quantity the lease actually has to survive: several
// sequential writes each waiting out deviceStallBound, not one stall.
//
// Both are properties of the hosts rather than settings of ours, so neither is
// applied anywhere — they are asserted against, which is what fails the build
// when the sizing above stops covering what the storage does.
const jetstreamOutageBound = 30 * time.Second

// volumeLeaseRetryFloor is the least time between two renewal attempts. A
// failed renewal is retried at once, so one is in flight when the store
// recovers; the floor keeps a store that refuses at once from a tight loop.
const volumeLeaseRetryFloor = time.Second

// volumeLeaseCheckInterval is how often validity is tested. Shorter than the
// renewal interval so a lapsed holder is fenced on its own schedule rather than
// on the next renewal that happens to come due.
const volumeLeaseCheckInterval = 5 * time.Second

// errVolumeLeaseHeld reports that another claimant owns the volume. It is the
// one lease failure a caller can do something about, so it is distinguishable.
var errVolumeLeaseHeld = errors.New(ec2v1.VolumeHeldElsewhereText)

// errNoVolumeLeaseStore reports that exclusive access could not be established
// at all. Distinguishable from a refusal so a caller can tell "somebody else
// holds this" from "nobody can say who does".
var errNoVolumeLeaseStore = errors.New("no volume lease store")

// volumeLeaseRecord is what a holder publishes about itself. Generation is the
// revision that won the race: monotonic across the bucket, so a later opener
// always carries a higher one than the writer it displaced.
type volumeLeaseRecord struct {
	Owner      string    `json:"owner"`
	Generation uint64    `json:"generation"`
	AcquiredAt time.Time `json:"acquired_at"`
}

// leaseLossKind is why a holder stopped being able to prove it owns a volume.
// The two are not the same event and a fence reports them separately: one says
// the cluster moved the volume, the other says this node lost contact with it.
type leaseLossKind int

const (
	// leaseLostToPeer: a conditional update was rejected, so the entry changed
	// under this node and another may hold it now.
	leaseLostToPeer leaseLossKind = iota

	// leaseLostStalled: renewal went unconfirmed for long enough that the server
	// TTL is about to admit another owner. Nobody has necessarily taken it yet.
	leaseLostStalled
)

// volumeLeases hands out cluster-wide volume leases from a JetStream KV
// bucket, and remembers which ones this node holds.
type volumeLeases struct {
	kv    jetstream.KeyValue
	owner string

	// onLost is called when this node can no longer prove it owns a volume. Nil
	// leaves the loss logged and nothing else, which is what a unit test with no
	// export to tear down wants.
	onLost func(context.Context, string, leaseLossKind)

	// checkEvery overrides volumeLeaseCheckInterval when set. Zero means the
	// production interval; tests shorten it to reach a deadline quickly.
	checkEvery time.Duration

	// renewTimeout overrides volumeLeaseRenewTimeout when set. Zero means the
	// production bound; tests shorten it to reach a renewal with no answer.
	renewTimeout time.Duration

	// now overrides time.Now when set, so a test can stand in for an
	// acknowledgement that arrives long after its write was applied.
	now func() time.Time

	// failover moves the connection to another server when a renewal gets no
	// answer, so a stall of this node's own server does not cost its leases.
	failover *natsmsg.NoAnswerFailover

	// streams reads the bucket's TTL at each acquisition; nil skips it.
	streams jetstream.StreamManager
	// ttl is the bucket's TTL as the server last reported it, in ns. Zero is
	// unknown, and leaves validity at volumeLeaseValidity.
	ttl atomic.Int64

	mu   sync.Mutex
	held map[string]*volumeLease
}

// clock is the time validity is measured on.
func (l *volumeLeases) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

// validity is how long a holder may write after its last confirmed renewal:
// volumeLeaseValidity, and never past the bucket's own TTL less the margin.
func (l *volumeLeases) validity() time.Duration {
	if ttl := time.Duration(l.ttl.Load()); ttl > 0 {
		return min(volumeLeaseValidity, ttl-volumeLeaseAcquireMargin)
	}
	return volumeLeaseValidity
}

// syncTTL records the TTL the server holds for the bucket. With raise, it first
// raises a lower TTL to volumeLeaseTTL, which only startup does: an existing
// bucket keeps the TTL it was created with.
func (l *volumeLeases) syncTTL(ctx context.Context, raise bool) error {
	if l.streams == nil {
		return nil
	}
	stream, err := l.streams.Stream(ctx, volumeLeaseStream)
	if err != nil {
		return fmt.Errorf("read %s: %w", volumeLeaseStream, err)
	}
	cfg := stream.CachedInfo().Config
	if was := cfg.MaxAge; raise && was > 0 && was < volumeLeaseTTL {
		cfg.MaxAge = volumeLeaseTTL
		// The update carries the whole config, so it must not lower the replicas.
		if want, rerr := clustersize.Replicas(); rerr == nil {
			cfg.Replicas = max(cfg.Replicas, want)
		}
		if info, uerr := l.streams.UpdateStream(ctx, cfg); uerr != nil {
			slog.Warn("volume lease: could not raise the bucket's TTL, so validity stays below it",
				"ttl_ms", otelsetup.Millis(was), "want_ms", otelsetup.Millis(volumeLeaseTTL), "err", uerr)
			cfg.MaxAge = was
		} else {
			slog.Info("volume lease: raised the bucket's TTL", "was_ms", otelsetup.Millis(was), "now_ms", otelsetup.Millis(info.CachedInfo().Config.MaxAge))
			cfg.MaxAge = info.CachedInfo().Config.MaxAge
		}
	}
	l.ttl.Store(int64(cfg.MaxAge))
	return nil
}

// renewBound bounds one renewal attempt.
func (l *volumeLeases) renewBound() time.Duration {
	if l.renewTimeout > 0 {
		return l.renewTimeout
	}
	return volumeLeaseRenewTimeout
}

// checkInterval is how often a renew loop tests validity.
func (l *volumeLeases) checkInterval() time.Duration {
	if l.checkEvery > 0 {
		return l.checkEvery
	}
	return volumeLeaseCheckInterval
}

// newVolumeLeases binds the lease bucket, creating it if this is the first node
// up. owner identifies this node in the entries it writes. This bucket decides
// who may write a volume, so a single replica would put every volume in the
// cluster behind one node staying up.
func newVolumeLeases(ctx context.Context, nc *nats.Conn, owner string) (*volumeLeases, error) {
	js, err := jetstream.New(nc)
	if err != nil {
		return nil, fmt.Errorf("jetstream: %w", err)
	}
	kv, err := kvstore.GetOrCreateBucketWithOptions(ctx, js, kvstore.BucketOptions{
		Name:        volumeLeaseBucket,
		Description: "one entry per volume with a viperblock engine open on it",
		TTL:         volumeLeaseTTL,
		History:     1,
	})
	if err != nil {
		return nil, fmt.Errorf("volume lease bucket: %w", err)
	}
	leases := &volumeLeases{
		kv: &leaderReadKV{KeyValue: kv, nc: nc}, owner: owner, held: make(map[string]*volumeLease),
		failover: natsmsg.NewNoAnswerFailover(nc, volumeLeaseRenewTimeout),
		streams:  js,
	}
	if err := leases.syncTTL(ctx, true); err != nil {
		return nil, fmt.Errorf("volume lease bucket: %w", err)
	}
	return leases, nil
}

// newVolumeLeasesWaiting is newVolumeLeases for a daemon that is starting. On a
// cold multi-node start every service races JetStream electing a leader, and a
// refusal that only means "not yet" must not leave this node without storage.
func newVolumeLeasesWaiting(ctx context.Context, nc *nats.Conn, owner string) (*volumeLeases, error) {
	return kvstore.OpenWithRetry(ctx, volumeLeaseBucket, kvstore.DefaultOpenWindow,
		func(ctx context.Context) (*volumeLeases, error) { return newVolumeLeases(ctx, nc, owner) })
}

// volumeLease is one held lease and the goroutine keeping it alive.
type volumeLease struct {
	leases     *volumeLeases
	key        string
	volume     string
	generation uint64

	stop context.CancelFunc
	done chan struct{}

	// writeMu serialises this holder's writes to its entry: each is conditioned
	// on the last revision, so two at once would fail each other.
	writeMu sync.Mutex

	mu sync.Mutex
	// revision is the entry version this holder last wrote, and is what every
	// subsequent write is conditioned on.
	revision uint64
	// lost records that the entry moved out from under this holder, which
	// means somebody else may now be writing the volume.
	lost bool
	// confirmed is when the last acknowledged write was sent. The server starts
	// its TTL when it applies the write, never earlier, so counting validity
	// from the send keeps a slow acknowledgement from stretching it.
	confirmed time.Time
	// refs counts opens on this node sharing the lease. The lease is released
	// when the last one lets go.
	refs int
	// failures counts renewals that have failed in a row, and failingSince is
	// when the run started. They exist to measure the outage: a surrender
	// always reports validity, so only a recovery can report a real length.
	failures     int
	failingSince time.Time
	// condSince is when the first write conditioned on revision was sent, and
	// zero when none was. A newer record of this lease's own was stored by such
	// a write, since a conditional write applies only on its exact revision.
	condSince time.Time
	// lastSend is when the last renewal was sent, after any wait for writeMu,
	// so the retry floor counts from the write and not from the request.
	lastSend time.Time
}

func (lease *volumeLease) currentRevision() uint64 {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	return lease.revision
}

func (lease *volumeLease) lastSent() time.Time {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	return lease.lastSend
}

// acquire claims volumeName for this node, or reports who has it. Repeat
// acquisitions on this node share one lease: cross-node exclusion is what the
// lease is for, and the per-node case is already held by the volume flock.
func (l *volumeLeases) acquire(ctx context.Context, volumeName string) (*volumeLease, error) {
	if !dirty.VolumeKeyPattern.MatchString(volumeName) {
		return nil, fmt.Errorf("volume name %q cannot be a lease key", volumeName)
	}

	l.mu.Lock()
	if lease, ok := l.held[volumeName]; ok {
		lease.mu.Lock()
		// A lost or lapsed lease stays held until its fence releases it, and
		// sharing it then would authorize an open the lease no longer covers.
		usable := !lease.lost && l.clock().Sub(lease.confirmed) < l.validity()
		if usable {
			lease.refs++
		}
		lease.mu.Unlock()
		l.mu.Unlock()
		if !usable {
			return nil, fmt.Errorf("lease for %s is lost or lapsed and still being fenced: %w", volumeName, ErrLeaseStoreUnavailable)
		}
		return lease, nil
	}
	l.mu.Unlock()

	// A failed read keeps the last TTL, which validity is already bounded by.
	if err := l.syncTTL(ctx, false); err != nil {
		slog.Warn("volume lease: could not read the bucket's TTL, keeping the last one", "volume", volumeName, "err", err)
	}
	record := volumeLeaseRecord{Owner: l.owner, AcquiredAt: time.Now().UTC()}
	payload, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("marshal lease: %w", err)
	}

	sent := l.clock()
	revision, err := l.kv.Create(ctx, volumeName, payload)
	switch {
	case errors.Is(err, jetstream.ErrKeyExists):
		if revision, err = l.takeOver(ctx, volumeName, payload); err != nil {
			return nil, err
		}
	case err != nil:
		if leaseStoreUnavailable(err) {
			return nil, fmt.Errorf("claim lease for %s: %w: %w", volumeName, err, ErrLeaseStoreUnavailable)
		}
		return nil, fmt.Errorf("claim lease for %s: %w", volumeName, err)
	}

	lease := &volumeLease{
		leases:     l,
		key:        volumeName,
		volume:     volumeName,
		generation: revision,
		revision:   revision,
		confirmed:  sent,
		done:       make(chan struct{}),
		refs:       1,
	}

	// The generation is the revision the create returned, so it can only be
	// published afterwards. A failure here costs observability, not exclusion.
	record.Generation = revision
	if published, perr := json.Marshal(record); perr == nil {
		publishSent := l.clock()
		if rev, uerr := l.kv.Update(ctx, volumeName, published, revision); uerr == nil {
			lease.revision = rev
			lease.confirmed = publishSent
		} else {
			lease.condSince = publishSent
			slog.Warn("volume lease: could not publish generation", "volume", volumeName, "err", uerr)
		}
	}

	// An acknowledgement that took the whole validity window proves nothing
	// about now: a peer may already hold the entry. It is left to expire,
	// since a reclaimed one can still cover exports from this node's last run.
	if l.clock().Sub(lease.confirmed) >= l.validity() {
		return nil, fmt.Errorf("lease for %s was acknowledged after its validity lapsed: %w", volumeName, ErrLeaseStoreUnavailable)
	}

	l.mu.Lock()
	l.held[volumeName] = lease
	l.mu.Unlock()

	renewCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	lease.stop = cancel
	go lease.renewLoop(renewCtx)

	slog.Info("volume lease acquired", "volume", volumeName, "owner", l.owner, "generation", revision)
	return lease, nil
}

// launchEpoch rewrites this holder's entry and returns the new revision. KV
// revisions only rise across the bucket, so each launch's epoch is above
// every earlier launch's, a shared open on this node and a takeover included.
func (lease *volumeLease) launchEpoch(ctx context.Context) (uint64, error) {
	lease.writeMu.Lock()
	defer lease.writeMu.Unlock()
	payload, err := json.Marshal(volumeLeaseRecord{Owner: lease.leases.owner, Generation: lease.generation, AcquiredAt: time.Now().UTC()})
	if err != nil {
		return 0, fmt.Errorf("marshal lease: %w", err)
	}
	lease.mu.Lock()
	revision, lost := lease.revision, lease.lost
	lease.mu.Unlock()
	if lost {
		return 0, fmt.Errorf("lease for %s is lost: %w", lease.volume, ErrLeaseStoreUnavailable)
	}
	updateCtx, cancel := context.WithTimeout(ctx, volumeLeaseRenewTimeout)
	defer cancel()
	sent := lease.markConditionedSend(revision)
	rev, err := lease.leases.kv.Update(updateCtx, lease.key, payload, revision)
	if err != nil {
		return 0, fmt.Errorf("take a launch epoch for %s: %w", lease.volume, err)
	}
	lease.mu.Lock()
	// As for a renewal: an acknowledgement that arrives after the lease was
	// given up, or after its validity lapsed, authorises no launch.
	if lease.lost {
		lease.mu.Unlock()
		return 0, fmt.Errorf("lease for %s was given up while taking a launch epoch: %w", lease.volume, ErrLeaseStoreUnavailable)
	}
	if lease.leases.clock().Sub(lease.confirmed) >= lease.leases.validity() {
		lease.mu.Unlock()
		lease.surrender(ctx)
		return 0, fmt.Errorf("lease for %s lapsed while taking a launch epoch: %w", lease.volume, ErrLeaseStoreUnavailable)
	}
	lease.revision = rev
	lease.confirmed = sent
	lease.condSince = time.Time{}
	lease.mu.Unlock()
	return rev, nil
}

// takeOver reclaims an entry this node left behind. A daemon restart abandons
// the leases of exports that outlived it, and those exports are still running:
// waiting out the TTL would leave them untracked, and the entry cannot belong
// to a live remote holder because it names this node.
//
// The write is conditioned on the revision just read, so two claimants racing
// to reclaim the same entry cannot both win.
func (l *volumeLeases) takeOver(ctx context.Context, volumeName string, payload []byte) (uint64, error) {
	entry, err := l.kv.Get(ctx, volumeName)
	if err != nil {
		return 0, fmt.Errorf("%w: %s", errVolumeLeaseHeld, l.describeHolder(ctx, volumeName))
	}

	var record volumeLeaseRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil || record.Owner != l.owner {
		return 0, fmt.Errorf("%w: %s", errVolumeLeaseHeld, l.describeHolder(ctx, volumeName))
	}

	revision, err := l.kv.Update(ctx, volumeName, payload, entry.Revision())
	if err != nil {
		return 0, fmt.Errorf("%w: %s", errVolumeLeaseHeld, l.describeHolder(ctx, volumeName))
	}
	slog.Info("volume lease reclaimed from this node's previous run", "volume", volumeName, "owner", l.owner)
	return revision, nil
}

// describeHolder reports who owns volumeName, for the error the loser gets.
// Best effort: the point of the message is triage, not control flow.
func (l *volumeLeases) describeHolder(ctx context.Context, volumeName string) string {
	entry, err := l.kv.Get(ctx, volumeName)
	if err != nil {
		return "holder unknown"
	}
	var record volumeLeaseRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		return "holder unreadable"
	}
	return fmt.Sprintf("held by %s since %s", record.Owner, record.AcquiredAt.Format(time.RFC3339))
}

// release drops one reference, and gives the lease up once the last one goes.
func (l *volumeLeases) release(ctx context.Context, lease *volumeLease) {
	if lease == nil {
		return
	}

	lease.mu.Lock()
	lease.refs--
	remaining := lease.refs
	lease.mu.Unlock()
	if remaining > 0 {
		return
	}

	l.mu.Lock()
	delete(l.held, lease.key)
	l.mu.Unlock()

	lease.stop()
	<-lease.done

	// A lost lease belongs to somebody else now. Deleting the key would evict
	// the live holder and hand the volume to a third opener.
	lease.mu.Lock()
	lost, revision := lease.lost, lease.revision
	lease.mu.Unlock()
	if lost {
		slog.Warn("volume lease released without deleting: entry no longer ours", "volume", lease.volume)
		return
	}

	if err := l.kv.Delete(ctx, lease.key, jetstream.LastRevision(revision)); err != nil {
		slog.Warn("volume lease: delete failed, entry will expire", "volume", lease.volume, "ttl_ms", otelsetup.Millis(volumeLeaseTTL), "err", err)
		return
	}
	slog.Info("volume lease released", "volume", lease.volume, "generation", lease.generation)
}

// renewLoop refreshes the entry so the bucket TTL does not expire a live
// holder, notices when the lease has been taken away, and — the part that makes
// it a lease rather than a hint — gives the volume up when it can no longer
// prove the entry is still ours.
//
// The validity check is separate from the renewal because the two answer
// different questions. Renewal asks "can I still reach JetStream"; validity
// asks "may I still write". A holder partitioned from NATS keeps failing the
// first indefinitely while the server hands the entry to somebody else, and
// only the second stops it.
func (lease *volumeLease) renewLoop(ctx context.Context) {
	ticker := time.NewTicker(lease.leases.checkInterval())
	defer ticker.Stop()

	// The renewal runs on its own goroutine so a JetStream call that blocks for
	// its whole timeout cannot delay the validity check. Waiting for it before
	// closing done leaves release reading a settled revision.
	var renewing sync.WaitGroup
	defer func() {
		renewing.Wait()
		close(lease.done)
	}()

	// Buffered, so a renewal that finishes after the loop has gone still sends
	// its answer and exits rather than leaking on an unread channel. One slot is
	// enough because only one renewal is ever in flight.
	outcome := make(chan bool, 1)
	inFlight := false
	var lastSent time.Time
	var retry <-chan time.Time

	// Starts a renewal when one is due and none is in flight. Applied after a
	// failure too, not only on a tick, so no gap without an attempt is left
	// before the deadline; the floor spaces attempts the store refuses at once.
	renewIfDue := func() {
		now := lease.leases.clock()
		if inFlight || now.Sub(lease.lastConfirmed()) < volumeLeaseRenewInterval {
			return
		}
		if wait := lastSent.Add(volumeLeaseRetryFloor).Sub(now); !lastSent.IsZero() && wait > 0 {
			if retry == nil {
				retry = time.After(wait)
			}
			return
		}
		retry = nil
		inFlight, lastSent = true, now
		renewing.Go(func() {
			outcome <- lease.renew(ctx)
		})
	}

	// Fires at the validity deadline itself, so a lapse is fenced then rather
	// than up to a check interval later, which would eat the margin.
	deadline := time.NewTimer(lease.untilLapse())
	defer deadline.Stop()

	renewIfDue()
	for {
		select {
		case <-ctx.Done():
			return
		case stillOurs := <-outcome:
			inFlight = false
			if sent := lease.lastSent(); sent.After(lastSent) {
				lastSent = sent
			}
			if !stillOurs {
				return
			}
			deadline.Reset(lease.untilLapse())
			renewIfDue()
		case <-retry:
			retry = nil
			renewIfDue()
		case <-deadline.C:
			if lease.expiredLocally() {
				lease.surrender(ctx)
				return
			}
			deadline.Reset(lease.untilLapse())
		case <-ticker.C:
			if lease.expiredLocally() {
				lease.surrender(ctx)
				return
			}
			renewIfDue()
		}
	}
}

// expiredLocally reports that this holder has gone longer than its
// validity without a confirmed renewal, so the server may be about
// to grant the entry to somebody else.
func (lease *volumeLease) expiredLocally() bool {
	return lease.leases.clock().Sub(lease.lastConfirmed()) >= lease.leases.validity()
}

// untilLapse is how long this holder may still write, and never negative.
func (lease *volumeLease) untilLapse() time.Duration {
	return max(lease.lastConfirmed().Add(lease.leases.validity()).Sub(lease.leases.clock()), 0)
}

func (lease *volumeLease) lastConfirmed() time.Time {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	return lease.confirmed
}

// surrender gives the volume up because this holder can no longer prove it owns
// it. Marked lost so the release path cannot delete an entry that may already
// belong to another node.
func (lease *volumeLease) surrender(ctx context.Context) {
	lease.mu.Lock()
	// Already given up by another path, which fenced it; fencing twice would
	// report a second loss that never happened.
	if lease.lost {
		lease.mu.Unlock()
		return
	}
	lease.lost = true
	since := lease.leases.clock().Sub(lease.confirmed)
	attempts := lease.failures
	failingFor := time.Duration(0)
	if attempts > 0 {
		failingFor = time.Since(lease.failingSince)
	}
	lease.mu.Unlock()

	// unconfirmed_for_ms is pinned at validity by construction, so it cannot
	// report how long the store was unwritable. failing_for_ms is the part that
	// was observed, and it is a lower bound: the outage outlived the lease.
	slog.Error("volume lease could not be confirmed before its TTL, surrendering the volume",
		"volume", lease.volume, "generation", lease.generation,
		"unconfirmed_for_ms", otelsetup.Millis(since), "ttl_ms", otelsetup.Millis(volumeLeaseTTL),
		"attempts", attempts, "failing_for_ms", otelsetup.Millis(failingFor))

	if onLost := lease.leases.onLost; onLost != nil {
		go onLost(context.WithoutCancel(ctx), lease.volume, leaseLostStalled)
	}
}

// renew rewrites the entry conditioned on the revision this holder last saw,
// and reports whether the lease is still ours.
//
// Losing it hands off to onLost, which fences the export. That runs on its own
// goroutine because fencing releases the lease, and releasing waits for this
// one to exit.
func (lease *volumeLease) renew(ctx context.Context) bool {
	lease.writeMu.Lock()
	defer lease.writeMu.Unlock()
	record := volumeLeaseRecord{Owner: lease.leases.owner, Generation: lease.generation, AcquiredAt: time.Now().UTC()}
	payload, err := json.Marshal(record)
	if err != nil {
		slog.Error("volume lease: marshal renewal", "volume", lease.volume, "err", err)
		return true
	}

	lease.mu.Lock()
	revision, lost := lease.revision, lease.lost
	lapsed := lease.leases.clock().Sub(lease.confirmed) >= lease.leases.validity()
	lease.mu.Unlock()
	// A write sent after the lease is over would restart the entry's TTL and
	// hold off the next opener for nothing; the holder gives the volume up instead.
	if lost {
		return false
	}
	if lapsed {
		lease.surrender(ctx)
		return false
	}

	// Bounded so a hung JetStream call cannot hold this goroutine past the
	// point where the server has already re-granted the entry.
	updateCtx, cancel := context.WithTimeout(ctx, lease.leases.renewBound())
	defer cancel()

	sent := lease.markConditionedSend(revision)
	renewed, err := lease.leases.kv.Update(updateCtx, lease.key, payload, revision)
	switch {
	case err == nil:
		lease.mu.Lock()
		// Once validity has lapsed the lease is over, even if the fence has not
		// run yet; a late success must not revive it. Decided under the same
		// lock as the update, so nothing sees a lapsed lease become valid.
		if lease.lost {
			lease.mu.Unlock()
			slog.Warn("volume lease: a renewal succeeded after the lease was given up, ignoring it", "volume", lease.volume, "generation", lease.generation)
			return false
		}
		if lease.leases.clock().Sub(lease.confirmed) >= lease.leases.validity() {
			lease.mu.Unlock()
			slog.Warn("volume lease: a renewal succeeded after validity lapsed, giving the volume up", "volume", lease.volume, "generation", lease.generation)
			lease.surrender(ctx)
			return false
		}
		lease.revision = renewed
		lease.confirmed = sent
		attempts, outage := lease.failures, time.Since(lease.failingSince)
		lease.failures, lease.failingSince, lease.condSince = 0, time.Time{}, time.Time{}
		lease.mu.Unlock()
		if attempts > 0 {
			slog.Warn("volume lease: renewals recovered, so the store was unwritable for this long",
				"volume", lease.volume, "attempts", attempts, "outage_ms", otelsetup.Millis(outage))
		}
		return true
	case errors.Is(err, context.Canceled):
		return false
	// Update reports a lost race as ErrKeyRevisionMismatch on every replica
	// count; ErrKeyExists only ever matched it by code on a single replica.
	case errors.Is(err, jetstream.ErrKeyRevisionMismatch):
		return lease.readopt(ctx, err)
	case errors.Is(err, jetstream.ErrKeyNotFound):
		lease.loseToPeer(ctx, err, "the entry is gone, so the volume is nobody's")
		return false
	default:
		// A transient JetStream error is not a lost lease. Keep renewing; the
		// TTL is several intervals wide, so there is room to recover.
		lease.mu.Lock()
		if lease.failures == 0 {
			lease.failingSince = time.Now()
		}
		lease.failures++
		attempts, failingFor := lease.failures, time.Since(lease.failingSince)
		lease.mu.Unlock()
		slog.Warn("volume lease: renewal failed", "volume", lease.volume,
			"consecutive", attempts, "failing_for_ms", otelsetup.Millis(failingFor), "err", err)
		// The next attempt is sent at once, so it goes to the server moved to.
		lease.leases.failover.NoAnswer(err)
		return true
	}
}

// readopt decides what a rejected conditional update actually meant, and is the
// difference between fencing a volume somebody took and fencing one nobody did.
//
// A renewal that times out is treated as transient, correctly, but the server
// may have applied it anyway — leaving it one revision ahead of what this holder
// recorded, so every later attempt is refused for that reason alone. Re-reading
// separates the two: an entry still carrying this lease's owner and generation
// is this node's own write, acknowledged after the client gave up.
//
// A re-read that cannot be answered is evidence of nothing, so the lease is
// kept. Local validity is the bound that does not depend on reading anything,
// and it fences on its own schedule if the entry really has moved.
func (lease *volumeLease) readopt(ctx context.Context, cause error) bool {
	readCtx, cancel := context.WithTimeout(ctx, volumeLeaseRenewTimeout)
	defer cancel()

	entry, err := lease.leases.kv.Get(readCtx, lease.key)
	if err != nil {
		// Only a marker newer than the last acknowledged write shows the entry
		// was removed. A bare "not found" can be a stale server's answer: the
		// record cannot expire while the lease is valid, so the lease is kept.
		if removed, ok := errors.AsType[leaseRemovedError](err); ok && removed.revision > lease.currentRevision() {
			lease.loseToPeer(ctx, cause, "the entry is gone, so the volume is nobody's")
			return false
		}
		slog.Warn("volume lease: a renewal was rejected and the re-read showed no newer record, so the lease is kept until its validity lapses",
			"volume", lease.volume, "generation", lease.generation, "err", err, "cause", cause)
		return true
	}

	var record volumeLeaseRecord
	if err := json.Unmarshal(entry.Value(), &record); err != nil {
		slog.Warn("volume lease: a renewal was rejected and the entry could not be parsed, so the lease is kept until its validity lapses",
			"volume", lease.volume, "generation", lease.generation, "err", err, "cause", cause)
		return true
	}

	// An answer no newer than the last acknowledged write is a stale server's,
	// whatever it names, so it proves nothing about who holds the entry now.
	if entry.Revision() <= lease.currentRevision() {
		slog.Warn("volume lease: a renewal was rejected and the re-read returned no newer revision, so the lease is kept until its validity lapses",
			"volume", lease.volume, "generation", lease.generation, "revision", entry.Revision())
		return true
	}
	if record.Owner != lease.leases.owner || record.Generation != lease.generation {
		lease.loseToPeer(ctx, cause, fmt.Sprintf("the entry now names owner %q generation %d", record.Owner, record.Generation))
		return false
	}

	// This lease's own entry, at a revision it never saw acknowledged.
	lease.mu.Lock()
	if lease.lost {
		lease.mu.Unlock()
		return false
	}
	// A lapsed lease is never revived, even before the watchdog has seen it.
	if lease.leases.clock().Sub(lease.confirmed) >= lease.leases.validity() {
		lease.mu.Unlock()
		slog.Warn("volume lease: re-read this node's own entry after validity lapsed, giving the volume up",
			"volume", lease.volume, "generation", lease.generation)
		lease.surrender(ctx)
		return false
	}
	// Newer than the last acknowledged write, so one of this lease's own
	// unacknowledged writes stored it, and the TTL restarted no earlier than
	// that write was sent. That is all an acknowledgement proves too.
	// A stale read can return an older revision; adopting it would let a later
	// read of an acknowledged revision pass for a newer one.
	if entry.Revision() <= lease.revision {
		lease.mu.Unlock()
		slog.Warn("volume lease: a renewal was rejected and the re-read returned no newer revision, so the lease is kept until its validity lapses",
			"volume", lease.volume, "generation", lease.generation, "revision", entry.Revision())
		return true
	}
	// Only a write conditioned on the current revision can have stored it, so
	// the TTL restarted no earlier than the first such write was sent.
	if since := lease.condSince; !since.IsZero() {
		lease.revision = entry.Revision()
		if since.After(lease.confirmed) {
			lease.confirmed = since
		}
		attempts, outage := lease.failures, time.Since(lease.failingSince)
		lease.failures, lease.failingSince, lease.condSince = 0, time.Time{}, time.Time{}
		lease.mu.Unlock()
		slog.Warn("volume lease: a write this node never saw acknowledged was stored, so the lease is confirmed from its send",
			"volume", lease.volume, "generation", lease.generation, "revision", entry.Revision())
		if attempts > 0 {
			slog.Warn("volume lease: renewals recovered, so the store was unwritable for this long",
				"volume", lease.volume, "attempts", attempts, "outage_ms", otelsetup.Millis(outage))
		}
		return true
	}
	lease.revision = entry.Revision()
	lease.condSince = time.Time{}
	lease.mu.Unlock()
	slog.Warn("volume lease: adopted a revision this node wrote but never saw acknowledged",
		"volume", lease.volume, "generation", lease.generation, "revision", entry.Revision())
	return true
}

// markConditionedSend returns the send time of a write conditioned on
// revision, and records it as condSince when it is the first such write.
func (lease *volumeLease) markConditionedSend(revision uint64) time.Time {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	sent := lease.leases.clock()
	lease.lastSend = sent
	if lease.condSince.IsZero() && lease.revision == revision {
		lease.condSince = sent
	}
	return sent
}

// loseToPeer marks the lease gone and fences the export. why is for the operator: the
// two ways to lose a lease need different responses and the log line is where
// that starts.
func (lease *volumeLease) loseToPeer(ctx context.Context, cause error, why string) {
	lease.mu.Lock()
	if lease.lost {
		lease.mu.Unlock()
		return
	}
	lease.lost = true
	lease.mu.Unlock()

	slog.Error("volume lease lost: another opener may hold this volume",
		"volume", lease.volume, "generation", lease.generation, "reason", why, "err", cause)

	if onLost := lease.leases.onLost; onLost != nil {
		// WithoutCancel: release cancels this context, and the fence has KV
		// reads and a teardown to finish after that.
		go onLost(context.WithoutCancel(ctx), lease.volume, leaseLostToPeer)
	}
}

// leaseOwner names this node in the lease entries it writes. A daemon with no
// NodeName is single-node by construction, but its entries still have to be
// attributable, so it says so rather than writing an empty owner.
func (cfg *Config) leaseOwner() string {
	if cfg.NodeName != "" {
		return cfg.NodeName
	}
	return "unnamed-node"
}

// acquireVolumeLease claims volumeName before an engine is opened on it. A
// daemon with no lease store cannot establish that it is the only opener, so
// it refuses rather than opening blind.
func (cfg *Config) acquireVolumeLease(ctx context.Context, volumeName string) (*volumeLease, error) {
	if cfg.leases == nil {
		return nil, fmt.Errorf("%w: cannot establish exclusive access to %s", errNoVolumeLeaseStore, volumeName)
	}
	lease, err := cfg.leases.acquire(ctx, volumeName)
	if err != nil {
		return nil, err
	}

	// Mark before a single write lands, not when a seal fails. A node killed
	// mid-write never reaches its seal, so marking there leaves no trace of the
	// case the marker exists for. A takeover writes its own richer reason.
	took, err := cfg.reportVolumeTakeover(ctx, volumeName, lease.generation)
	if err == nil && !took {
		err = cfg.markVolumeDirty(ctx, volumeName, lease.generation,
			"volume open, writes not yet confirmed to the backend")
	}
	if errors.Is(err, errVolumeLeaseHeld) {
		// A refused takeover is the lease's verdict, not a failure to record.
		cfg.leases.release(ctx, lease)
		return nil, err
	}
	if err != nil {
		// Opening anyway would leave writes nothing records, so a later takeover
		// could not tell this node ever held them. Give the lease back instead.
		cfg.leases.release(ctx, lease)
		return nil, fmt.Errorf("record unconfirmed writes for %s: %w", volumeName, err)
	}
	return lease, nil
}

// acquireDetachedOpLease is acquireVolumeLease for a snapshot, expand or copy
// of a detached volume. These write no guest blocks, so they check the marker
// but never write it: a marker they wrote would block every attach elsewhere.
func (cfg *Config) acquireDetachedOpLease(ctx context.Context, volumeName string) (*volumeLease, error) {
	if cfg.leases == nil {
		return nil, fmt.Errorf("%w: cannot establish exclusive access to %s", errNoVolumeLeaseStore, volumeName)
	}
	lease, err := cfg.leases.acquire(ctx, volumeName)
	if err != nil {
		return nil, err
	}
	if err := cfg.checkVolumeMarker(ctx, volumeName); err != nil {
		cfg.leases.release(ctx, lease)
		return nil, err
	}
	return lease, nil
}

// checkVolumeMarker refuses a volume whose marker names another live node, as a
// takeover does, and leaves every marker as it is. A marker it cannot read
// refuses too: the checkpoint may be behind another node's unsealed writes.
func (cfg *Config) checkVolumeMarker(ctx context.Context, volumeName string) error {
	if cfg.dirty == nil {
		return nil
	}
	record, ok, err := cfg.dirty.lookup(ctx, volumeName)
	if err != nil {
		return fmt.Errorf("read dirty mark on %s: %w", volumeName, err)
	}
	if !ok || record.Owner == "" || record.Owner == cfg.dirty.owner {
		return nil
	}
	if err := cfg.refuseWhileOwnerLive(ctx, volumeName, record); err != nil {
		return err
	}
	slog.WarnContext(ctx, "reading a detached volume whose writes were last held by another node, leaving its marker for the next mount",
		"volume", volumeName, "previous_owner", record.Owner,
		"unsealed_since", record.Since.Format(time.RFC3339), "previous_reason", record.Reason)
	return nil
}

// releaseVolumeLease gives up a lease taken by acquireVolumeLease.
func (cfg *Config) releaseVolumeLease(ctx context.Context, lease *volumeLease) {
	if cfg.leases == nil || lease == nil {
		return
	}
	cfg.leases.release(ctx, lease)
}

// creationEpoch claims a volume that does not exist yet and takes an epoch
// for its creation. The caller releases the lease once VBState is written.
func (cfg *Config) creationEpoch(ctx context.Context, volumeName string) (*volumeLease, uint64, error) {
	if cfg.leases == nil {
		return nil, 0, fmt.Errorf("%w: cannot take a creation epoch for %s", errNoVolumeLeaseStore, volumeName)
	}
	lease, err := cfg.leases.acquire(ctx, volumeName)
	if err != nil {
		return nil, 0, err
	}
	epoch, err := lease.launchEpoch(ctx)
	if err != nil {
		cfg.leases.release(ctx, lease)
		return nil, 0, err
	}
	return lease, epoch, nil
}
