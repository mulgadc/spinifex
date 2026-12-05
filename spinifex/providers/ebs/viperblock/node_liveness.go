package viperblock

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// nodeLivenessWindow is how recently a node must have been seen for its dirty
// marker to bar a takeover: the cluster's heartbeat rule, above volumeLeaseTTL.
const nodeLivenessWindow = clusterv1.LivenessWindow

// nodeLiveness reports when a node was last seen alive. found is false for a
// node that has never been seen or whose record has expired; an error means the
// answer is unknown, which a caller deciding on a takeover must not read as dead.
type nodeLiveness interface {
	LastSeen(ctx context.Context, node string) (seen time.Time, found bool, err error)
}

// heartbeatLiveness reads node heartbeats from the cluster-state bucket the
// daemon writes. It opens the bucket on first use and never creates it: the
// daemon owns it, and a viperblockd that starts first must not claim it with the
// wrong settings.
type heartbeatLiveness struct {
	nc *nats.Conn

	mu sync.Mutex
	kv jetstream.KeyValue
}

var _ nodeLiveness = (*heartbeatLiveness)(nil)

func newHeartbeatLiveness(nc *nats.Conn) *heartbeatLiveness {
	return &heartbeatLiveness{nc: nc}
}

func (l *heartbeatLiveness) bucket(ctx context.Context) (jetstream.KeyValue, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.kv != nil {
		return l.kv, nil
	}
	js, err := jetstream.New(l.nc)
	if err != nil {
		return nil, fmt.Errorf("jetstream: %w", err)
	}
	kv, err := js.KeyValue(ctx, clusterv1.ClusterStateBucket)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", clusterv1.ClusterStateBucket, err)
	}
	l.kv = kv
	return kv, nil
}

// lastSeenMargin is how long an unconfirmed beat must still stay live after it
// is read, so a caller that judges it a moment later cannot find it stale.
const lastSeenMargin = 10 * time.Second

// LastSeen returns when node last wrote a heartbeat. No record, or one that
// cannot be dated, is found=false. A beat that is not live, or none, counts
// only once a conditional check write confirms no newer beat was committed.
func (l *heartbeatLiveness) LastSeen(ctx context.Context, node string) (time.Time, bool, error) {
	kv, err := l.bucket(ctx)
	if err != nil {
		return time.Time{}, false, err
	}
	key := clusterv1.HeartbeatKey(node)
	var rev uint64
	var written time.Time
	found := false
	entry, err := kv.Get(ctx, key)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound):
	case err != nil:
		return time.Time{}, false, fmt.Errorf("read heartbeat for %s: %w", node, err)
	default:
		rev = entry.Revision()
		written, found = clusterv1.HeartbeatWritten(entry.Value())
		if found && clusterv1.LiveAt(written.Add(-lastSeenMargin), time.Now()) {
			return written, true, nil
		}
	}
	// A lagging replica or a deposed leader can answer with an old beat; only
	// a quorum leader stores this check, and only if no beat came after rev.
	if err := kvstore.ConfirmUnchanged(ctx, l.nc, clusterv1.ClusterStateBucket, clusterv1.HeartbeatCheckKey(node), key, rev); err != nil {
		return time.Time{}, false, fmt.Errorf("confirm the heartbeat for %s is still stale: %w", node, err)
	}
	return written, found, nil
}
