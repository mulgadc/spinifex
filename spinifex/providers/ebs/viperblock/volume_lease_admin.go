package viperblock

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// HoldVolumeLease takes the lease on volume for owner, as a provider open does,
// and renews it until release. It fails while another owner holds the lease.
// release returns an error if the hold could not prove the lease to its end.
func HoldVolumeLease(ctx context.Context, nc *nats.Conn, owner, volume string) (release func(context.Context) error, err error) {
	leases, err := newVolumeLeases(ctx, nc, owner)
	if err != nil {
		return nil, err
	}
	return leases.hold(ctx, volume)
}

// hold is HoldVolumeLease on a lease store the caller has bound.
func (l *volumeLeases) hold(ctx context.Context, volume string) (func(context.Context) error, error) {
	lease, err := l.acquire(ctx, volume)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	var result error
	return func(ctx context.Context) error {
		once.Do(func() {
			l.release(ctx, lease)
			// release has stopped the renew loop, so these values are final.
			lease.mu.Lock()
			lost := lease.lost
			lease.mu.Unlock()
			if lost || lease.expiredLocally() {
				result = fmt.Errorf("lease for %s was lost during the hold: %w", volume, ErrLeaseStoreUnavailable)
			}
		})
		return result
	}, nil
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
