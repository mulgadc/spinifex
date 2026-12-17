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

// CountKeys counts the live keys that match filter. It reads at most limit
// entries and returns how many it read: complete is false when more may
// match. A watch that ends before the end marker is ErrTruncated.
func CountKeys(ctx context.Context, kv jetstream.KeyValue, filter string, limit int) (live, read int, complete bool, err error) {
	if limit <= 0 {
		return 0, 0, false, nil
	}
	w, err := kv.Watch(ctx, filter, jetstream.MetaOnly())
	if err != nil {
		return 0, 0, false, fmt.Errorf("count %s: %w", filter, err)
	}
	defer func() { _ = w.Stop() }()
	for {
		select {
		case <-ctx.Done():
			return live, read, false, fmt.Errorf("count %s: %w: %w", filter, ErrTruncated, ctx.Err())
		case e, ok := <-w.Updates():
			if !ok {
				return live, read, false, fmt.Errorf("count %s: %w", filter, ErrTruncated)
			}
			if e == nil {
				return live, read, true, nil
			}
			if read == limit {
				return live, read, false, nil
			}
			read++
			if e.Operation() == jetstream.KeyValuePut {
				live++
			}
		}
	}
}
