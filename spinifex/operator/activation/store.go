package activation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// Key addresses the record in the cluster config bucket.
const Key = "activation"

var (
	// ErrNoRecord is a bucket with no activation record yet.
	ErrNoRecord = errors.New("activation record not found")
	// ErrUnknownVersion is a record written by a newer build.
	ErrUnknownVersion = errors.New("activation record has an unknown version")
)

// Store reads and writes the record with revision checks.
type Store struct {
	// Open returns the cluster config bucket.
	Open func(ctx context.Context) (jetstream.KeyValue, error)
}

// Get returns the record, or ErrNoRecord when none is written.
func (s Store) Get(ctx context.Context) (*Record, error) {
	kv, err := s.Open(ctx)
	if err != nil {
		return nil, fmt.Errorf("open activation bucket: %w", err)
	}
	entry, err := kv.Get(ctx, Key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, ErrNoRecord
	}
	if err != nil {
		return nil, fmt.Errorf("read activation record: %w", err)
	}
	var rec Record
	if err := json.Unmarshal(entry.Value(), &rec); err != nil {
		return nil, fmt.Errorf("decode activation record: %w", err)
	}
	if rec.Version != RecordVersion {
		return nil, fmt.Errorf("%w: %d", ErrUnknownVersion, rec.Version)
	}
	return &rec, nil
}

// Update applies mutate to the stored record in one revision-checked write.
// mutate reports whether it changed the record.
func (s Store) Update(ctx context.Context, mutate func(*Record) bool) (*Record, error) {
	kv, err := s.Open(ctx)
	if err != nil {
		return nil, fmt.Errorf("open activation bucket: %w", err)
	}
	return kvstore.Update(ctx, kv, Key, kvstore.CASConfig{NotFound: ErrNoRecord}, func(rec *Record) (bool, error) {
		if rec.Version != RecordVersion {
			return false, fmt.Errorf("%w: %d", ErrUnknownVersion, rec.Version)
		}
		return mutate(rec), nil
	})
}

// Seed writes first when no record exists and returns the stored record.
func (s Store) Seed(ctx context.Context, first Record) (*Record, error) {
	kv, err := s.Open(ctx)
	if err != nil {
		return nil, fmt.Errorf("open activation bucket: %w", err)
	}
	return kvstore.Update(ctx, kv, Key, kvstore.CASConfig{CreateIfAbsent: true}, func(rec *Record) (bool, error) {
		if rec.Version == 0 && rec.ClusterID == "" {
			*rec = first
			return true, nil
		}
		if rec.Version != RecordVersion {
			return false, fmt.Errorf("%w: %d", ErrUnknownVersion, rec.Version)
		}
		return false, nil
	})
}
