package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/nats-io/nats.go/jetstream"
)

// clusterHeartbeats satisfies vm.NodeLiveness from the heartbeats every daemon
// writes to the cluster-state bucket.
type clusterHeartbeats struct {
	kv jetstream.KeyValue
	js jetstream.JetStream
	// leaderRead replaces kvstore.LeaderMsgGet when set, so a test can stand in
	// for a deposed leader's answer.
	leaderRead func(context.Context, jetstream.JetStream, string, kvstore.MsgGetRequest) (*jetstream.RawStreamMsg, error)
}

var _ vm.NodeLiveness = clusterHeartbeats{}

// LastSeen returns when node last wrote a heartbeat. No entry is found=false;
// a failed read, or an entry that cannot be dated, is an error, because a beat
// that exists may be a live node's.
//
// A live beat is returned as read; anything else is read from the leader and,
// if still not live, confirmed with a conditional check write before it counts.
func (h clusterHeartbeats) LastSeen(ctx context.Context, node string) (time.Time, bool, error) {
	key := clusterv1.HeartbeatKey(node)
	if entry, err := h.kv.Get(ctx, key); err == nil {
		if written, ok := clusterv1.HeartbeatWritten(entry.Value()); ok && clusterv1.LiveAt(written.Add(-lastSeenMargin), time.Now()) {
			return written, true, nil
		}
	}
	if h.js == nil {
		return time.Time{}, false, fmt.Errorf("read heartbeat for %s: no JetStream client to confirm it with the leader", node)
	}
	bucket := clusterv1.ClusterStateBucket
	read := h.leaderRead
	if read == nil {
		read = kvstore.LeaderMsgGet
	}
	msg, err := read(ctx, h.js, "KV_"+bucket, kvstore.MsgGetRequest{LastFor: "$KV." + bucket + "." + key})
	var rev uint64
	switch {
	case errors.Is(err, jetstream.ErrMsgNotFound):
	case err != nil:
		return time.Time{}, false, fmt.Errorf("read heartbeat for %s from the leader: %w", node, err)
	default:
		rev = msg.Sequence
	}
	found := false
	var written time.Time
	if err == nil {
		if op := msg.Header.Get(kvOperationHeader); op != "DEL" && op != "PURGE" {
			var ok bool
			if written, ok = clusterv1.HeartbeatWritten(msg.Data); !ok {
				return time.Time{}, false, fmt.Errorf("heartbeat for %s cannot be dated", node)
			}
			if clusterv1.LiveAt(written.Add(-lastSeenMargin), time.Now()) {
				return written, true, nil
			}
			found = true
		}
	}
	// A deposed or lagging server can answer with an old beat or none; only a
	// quorum leader stores this check, and only if no beat came after rev.
	if err := kvstore.ConfirmUnchanged(ctx, h.js.Conn(), bucket, clusterv1.HeartbeatCheckKey(node), key, rev); err != nil {
		return time.Time{}, false, fmt.Errorf("confirm the heartbeat for %s is still stale: %w", node, err)
	}
	return written, found, nil
}

// lastSeenMargin is how long an unconfirmed beat must still stay live after it
// is read, so a caller that judges it a moment later on its own clock cannot
// find it stale; any older beat is confirmed with a check write first.
const lastSeenMargin = 10 * time.Second

// kvOperationHeader marks a KV stream message that deletes or purges its key.
const kvOperationHeader = "KV-Operation"

// heartbeatLiveness returns nil, not a typed nil, before the cluster-state
// bucket is open, so a launch sees liveness as unwired rather than panicking.
func (d *Daemon) heartbeatLiveness() vm.NodeLiveness {
	if d.jsManager == nil || d.jsManager.clusterKV == nil {
		return nil
	}
	return clusterHeartbeats{kv: d.jsManager.clusterKV, js: d.jsManager.js}
}

// uefiStoreRecords returns nil, not a typed nil, when the store bucket is not
// open, so a launch sees store records as unwired.
func (d *Daemon) uefiStoreRecords() vm.UEFIStoreRecords {
	if d.jsManager == nil || d.jsManager.UEFIStores() == nil {
		return nil
	}
	return d.jsManager.UEFIStores()
}
