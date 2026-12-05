package viperblock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// leaseMsgGetSubject is the API subject that reads a lease stream message.
// The stream leader answers it from the API queue, never inline.
const leaseMsgGetSubject = "$JS.API.STREAM.MSG.GET.KV_" + volumeLeaseBucket

// leaderReadKV reads lease entries through the stream leader. A direct get is
// answered by the client's local replica on the client's own connection, so a
// stalled local store would hold every request on that connection, renewals too.
type leaderReadKV struct {
	jetstream.KeyValue

	nc *nats.Conn
}

var _ jetstream.KeyValue = (*leaderReadKV)(nil)

// leaderEntry is one lease record read through the stream leader.
type leaderEntry struct {
	key      string
	value    []byte
	revision uint64
	created  time.Time
}

var _ jetstream.KeyValueEntry = (*leaderEntry)(nil)

func (e *leaderEntry) Bucket() string                  { return volumeLeaseBucket }
func (e *leaderEntry) Key() string                     { return e.key }
func (e *leaderEntry) Value() []byte                   { return e.value }
func (e *leaderEntry) Revision() uint64                { return e.revision }
func (e *leaderEntry) Created() time.Time              { return e.created }
func (e *leaderEntry) Delta() uint64                   { return 0 }
func (e *leaderEntry) Operation() jetstream.KeyValueOp { return jetstream.KeyValuePut }

// Get is the last record of key. A delete or purge marker is reported as
// jetstream.ErrKeyNotFound, as KeyValue.Get does.
func (k *leaderReadKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	entry, removed, err := k.last(ctx, key)
	if err != nil {
		return nil, err
	}
	if removed {
		return nil, jetstream.ErrKeyNotFound
	}
	return entry, nil
}

// Create writes key only if it has no live record, as KeyValue.Create does,
// but reads a delete or purge marker through the leader, not a direct get.
func (k *leaderReadKV) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	if len(opts) > 0 {
		return 0, fmt.Errorf("create lease %s: options are not supported", key)
	}
	rev, err := k.Update(ctx, key, value, 0)
	if !errors.Is(err, jetstream.ErrKeyRevisionMismatch) {
		return rev, err
	}
	entry, removed, lerr := k.last(ctx, key)
	if lerr == nil && removed {
		rev, err = k.Update(ctx, key, value, entry.revision)
		if !errors.Is(err, jetstream.ErrKeyRevisionMismatch) {
			return rev, err
		}
	}
	return 0, fmt.Errorf("%w: %w", err, jetstream.ErrKeyExists)
}

// last is key's last record, and whether it is a delete or purge marker.
func (k *leaderReadKV) last(ctx context.Context, key string) (*leaderEntry, bool, error) {
	req, err := json.Marshal(map[string]string{"last_by_subj": "$KV." + volumeLeaseBucket + "." + key})
	if err != nil {
		return nil, false, err
	}
	reply, err := k.nc.RequestWithContext(ctx, leaseMsgGetSubject, req)
	if err != nil {
		return nil, false, err
	}
	var resp struct {
		Error   *jetstream.APIError `json:"error"`
		Message *struct {
			Seq  uint64    `json:"seq"`
			Hdrs []byte    `json:"hdrs"`
			Data []byte    `json:"data"`
			Time time.Time `json:"time"`
		} `json:"message"`
	}
	if err := json.Unmarshal(reply.Data, &resp); err != nil {
		return nil, false, fmt.Errorf("read lease %s: %w", key, err)
	}
	switch {
	case resp.Error != nil && resp.Error.ErrorCode == jetstream.JSErrCodeMessageNotFound:
		return nil, false, jetstream.ErrKeyNotFound
	case resp.Error != nil:
		return nil, false, resp.Error
	case resp.Message == nil:
		return nil, false, fmt.Errorf("read lease %s: no message in the reply", key)
	}
	entry := &leaderEntry{key: key, value: resp.Message.Data, revision: resp.Message.Seq, created: resp.Message.Time}
	if len(resp.Message.Hdrs) > 0 {
		hdr, err := nats.DecodeHeadersMsg(resp.Message.Hdrs)
		if err != nil {
			return nil, false, fmt.Errorf("read lease %s: headers: %w", key, err)
		}
		if op := hdr.Get("KV-Operation"); op == "DEL" || op == "PURGE" {
			return entry, true, nil
		}
	}
	return entry, false, nil
}
