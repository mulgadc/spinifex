package viperblock

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// writeDeadlineMargin is how long before the server TTL a hold's writes stop.
const writeDeadlineMargin = 10 * time.Second

// VolumeHold is a lease that HoldVolumeLease took and renews until Release.
type VolumeHold struct {
	leases *volumeLeases
	lease  *volumeLease
	volume string
	ctx    context.Context
	cancel context.CancelCauseFunc
	once   sync.Once
	err    error
}

// HoldVolumeLease takes the lease on volume for owner, as a provider open does,
// and renews it until Release. It fails while another owner holds the lease.
func HoldVolumeLease(ctx context.Context, nc *nats.Conn, owner, volume string) (*VolumeHold, error) {
	leases, err := newVolumeLeases(ctx, nc, owner)
	if err != nil {
		return nil, err
	}
	return leases.hold(ctx, volume)
}

// hold is HoldVolumeLease on a lease store that the hold alone uses: it sets
// the store's onLost to cancel the hold context.
func (l *volumeLeases) hold(ctx context.Context, volume string) (*VolumeHold, error) {
	hctx, cancel := context.WithCancelCause(ctx)
	h := &VolumeHold{leases: l, volume: volume, ctx: hctx, cancel: cancel}
	l.onLost = func(context.Context, string, leaseLossKind) { cancel(h.lostErr()) }
	lease, err := l.acquire(ctx, volume)
	if err != nil {
		cancel(err)
		return nil, err
	}
	h.lease = lease
	return h, nil
}

func (h *VolumeHold) lostErr() error {
	return fmt.Errorf("lease for %s was lost during the hold: %w", h.volume, ErrLeaseStoreUnavailable)
}

// Context is cancelled when the hold is lost or released.
func (h *VolumeHold) Context() context.Context { return h.ctx }

// WriteContext is Context with a deadline of the last confirmed renewal plus
// the bucket TTL less writeDeadlineMargin, so a write ends before the lease can.
func (h *VolumeHold) WriteContext() (context.Context, context.CancelFunc) {
	ttl := time.Duration(h.leases.ttl.Load())
	if ttl <= 0 {
		ttl = volumeLeaseTTL
	}
	deadline := h.lease.lastConfirmed().Add(ttl - writeDeadlineMargin)
	return context.WithTimeout(h.ctx, deadline.Sub(h.leases.clock()))
}

// Release gives the lease up. It returns an error if the hold could not prove
// the lease to its end. A second call returns the first result.
func (h *VolumeHold) Release(ctx context.Context) error {
	h.once.Do(func() {
		h.leases.release(ctx, h.lease)
		// release has stopped the renew loop, so these values are final.
		h.lease.mu.Lock()
		lost := h.lease.lost
		h.lease.mu.Unlock()
		if lost || h.lease.expiredLocally() {
			h.err = h.lostErr()
		}
		h.cancel(context.Canceled)
	})
	return h.err
}

// AdvanceLeaseRevisions makes the next write to the lease bucket get revision
// next or higher. It purges the stream to next only when the bucket holds no
// key, because the purge also removes every live lease.
func AdvanceLeaseRevisions(ctx context.Context, js jetstream.JetStream, next uint64) error {
	kv, err := js.KeyValue(ctx, volumeLeaseBucket)
	if err != nil {
		return fmt.Errorf("open %s: %w", volumeLeaseBucket, err)
	}
	stream, err := js.Stream(ctx, volumeLeaseStream)
	if err != nil {
		return fmt.Errorf("open %s: %w", volumeLeaseStream, err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return fmt.Errorf("read %s: %w", volumeLeaseStream, err)
	}
	if next == 0 || info.State.LastSeq >= next-1 {
		return nil
	}

	// A lease taken between this check and the purge is lost; the caller
	// runs on a cluster with no volume open.
	keys, err := kv.Keys(ctx)
	switch {
	case err == nil:
		return fmt.Errorf("%s holds %d lease entries, so its revisions cannot advance to %d", volumeLeaseBucket, len(keys), next)
	case !errors.Is(err, jetstream.ErrNoKeysFound):
		return fmt.Errorf("list %s: %w", volumeLeaseBucket, err)
	}
	if err := stream.Purge(ctx, jetstream.WithPurgeSequence(next)); err != nil {
		return fmt.Errorf("purge %s to sequence %d: %w", volumeLeaseStream, next, err)
	}
	return nil
}
