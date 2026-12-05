package kvstore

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

// ErrChanged reports that a watched key was written after the revision a
// caller read, so the caller's view of it is out of date.
var ErrChanged = errors.New("kvstore: the watched key changed since it was read")

// confirmGrace is how long a check write waits for more answers after the
// first. A deposed leader still refuses writes from its stale state, but only
// a leader with a quorum can store one, so a stored answer wins.
const confirmGrace = time.Second

// confirmTimeout bounds a whole check, so a check nobody answers, as during a
// leader election, cannot hold its caller for the caller's whole lifetime.
const confirmTimeout = 5 * time.Second

// ConfirmUnchanged proves that watchedKey of bucket still has revision rev (0:
// no record) at the stream leader, by storing a record under checkKey that is
// conditioned on watchedKey's last revision. Nil means stored; ErrChanged means
// a server refused it for its revision; any other error means nothing is known.
func ConfirmUnchanged(ctx context.Context, nc *nats.Conn, bucket, checkKey, watchedKey string, rev uint64) error {
	ctx, cancel := context.WithTimeout(ctx, confirmTimeout)
	defer cancel()
	msg := nats.NewMsg("$KV." + bucket + "." + checkKey)
	msg.Data = []byte(time.Now().UTC().Format(time.RFC3339Nano))
	msg.Header.Set(jetstream.ExpectedLastSubjSeqHeader, strconv.FormatUint(rev, 10))
	msg.Header.Set("Nats-Expected-Last-Subject-Sequence-Subject", "$KV."+bucket+"."+watchedKey)
	msg.Reply = nats.NewInbox()

	replies := make(chan *nats.Msg, 8)
	sub, err := nc.ChanSubscribe(msg.Reply, replies)
	if err != nil {
		return err
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err := nc.PublishMsg(msg); err != nil {
		return err
	}

	var refusal error
	var grace <-chan time.Time
	answered := false
	for {
		select {
		case m := <-replies:
			if len(m.Data) == 0 && m.Header.Get("Status") == "503" {
				return cmp.Or(refusal, nats.ErrNoResponders)
			}
			var ack struct {
				Seq   uint64              `json:"seq"`
				Error *jetstream.APIError `json:"error"`
			}
			switch {
			case json.Unmarshal(m.Data, &ack) != nil:
				refusal = cmp.Or(refusal, fmt.Errorf("kvstore: confirm %s: an unreadable reply", watchedKey))
			case ack.Error == nil && ack.Seq > 0:
				return nil
			case ack.Error != nil && (ack.Error.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence ||
				ack.Error.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequenceConstant):
				refusal = cmp.Or(refusal, fmt.Errorf("%w: %w", ErrChanged, ack.Error))
			case ack.Error != nil:
				refusal = cmp.Or[error](refusal, ack.Error)
			}
			answered = true
			if grace == nil {
				grace = time.After(confirmGrace)
			}
		case <-grace:
			return refusal
		case <-ctx.Done():
			if answered {
				return refusal
			}
			return ctx.Err()
		}
	}
}
