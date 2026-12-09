package eventsource_test

import (
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/eventsource"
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
