package jetstream

import (
	"context"

	"github.com/mulgadc/bluebottle/pkg/safecast"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/message"
	jsapi "github.com/nats-io/nats.go/jetstream"
)

// Attach binds a store to a layout New has already provisioned. It sends no
// stream update, so a stream leader election cannot drop its reply.
func Attach(ctx context.Context, js jsapi.JetStream, cfg Config) (*Store, error) {
	s := &Store{
		js:      js,
		limits:  message.Limits{RetentionBackstop: message.MinRetentionBackstop, IdempotencyWindow: cfg.DuplicateWindow},
		streams: make(map[message.Shard]jsapi.Stream, cfg.MessageStreams),
		buckets: make(map[message.Shard]jsapi.KeyValue, cfg.StateBuckets),
	}
	for i := range cfg.MessageStreams {
		shard := message.Shard(safecast.IntToUint32(i))
		stream, err := js.Stream(ctx, StreamName(shard))
		if err != nil {
			return nil, err
		}
		s.streams[shard] = stream
	}
	for i := range cfg.StateBuckets {
		shard := message.Shard(safecast.IntToUint32(i))
		kv, err := js.KeyValue(ctx, BucketName(shard))
		if err != nil {
			return nil, err
		}
		s.buckets[shard] = kv
	}
	return s, nil
}
