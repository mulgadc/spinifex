package accounttermination

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/nats-io/nats.go/jetstream"
)

// ErrTruncated means a key list ended before the stream marked its end, so
// keys may be missing from it.
var ErrTruncated = errors.New("the key list ended before its last key")

// ListKeys lists the live keys that match filter. A list is returned only
// when the stream marks the end of its current values; a watch that closes
// first, at a cancel or a lost subscription, is ErrTruncated.
func ListKeys(ctx context.Context, kv jetstream.KeyValue, filter string) ([]string, error) {
	w, err := kv.Watch(ctx, filter, jetstream.MetaOnly())
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", filter, err)
	}
	defer func() { _ = w.Stop() }()
	live := map[string]bool{}
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("list %s: %w: %w", filter, ErrTruncated, ctx.Err())
		case e, ok := <-w.Updates():
			if !ok {
				return nil, fmt.Errorf("list %s: %w", filter, ErrTruncated)
			}
			if e != nil {
				live[e.Key()] = e.Operation() == jetstream.KeyValuePut
				continue
			}
			var keys []string
			for k, put := range live {
				if put {
					keys = append(keys, k)
				}
			}
			slices.Sort(keys)
			return keys, nil
		}
	}
}
