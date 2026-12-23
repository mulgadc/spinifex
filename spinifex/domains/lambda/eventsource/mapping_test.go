package eventsource_test

import (
	"strings"
	"sync"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/eventsource"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStore_RevisionsGuardEveryChange(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	s, err := eventsource.Open(t.Context(), js)
	require.NoError(t, err)

	entries, err := s.List(t.Context())
	require.NoError(t, err)
	assert.Empty(t, entries)

	m := eventsource.Mapping{FormatVersion: eventsource.FormatVersion, UUID: "u1", State: eventsource.StateEnabled}
	require.NoError(t, s.Create(t.Context(), m))
	require.ErrorIs(t, s.Create(t.Context(), m), eventsource.ErrConflict)

	got, rev, err := s.Get(t.Context(), "u1")
	require.NoError(t, err)
	assert.Equal(t, m, got)

	m.State = eventsource.StateDeleting
	newRev, err := s.Update(t.Context(), m, rev)
	require.NoError(t, err)
	_, err = s.Update(t.Context(), m, rev)
	require.ErrorIs(t, err, eventsource.ErrConflict, "a stale revision never overwrites")
	require.ErrorIs(t, s.Remove(t.Context(), "u1", rev), eventsource.ErrConflict, "a stale revision never removes")

	require.NoError(t, s.Remove(t.Context(), "u1", newRev))
	_, _, err = s.Get(t.Context(), "u1")
	require.ErrorIs(t, err, eventsource.ErrNotFound)
	entries, err = s.List(t.Context())
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestStore_PageSkipsRemovedAndUnmatchedMappings(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	s, err := eventsource.Open(t.Context(), js)
	require.NoError(t, err)
	_, _, err = s.Page(t.Context(), 0, eventsource.MaxPage+1, func(eventsource.Mapping) bool { return true })
	require.Error(t, err, "a page larger than MaxPage is refused")

	for _, u := range []string{"a", "skip", "gone", "b", "c"} {
		require.NoError(t, s.Create(t.Context(), eventsource.Mapping{FormatVersion: eventsource.FormatVersion, UUID: u}))
	}
	_, rev, err := s.Get(t.Context(), "gone")
	require.NoError(t, err)
	require.NoError(t, s.Remove(t.Context(), "gone", rev))

	match := func(m eventsource.Mapping) bool { return m.UUID != "skip" }
	var got []string
	after := uint64(0)
	for {
		page, next, err := s.Page(t.Context(), after, 2, match)
		require.NoError(t, err)
		for _, e := range page {
			got = append(got, e.Mapping.UUID)
		}
		if next == 0 {
			break
		}
		require.Len(t, page, 2, "a page before the last is full")
		after = next
	}
	assert.Equal(t, []string{"a", "b", "c"}, got)
}

func TestStore_ReadsBothFormatsAndRefusesOthers(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	s, err := eventsource.Open(t.Context(), js)
	require.NoError(t, err)
	kv, err := js.KeyValue(t.Context(), eventsource.KVBucket)
	require.NoError(t, err)

	_, err = kv.Put(t.Context(), "esm.old", []byte(`{"formatVersion":1,"uuid":"old","state":"Enabled","batchSize":10}`))
	require.NoError(t, err)
	old, _, err := s.Get(t.Context(), "old")
	require.NoError(t, err)
	assert.False(t, old.ReportsBatchItemFailures(), "a format 1 record acknowledges whole events")

	partial := eventsource.Mapping{FormatVersion: eventsource.FormatPartialBatch, UUID: "partial", State: eventsource.StateEnabled}
	require.NoError(t, s.Create(t.Context(), partial))
	got, _, err := s.Get(t.Context(), "partial")
	require.NoError(t, err)
	assert.Equal(t, partial, got)
	assert.True(t, got.ReportsBatchItemFailures())

	_, err = kv.Put(t.Context(), "esm.future", []byte(`{"formatVersion":3,"uuid":"future","state":"Enabled"}`))
	require.NoError(t, err)
	_, _, err = s.Get(t.Context(), "future")
	require.ErrorContains(t, err, "record format 3")
	_, err = s.List(t.Context())
	require.ErrorContains(t, err, "record format 3", "a list never returns a record it cannot read")
}

// Get and List read through the stream leader, never a direct get that a
// lagging replica may answer.
func TestStore_ReadsGoToTheStreamLeader(t *testing.T) {
	_, nc, js := testutil.StartTestJetStream(t)
	s, err := eventsource.Open(t.Context(), js)
	require.NoError(t, err)
	m := eventsource.Mapping{FormatVersion: eventsource.FormatVersion, UUID: "u1", State: eventsource.StateEnabled}
	require.NoError(t, s.Create(t.Context(), m))

	var mu sync.Mutex
	var subjects []string
	sub, err := nc.Subscribe("$JS.API.>", func(msg *nats.Msg) {
		mu.Lock()
		subjects = append(subjects, msg.Subject)
		mu.Unlock()
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, _, err = s.Get(t.Context(), "u1")
	require.NoError(t, err)
	entries, err := s.List(t.Context())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.NoError(t, nc.Flush())
	// Flush only proves the server saw the requests; the barrier proves the
	// subscription callback has handled every message delivered so far.
	delivered := make(chan struct{})
	require.NoError(t, nc.Barrier(func() { close(delivered) }))
	<-delivered

	mu.Lock()
	defer mu.Unlock()
	leaderGets := 0
	for _, subj := range subjects {
		assert.False(t, strings.HasPrefix(subj, "$JS.API.DIRECT.GET."), "mapping read used a direct get: %s", subj)
		if subj == "$JS.API.STREAM.MSG.GET.KV_"+eventsource.KVBucket {
			leaderGets++
		}
	}
	assert.Equal(t, 2, leaderGets, "Get and List each read the mapping from the leader")
}
