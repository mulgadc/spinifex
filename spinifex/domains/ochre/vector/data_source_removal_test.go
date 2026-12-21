package vector

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptedRemover answers RemoveDataSource from a list and records each call.
type scriptedRemover struct {
	VectorBackend

	answers []struct {
		removed int
		more    bool
		err     error
	}
	calls []string
}

func (s *scriptedRemover) RemoveDataSource(_ context.Context, _, _, dataSourceID string, _ int) (int, bool, error) {
	s.calls = append(s.calls, dataSourceID)
	a := s.answers[len(s.calls)-1]
	return a.removed, a.more, a.err
}

func answer(removed int, more bool, err error) struct {
	removed int
	more    bool
	err     error
} {
	return struct {
		removed int
		more    bool
		err     error
	}{removed, more, err}
}

func TestRemoveDataSourceRows_DELETELoopsUntilNoMoreRemain(t *testing.T) {
	t.Parallel()
	remover := &scriptedRemover{answers: []struct {
		removed int
		more    bool
		err     error
	}{answer(1000, true, nil), answer(1000, true, nil), answer(40, false, nil)}}

	total, err := RemoveDataSourceRows(context.Background(), remover, "111111111111", "idx", DataSourceRecord{ID: "ds-a", DataDeletionPolicy: DataDeletionPolicyDelete})

	require.NoError(t, err)
	assert.Equal(t, 2040, total)
	assert.Equal(t, []string{"ds-a", "ds-a", "ds-a"}, remover.calls)
}

func TestRemoveDataSourceRows_ARecordWithNoPolicyIsDELETE(t *testing.T) {
	t.Parallel()
	remover := &scriptedRemover{answers: []struct {
		removed int
		more    bool
		err     error
	}{answer(5, false, nil)}}

	total, err := RemoveDataSourceRows(context.Background(), remover, "111111111111", "idx", DataSourceRecord{ID: "ds-a"})

	require.NoError(t, err)
	assert.Equal(t, 5, total)
}

func TestRemoveDataSourceRows_RETAINSendsNothing(t *testing.T) {
	t.Parallel()
	remover := &scriptedRemover{}

	total, err := RemoveDataSourceRows(context.Background(), remover, "111111111111", "idx", DataSourceRecord{ID: "ds-a", DataDeletionPolicy: DataDeletionPolicyRetain})

	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, remover.calls)
}

func TestRemoveDataSourceRows_StopsWhenABatchMakesNoProgress(t *testing.T) {
	t.Parallel()
	remover := &scriptedRemover{answers: []struct {
		removed int
		more    bool
		err     error
	}{answer(10, true, nil), answer(0, true, nil), answer(10, false, nil)}}

	total, err := RemoveDataSourceRows(context.Background(), remover, "111111111111", "idx", DataSourceRecord{ID: "ds-a"})

	require.Error(t, err)
	assert.Equal(t, 10, total)
	assert.Len(t, remover.calls, 2, "the loop stops at the batch that removed nothing")
}

func TestRemoveDataSourceRows_AFailedBatchReturnsItsError(t *testing.T) {
	t.Parallel()
	failure := errors.New("rds: the agent did not answer in time")
	remover := &scriptedRemover{answers: []struct {
		removed int
		more    bool
		err     error
	}{answer(10, true, nil), answer(0, false, failure)}}

	total, err := RemoveDataSourceRows(context.Background(), remover, "111111111111", "idx", DataSourceRecord{ID: "ds-a"})

	require.ErrorIs(t, err, failure)
	assert.Equal(t, 10, total)
}

// Against the fake store, removing one data source leaves the other's rows.
func TestRemoveDataSourceRows_RemovesOnlyThatSourcesRowsAcrossBatches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backend := newFakeBackend()
	rows := func(n int) []VectorRow {
		out := make([]VectorRow, n)
		for i := range out {
			out[i] = VectorRow{Chunk: "chunk"}
		}
		return out
	}
	require.NoError(t, backend.ReplaceDocument(ctx, "111111111111", "idx", "ds-a", "k1", rows(3)))
	require.NoError(t, backend.ReplaceDocument(ctx, "111111111111", "idx", "ds-a", "k2", rows(2)))
	require.NoError(t, backend.ReplaceDocument(ctx, "111111111111", "idx", "ds-b", "k1", rows(4)))

	batched := &batchLimiter{VectorBackend: backend}
	total, err := RemoveDataSourceRows(ctx, batched, "111111111111", "idx", DataSourceRecord{ID: "ds-a"})

	require.NoError(t, err)
	assert.Equal(t, 5, total)
	assert.Greater(t, batched.calls, 1, "the rows went in several batches")
	assert.Empty(t, backend.dataSourceRows("111111111111", "idx", "ds-a", "k1"))
	assert.Empty(t, backend.dataSourceRows("111111111111", "idx", "ds-a", "k2"))
	assert.Len(t, backend.dataSourceRows("111111111111", "idx", "ds-b", "k1"), 4)
}

// batchLimiter caps each remove at two rows so a small fixture spans batches.
type batchLimiter struct {
	VectorBackend

	calls int
}

func (b *batchLimiter) RemoveDataSource(ctx context.Context, accountID, indexID, dataSourceID string, _ int) (int, bool, error) {
	b.calls++
	return b.VectorBackend.RemoveDataSource(ctx, accountID, indexID, dataSourceID, 2)
}
