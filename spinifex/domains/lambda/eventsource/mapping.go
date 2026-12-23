// Package eventsource holds the Lambda event-source mapping record and its
// JetStream KV store.
package eventsource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// Record formats. FormatVersion is a mapping that acknowledges whole events;
// FormatPartialBatch is one that reads ReportBatchItemFailures responses. A
// reader that knows only FormatVersion refuses the other rather than ignore it.
const (
	FormatVersion      = 1
	FormatPartialBatch = 2
)

// KVBucket holds every mapping, keyed by UUID; the UUID is global in AWS.
const KVBucket = "lambda-event-source-mappings"

// Mapping states this build records. A mapping is Enabled from creation and
// Deleting from the delete request until its poller has stopped. A paused
// mapping is Disabling until its poller and SQS calls have ended, then Disabled.
const (
	StateEnabled   = "Enabled"
	StateDisabling = "Disabling"
	StateDisabled  = "Disabled"
	StateDeleting  = "Deleting"
)

// ReasonUserInitiated is the transition reason of a state the caller asked for.
const ReasonUserInitiated = "USER_INITIATED"

// ErrNotFound is returned for a UUID with no mapping.
var ErrNotFound = errors.New("eventsource: mapping not found")

// ErrConflict is returned when the record changed since it was read.
var ErrConflict = errors.New("eventsource: mapping changed concurrently")

// Mapping is one SQS event-source mapping.
type Mapping struct {
	FormatVersion  int    `json:"formatVersion"`
	UUID           string `json:"uuid"`
	AccountID      string `json:"accountId"`
	Region         string `json:"region"`
	FunctionName   string `json:"functionName"`
	FunctionARN    string `json:"functionArn"`
	EventSourceARN string `json:"eventSourceArn"`
	BatchSize      int64  `json:"batchSize"`
	State          string `json:"state"`
	// StateTransitionReason is USER_INITIATED, or the last receive failure
	// prefixed "PROBLEM: " while polling cannot proceed.
	StateTransitionReason string    `json:"stateTransitionReason"`
	LastModified          time.Time `json:"lastModified"`
}

// ReportsBatchItemFailures reports whether the mapping uses partial batch responses.
func (m Mapping) ReportsBatchItemFailures() bool { return m.FormatVersion == FormatPartialBatch }

// Store reads and writes mappings in KVBucket.
type Store struct {
	js jetstream.JetStream
	kv jetstream.KeyValue
}

// Open returns the store, creating its bucket on first use. Reads are
// answered by the stream leader.
func Open(ctx context.Context, js jetstream.JetStream) (*Store, error) {
	kv, err := kvstore.GetOrCreateBucket(ctx, js, KVBucket, 1)
	if err != nil {
		return nil, fmt.Errorf("eventsource: open bucket: %w", err)
	}
	return &Store{js: js, kv: kvstore.LeaderKV(js, kv)}, nil
}

func key(uuid string) string { return "esm." + uuid }

// Create writes a new mapping; a UUID already present is a conflict.
func (s *Store) Create(ctx context.Context, m Mapping) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if _, err := s.kv.Create(ctx, key(m.UUID), b); err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			return ErrConflict
		}
		return fmt.Errorf("eventsource: create: %w", err)
	}
	return nil
}

// Get returns the mapping and its KV revision.
func (s *Store) Get(ctx context.Context, uuid string) (Mapping, uint64, error) {
	e, err := s.kv.Get(ctx, key(uuid))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return Mapping{}, 0, ErrNotFound
	}
	if err != nil {
		return Mapping{}, 0, fmt.Errorf("eventsource: get: %w", err)
	}
	m, err := decode(e.Value())
	return m, e.Revision(), err
}

// Entry is one listed mapping with the revision it was read at.
type Entry struct {
	Mapping  Mapping
	Revision uint64
}

// List returns every mapping in the bucket once.
func (s *Store) List(ctx context.Context) ([]Entry, error) {
	lister, err := s.kv.ListKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("eventsource: list: %w", err)
	}
	defer func() { _ = lister.Stop() }()
	var out []Entry
	// A KV listing may repeat a key that changes while it is being listed.
	seen := map[string]bool{}
	for k := range lister.Keys() {
		if seen[k] {
			continue
		}
		seen[k] = true
		e, err := s.kv.Get(ctx, k)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("eventsource: list get: %w", err)
		}
		m, err := decode(e.Value())
		if err != nil {
			return nil, err
		}
		out = append(out, Entry{Mapping: m, Revision: e.Revision()})
	}
	return out, nil
}

// Page bounds: a page returns at most MaxPage mappings and examines at most
// maxPageScan stream sequences, whatever each one holds.
const (
	MaxPage     = 100
	maxPageScan = 200
)

// Page returns up to maxItems mappings that match, in stream order after
// sequence after. Each step is one leader get of an exact sequence, so a page
// costs at most its scan bound whatever the bucket holds. next is the last
// sequence examined, or 0 when the page reached the stream end it read.
func (s *Store) Page(ctx context.Context, after uint64, maxItems int, match func(Mapping) bool) (out []Entry, next uint64, err error) {
	if maxItems < 1 || maxItems > MaxPage {
		return nil, 0, fmt.Errorf("eventsource: page size %d is not between 1 and %d", maxItems, MaxPage)
	}
	stream := "KV_" + KVBucket
	info, err := s.js.Stream(ctx, stream)
	if err != nil {
		return nil, 0, fmt.Errorf("eventsource: page: %w", err)
	}
	state := info.CachedInfo().State
	if state.FirstSeq > 0 {
		after = max(after, state.FirstSeq-1)
	}
	prefix := "$KV." + KVBucket + "." + key("")
	out = []Entry{}
	for gets := 0; gets < maxPageScan && after < state.LastSeq; gets++ {
		seq := after + 1
		m, err := kvstore.LeaderMsgGet(ctx, s.js, stream, kvstore.MsgGetRequest{Seq: seq})
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			after = seq
			continue
		}
		if err != nil {
			return nil, 0, fmt.Errorf("eventsource: page: %w", err)
		}
		if m.Sequence != seq {
			return nil, 0, fmt.Errorf("eventsource: page: %w", jetstream.ErrInvalidJetStreamResponse)
		}
		if op := m.Header.Get("KV-Operation"); !strings.HasPrefix(m.Subject, prefix) || op == "DEL" || op == "PURGE" {
			after = seq
			continue
		}
		rec, err := decode(m.Data)
		if err != nil {
			return nil, 0, err
		}
		if !match(rec) {
			after = seq
			continue
		}
		if len(out) == maxItems {
			// A full page reached a mapping it cannot return; the marker stays before it.
			break
		}
		out = append(out, Entry{Mapping: rec, Revision: seq})
		after = seq
	}
	if after >= state.LastSeq {
		return out, 0, nil
	}
	return out, after, nil
}

// Update replaces the mapping only if it is still at revision.
func (s *Store) Update(ctx context.Context, m Mapping, revision uint64) (uint64, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return 0, err
	}
	rev, err := s.kv.Update(ctx, key(m.UUID), b, revision)
	if err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			return 0, ErrConflict
		}
		return 0, fmt.Errorf("eventsource: update: %w", err)
	}
	return rev, nil
}

// Remove deletes the mapping only if it is still at revision.
func (s *Store) Remove(ctx context.Context, uuid string, revision uint64) error {
	if err := s.kv.Delete(ctx, key(uuid), jetstream.LastRevision(revision)); err != nil {
		if errors.Is(err, jetstream.ErrKeyExists) {
			return ErrConflict
		}
		return fmt.Errorf("eventsource: remove: %w", err)
	}
	return nil
}

func decode(b []byte) (Mapping, error) {
	var m Mapping
	if err := json.Unmarshal(b, &m); err != nil {
		return Mapping{}, fmt.Errorf("eventsource: decode: %w", err)
	}
	if m.FormatVersion != FormatVersion && m.FormatVersion != FormatPartialBatch {
		return Mapping{}, fmt.Errorf("eventsource: record format %d is not %d or %d", m.FormatVersion, FormatVersion, FormatPartialBatch)
	}
	return m, nil
}
