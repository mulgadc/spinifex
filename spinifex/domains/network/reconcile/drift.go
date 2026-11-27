package reconcile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	ec2eip "github.com/mulgadc/spinifex/spinifex/domains/ec2/eip"
	ec2igw "github.com/mulgadc/spinifex/spinifex/domains/ec2/igw"
	ec2natgw "github.com/mulgadc/spinifex/spinifex/domains/ec2/natgw"
	ec2projection "github.com/mulgadc/spinifex/spinifex/domains/ec2/projection"
	ec2routetable "github.com/mulgadc/spinifex/spinifex/domains/ec2/routetable"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	loop "github.com/mulgadc/spinifex/spinifex/foundation/lifecycle/reconciler"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvsync"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// DriftInterval is the resync backstop between drift passes when nothing
// changes. Var (not const) so integration tests can shrink it.
var DriftInterval = 5 * time.Minute

// driftBackoffBase is the requeue gap after the first incomplete pass, and the
// floor on how often a change may drive a pass. Var so tests can shrink it.
var driftBackoffBase = 5 * time.Second

// driftDebounce is how long the loop waits for a burst of intent writes to
// settle before a pass. Var so tests can shrink it.
var driftDebounce = loop.DefaultDebounce

// driftBackoffFactor grows the requeue gap per consecutive incomplete pass, up
// to DriftInterval. Without a requeue the repair latency for any transient apply
// failure is a full DriftInterval, so a 57-second DHCP stall costs five minutes
// of a VPC having no external gateway.
const driftBackoffFactor = 3

// intentBuckets names every KV bucket LoadIntentFromKV reads. No writer is
// periodic; a pass writes only on a one-way transition (an IGW attachment, a
// peering or Transit Gateway activation, preparation or cleanup), so each
// costs one extra pass, not a cycle.
var intentBuckets = []string{
	ec2vpc.KVBucketVPCs,
	ec2vpc.KVBucketSubnets,
	ec2vpc.KVBucketSecurityGroups,
	ec2vpc.KVBucketENIs,
	ec2igw.KVBucketIGW,
	ec2eip.KVBucketEIPs,
	ec2routetable.KVBucketRouteTables,
	ec2natgw.KVBucketNatGateways,
	ec2projection.PeeringBucket,
	ec2projection.TransitGatewayBucket,
	ec2projection.TransitGatewayAttachmentBucket,
}

// intentSource watches the intent buckets. Enumerated rather than fixed so a
// bucket that does not exist yet is left alone: the EC2 handlers own these and
// set their history depth, and an opening watch would create one at the wrong
// depth. A bucket that appears later is picked up on the next resync.
func intentSource(js jetstream.JetStream) loop.Source {
	return loop.Dynamic(func(ctx context.Context) ([]*kvstore.Bucket, error) {
		buckets := make([]*kvstore.Bucket, 0, len(intentBuckets))
		for _, name := range intentBuckets {
			kv, err := js.KeyValue(ctx, name)
			switch {
			case errors.Is(err, jetstream.ErrBucketNotFound):
				// Nothing of this kind has ever been created here.
				slog.DebugContext(ctx, "reconcile/drift: intent bucket absent, not watched",
					"bucket", name)
				continue
			case err != nil:
				// Reported rather than skipped: a blip is not evidence the bucket
				// went away, and a partial list would have the caller tear down
				// the watchers it left out.
				return nil, fmt.Errorf("resolve intent bucket %s: %w", name, err)
			}
			// js is passed so a watcher whose stream was lost can reconnect;
			// RecreateIfMissing stays false so that reconnect never creates.
			buckets = append(buckets, kvstore.NewOpenBucket(js, kv, kvstore.Config{Name: name}))
		}
		return buckets, nil
	}, ">")
}

// DriftLoop reconciles on every intent change, every receive on trigger and
// every DriftInterval, gated on AcquireLeader on lease so only one vpcd scans at
// a time. An incomplete pass asks to be revisited on a short backoff instead.
// Returns when ctx is cancelled.
//
// startup is the outcome of the bootstrap ReconcileApplyOnly pass, or nil when
// this node did not run one. It seeds the first deadline rather than triggering
// a pass: that bootstrap pass is the startup scan, and running a second one here
// would duplicate it and pull a scan forward on every clean boot.
func DriftLoop(ctx context.Context, rec Reconciler, nc *nats.Conn, lease *kvsync.Lease, localAZ string, startup error, trigger <-chan struct{}) {
	driftLoop(ctx, rec, nc, lease, localAZ, startup, trigger, defaultDriftTiming())
}

// driftTiming is the loop's schedule, passed in so a test can compress it
// without changing the package defaults under other tests.
type driftTiming struct {
	interval, base, debounce time.Duration
}

func defaultDriftTiming() driftTiming {
	return driftTiming{interval: DriftInterval, base: driftBackoffBase, debounce: driftDebounce}
}

func driftLoop(ctx context.Context, rec Reconciler, nc *nats.Conn, lease *kvsync.Lease, localAZ string, startup error, trigger <-chan struct{}, tm driftTiming) {
	js, err := jetstream.New(nc)
	if err != nil {
		slog.Error("reconcile/drift: JetStream context unavailable, drift loop disabled", "err", err)
		return
	}

	loop.Run(ctx, loop.Config{
		Name:      "vpcd/drift",
		Sources:   []loop.Source{intentSource(js)},
		Reconcile: driftPass(rec, lease, js, localAZ, startup, tm),
		Trigger:   trigger,
		Resync:    tm.interval,
		Debounce:  tm.debounce,
	})
}

// driftPass returns the reconcile pass, closing over the backoff ladder and the
// last pass time. Run never calls it concurrently with itself, which is why
// neither needs a lock.
func driftPass(rec Reconciler, lease *kvsync.Lease, js jetstream.JetStream, localAZ string, startup error, tm driftTiming) func(context.Context) (time.Duration, error) {
	var backoff time.Duration
	var lastPass time.Time
	seeded := false

	return func(ctx context.Context) (time.Duration, error) {
		if !seeded {
			seeded = true
			backoff = tm.nextBackoff(0, startup)
			return backoff, nil
		}
		// A change-driven pass is a repair check, not the apply path: the event
		// subscriber has already applied the change, so coalescing a burst behind
		// the floor the ladder starts at costs a scan nothing it would have
		// found. Without it a launch storm scans continuously.
		if wait := time.Until(lastPass.Add(tm.base)); wait > 0 {
			return wait, nil
		}
		previous := backoff
		retry, err := runDriftCycle(ctx, rec, lease, js, localAZ)
		backoff = tm.nextBackoff(backoff, err)
		// Stamped after the scan, not before: the floor is a gap between passes,
		// and a pass slower than the floor would otherwise leave none at all.
		lastPass = time.Now()
		if backoff != previous {
			slog.Info("reconcile/drift: requeue interval changed", "backoff_ms", otelsetup.Millis(backoff))
		}
		// The outcome is logged by the cycle, and an unconverged pass is a change
		// of schedule rather than a failure of the loop.
		return loop.Earliest(backoff, retry), nil
	}
}

// nextBackoff returns the requeue backoff after a pass: zero once a pass
// converges, otherwise the previous backoff tripled from tm.base and held at
// tm.interval. Zero means no deadline, so a converged loop waits for the resync.
func (tm driftTiming) nextBackoff(current time.Duration, err error) time.Duration {
	if !errors.Is(err, ErrPassIncomplete) {
		return 0
	}
	next := tm.base
	if current > 0 {
		next = current * driftBackoffFactor
	}
	return min(next, tm.interval)
}

// runDriftCycle is one pass body, split out so tests can drive it directly.
// Returns the reconcile outcome so the caller can size the next wait; a cycle
// this node did not win the election for returns nil and the election's revisit.
func runDriftCycle(ctx context.Context, rec Reconciler, lease *kvsync.Lease, js jetstream.JetStream, localAZ string) (time.Duration, error) {
	// Only the load balancer stage reads the sync stream samples, so a pass
	// without it takes none.
	elect, isElected := rec.(electedReconciler)
	stage := isElected && elect.selectsNLB()
	var before kvsync.StreamStamp
	var beforeErr error
	if stage {
		before, beforeErr = lease.StreamStamp(ctx)
	}
	tok, release, retry, elected := electPass(ctx, lease)
	if !elected {
		return retry, nil
	}
	defer release()
	auth := passAuthority{lease: lease, token: tok}
	if stage {
		auth.stream, auth.unbound = bindStream(ctx, lease, before, beforeErr)
	}

	intent, err := LoadIntentFromKV(ctx, js, localAZ)
	if err != nil {
		slog.Warn("reconcile/drift: load intent failed", "err", err)
		return 0, err
	}
	if isElected {
		err = elect.reconcileElected(ctx, intent, auth)
	} else {
		err = rec.Reconcile(ctx, intent)
	}
	if err != nil {
		slog.Warn("reconcile/drift: reconcile failed", "err", err)
		return 0, err
	}
	return 0, nil
}
