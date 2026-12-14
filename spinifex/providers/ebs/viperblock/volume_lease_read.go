package viperblock

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// leaseMsgGetSubject is the API subject that reads a lease stream message.
// The stream leader answers it from the API queue, never inline.
const leaseMsgGetSubject = "$JS.API.STREAM.MSG.GET.KV_" + volumeLeaseBucket

// leaderReadKV reads and writes lease entries through the stream leader, never
// with a direct get, which the local replica answers inline on the connection,
// and keeps the best of several answers when a deposed leader answers too.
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

// pubAck is one server's answer to a publish to the lease stream.
type pubAck struct {
	Seq   uint64              `json:"seq"`
	Error *jetstream.APIError `json:"error"`
}

func parsePubAck(m *nats.Msg) (pubAck, bool) {
	var a pubAck
	if json.Unmarshal(m.Data, &a) != nil || (a.Error == nil && a.Seq == 0) {
		return a, false
	}
	return a, true
}

// Update writes value to key if its last revision is last, as KeyValue.Update
// does. Of several answers a stored write wins: a deposed leader can refuse a
// write at once but cannot commit one, so its refusal does not hide a commit.
func (k *leaderReadKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	req := nats.NewMsg("$KV." + volumeLeaseBucket + "." + key)
	req.Data = value
	req.Header.Set(jetstream.ExpectedLastSubjSeqHeader, strconv.FormatUint(last, 10))
	msgs, err := k.requestAll(ctx, req, func(m *nats.Msg) bool {
		a, ok := parsePubAck(m)
		return ok && a.Error == nil
	})
	if err != nil {
		return 0, err
	}
	var refusal error
	for _, m := range msgs {
		a, ok := parsePubAck(m)
		switch {
		case !ok:
			refusal = cmp.Or(refusal, fmt.Errorf("write lease %s: an unreadable reply", key))
		case a.Error == nil:
			return a.Seq, nil
		case a.Error.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence,
			a.Error.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequenceConstant:
			refusal = cmp.Or(refusal, fmt.Errorf("%w: %w", a.Error, jetstream.ErrKeyRevisionMismatch))
		default:
			refusal = cmp.Or[error](refusal, a.Error)
		}
	}
	return 0, refusal
}

// Get is the last record of key. A delete or purge marker is reported as
// jetstream.ErrKeyNotFound, as KeyValue.Get does.
func (k *leaderReadKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	entry, removed, err := k.last(ctx, key)
	if err != nil {
		return nil, err
	}
	if removed {
		return nil, leaseRemovedError{revision: entry.revision}
	}
	return entry, nil
}

// Create writes key only if it has no live record, as KeyValue.Create does,
// but reads a delete or purge marker through the leader, not a direct get.
// A marker can expire during a claim, so a refused claim with no live record is replayed once.
func (k *leaderReadKV) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	if len(opts) > 0 {
		return 0, fmt.Errorf("create lease %s: options are not supported", key)
	}
	for range 2 {
		rev, err := k.Update(ctx, key, value, 0)
		if !errors.Is(err, jetstream.ErrKeyRevisionMismatch) {
			return rev, err
		}
		entry, removed, err := k.last(ctx, key)
		switch {
		case errors.Is(err, jetstream.ErrKeyNotFound):
			continue
		case err != nil:
			return 0, err
		case !removed:
			return 0, fmt.Errorf("create lease %s: %w", key, jetstream.ErrKeyExists)
		}
		rev, err = k.Update(ctx, key, value, entry.revision)
		if !errors.Is(err, jetstream.ErrKeyRevisionMismatch) {
			return rev, err
		}
	}
	return 0, fmt.Errorf("create lease %s: the key changed on every pass and no live record was read: %w", key, ErrLeaseStoreUnavailable)
}

// leaseReplyGrace is how long a lease read or write waits for more answers
// after the first. A deposed leader that has not learned of its successor
// still answers the stream's reads and refuses its writes, from a stale state.
const leaseReplyGrace = time.Second

// leaseRequestTimeout bounds a lease request whose caller set no deadline, as
// the JetStream client does, so a lost reply cannot hold a mount for ever.
const leaseRequestTimeout = 5 * time.Second

// leaseRemovedError is a delete or purge marker read through the leader, at a
// revision. It reads as jetstream.ErrKeyNotFound, as KeyValue.Get reports it.
type leaseRemovedError struct{ revision uint64 }

func (e leaseRemovedError) Error() string {
	return fmt.Sprintf("lease removed at revision %d", e.revision)
}

func (e leaseRemovedError) Is(target error) bool { return target == jetstream.ErrKeyNotFound }

// msgGetReply is one server's answer to STREAM.MSG.GET.
type msgGetReply struct {
	Error   *jetstream.APIError `json:"error"`
	Message *struct {
		Seq  uint64    `json:"seq"`
		Hdrs []byte    `json:"hdrs"`
		Data []byte    `json:"data"`
		Time time.Time `json:"time"`
	} `json:"message"`
}

// requestAll sends req and gathers every answer that arrives within
// leaseReplyGrace of the first, or until ctx ends once one has arrived. An
// answer for which final is true ends the wait at once.
func (k *leaderReadKV) requestAll(ctx context.Context, req *nats.Msg, final func(*nats.Msg) bool) ([]*nats.Msg, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, leaseRequestTimeout)
		defer cancel()
	}
	// A request cancelled before it is sent sends nothing, so a renewal that an
	// unmount stopped cannot extend the entry after the release.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req.Reply = nats.NewInbox()
	replies := make(chan *nats.Msg, 8)
	sub, err := k.nc.ChanSubscribe(req.Reply, replies)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err := k.nc.PublishMsg(req); err != nil {
		return nil, err
	}
	var got []*nats.Msg
	var grace <-chan time.Time
	for {
		select {
		case m := <-replies:
			if len(m.Data) == 0 && m.Header.Get("Status") == "503" {
				if len(got) == 0 {
					return nil, nats.ErrNoResponders
				}
				continue
			}
			got = append(got, m)
			if final != nil && final(m) {
				return got, nil
			}
			if grace == nil {
				grace = time.After(leaseReplyGrace)
			}
		case <-grace:
			return got, nil
		case <-ctx.Done():
			if len(got) > 0 {
				return got, nil
			}
			return nil, ctx.Err()
		}
	}
}

// last is key's last record, and whether it is a delete or purge marker. Of
// several answers the highest revision wins: a deposed leader's store holds
// only committed records, so it is never ahead of the current leader.
func (k *leaderReadKV) last(ctx context.Context, key string) (*leaderEntry, bool, error) {
	req, err := json.Marshal(map[string]string{"last_by_subj": "$KV." + volumeLeaseBucket + "." + key})
	if err != nil {
		return nil, false, err
	}
	msgs, err := k.requestAll(ctx, &nats.Msg{Subject: leaseMsgGetSubject, Data: req}, nil)
	if err != nil {
		return nil, false, err
	}
	var best *msgGetReply
	var firstErr error
	notFound := false
	for _, m := range msgs {
		var resp msgGetReply
		switch {
		case json.Unmarshal(m.Data, &resp) != nil:
			firstErr = cmp.Or(firstErr, fmt.Errorf("read lease %s: an unreadable reply", key))
		case resp.Error != nil && resp.Error.ErrorCode == jetstream.JSErrCodeMessageNotFound:
			notFound = true
		case resp.Error != nil:
			firstErr = cmp.Or[error](firstErr, resp.Error)
		case resp.Message == nil:
			firstErr = cmp.Or(firstErr, fmt.Errorf("read lease %s: no message in the reply", key))
		case best == nil || resp.Message.Seq > best.Message.Seq:
			best = &resp
		}
	}
	switch {
	case best != nil:
	case notFound && firstErr == nil:
		return nil, false, jetstream.ErrKeyNotFound
	default:
		return nil, false, firstErr
	}
	entry := &leaderEntry{key: key, value: best.Message.Data, revision: best.Message.Seq, created: best.Message.Time}
	if len(best.Message.Hdrs) > 0 {
		hdr, err := nats.DecodeHeadersMsg(best.Message.Hdrs)
		if err != nil {
			return nil, false, fmt.Errorf("read lease %s: headers: %w", key, err)
		}
		if op := hdr.Get("KV-Operation"); op == "DEL" || op == "PURGE" {
			return entry, true, nil
		}
	}
	return entry, false, nil
}
