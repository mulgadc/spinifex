package natgw

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// kvOperationHeader marks a KV stream message that deletes or purges its key.
const kvOperationHeader = "KV-Operation"

var literalKVKey = regexp.MustCompile(`^[-/_=.a-zA-Z0-9]+$`)

// validLiteralKVKey also refuses an empty token: a leading, trailing or double dot.
func validLiteralKVKey(key string) bool {
	return literalKVKey.MatchString(key) && key[0] != '.' && key[len(key)-1] != '.' && !strings.Contains(key, "..")
}

// leaderRead point-reads key as the stream leader holds it, and returns the value
// and its revision. An absent, deleted or purged key is jetstream.ErrKeyNotFound,
// and a key that is not one literal subject is jetstream.ErrInvalidKey.
type leaderRead func(ctx context.Context, key string) (value []byte, revision uint64, err error)

// leaderReadOf reads bucket's keys by a stream message get, which only the stream
// leader answers, so a replica that has not applied a write is never the source.
func leaderReadOf(js jetstream.JetStream, bucket string) leaderRead {
	return func(ctx context.Context, key string) ([]byte, uint64, error) {
		if !validLiteralKVKey(key) {
			return nil, 0, jetstream.ErrInvalidKey
		}
		subject := "$KV." + bucket + "." + key
		msg, err := kvstore.LeaderMsgGet(ctx, js, "KV_"+bucket, kvstore.MsgGetRequest{LastFor: subject})
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return nil, 0, jetstream.ErrKeyNotFound
		}
		if err != nil {
			return nil, 0, err
		}
		if msg.Subject != subject {
			return nil, 0, fmt.Errorf("leader read %s: reply is for subject %q", key, msg.Subject)
		}
		if op := msg.Header.Get(kvOperationHeader); op == "DEL" || op == "PURGE" {
			return nil, 0, jetstream.ErrKeyNotFound
		}
		return msg.Data, msg.Sequence, nil
	}
}
