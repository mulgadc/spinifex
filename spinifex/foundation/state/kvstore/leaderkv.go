package kvstore

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// literalKVKey matches a KV key that names exactly one subject: the key
// characters of the jetstream client, so no wildcard, space or empty token.
var literalKVKey = regexp.MustCompile(`^[-/_=.a-zA-Z0-9]+$`)

// ValidLiteralKVKey reports whether key names one literal subject. It also
// refuses an empty token: a leading, trailing or double dot.
func ValidLiteralKVKey(key string) bool {
	return literalKVKey.MatchString(key) && key[0] != '.' && key[len(key)-1] != '.' && !strings.Contains(key, "..")
}

// leaderKV reads through the stream leader so a lagging replica never returns
// a value from before a write it has not applied yet.
type leaderKV struct {
	jetstream.KeyValue

	js jetstream.JetStream
}

var _ jetstream.KeyValue = (*leaderKV)(nil)

// LeaderKV returns kv with Get answered by the stream leader. Writes are
// unchanged: the leader already serialises them.
func LeaderKV(js jetstream.JetStream, kv jetstream.KeyValue) jetstream.KeyValue {
	return &leaderKV{KeyValue: kv, js: js}
}

// Get refuses a key that is not one literal subject, as the wrapped Get does:
// a wildcard in LastFor would return the last value of some other key.
func (k *leaderKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if !ValidLiteralKVKey(key) {
		return nil, jetstream.ErrInvalidKey
	}
	bucket := k.Bucket()
	msg, err := LeaderMsgGet(ctx, k.js, "KV_"+bucket, MsgGetRequest{LastFor: "$KV." + bucket + "." + key})
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, jetstream.ErrKeyNotFound
	}
	if err != nil {
		return nil, err
	}
	if op := msg.Header.Get("KV-Operation"); op == "DEL" || op == "PURGE" {
		return nil, jetstream.ErrKeyNotFound
	}
	return &leaderEntry{bucket: bucket, key: key, msg: msg}, nil
}

// leaderEntry is the value and revision of one leader read.
type leaderEntry struct {
	bucket, key string
	msg         *jetstream.RawStreamMsg
}

func (e *leaderEntry) Bucket() string                  { return e.bucket }
func (e *leaderEntry) Key() string                     { return e.key }
func (e *leaderEntry) Value() []byte                   { return e.msg.Data }
func (e *leaderEntry) Revision() uint64                { return e.msg.Sequence }
func (e *leaderEntry) Created() time.Time              { return e.msg.Time }
func (e *leaderEntry) Delta() uint64                   { return 0 }
func (e *leaderEntry) Operation() jetstream.KeyValueOp { return jetstream.KeyValuePut }
