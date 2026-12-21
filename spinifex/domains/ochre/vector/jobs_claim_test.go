package vector

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newClaimJobStore(t *testing.T) *JobStore {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	store := NewJobStore(js)
	now := time.Now().UTC()
	require.NoError(t, store.Reserve(context.Background(), ingestAccountA, JobRecord{
		ID: "job-claim", IndexID: "idx-one", State: JobStatePending, CreatedAt: now, UpdatedAt: now,
	}))
	return store
}

func TestJobStore_Claim_OnlyOneOfManyWorkersWinsAPendingJob(t *testing.T) {
	t.Parallel()
	store := newClaimJobStore(t)
	ctx := context.Background()

	var wins atomic.Int32
	var wg sync.WaitGroup
	for _, owner := range []string{"w1", "w2", "w3", "w4"} {
		wg.Go(func() {
			ok, err := store.Claim(ctx, ingestAccountA, "job-claim", owner, jobStaleAfter)
			assert.NoError(t, err)
			if ok {
				wins.Add(1)
			}
		})
	}
	wg.Wait()

	assert.Equal(t, int32(1), wins.Load())
	rec, err := store.Get(ctx, ingestAccountA, "job-claim")
	require.NoError(t, err)
	assert.Equal(t, JobStateRunning, rec.State)
	assert.NotEmpty(t, rec.Owner)
}

func TestJobStore_Claim_TakesOverARunningJobOnlyOnceItIsStale(t *testing.T) {
	t.Parallel()
	store := newClaimJobStore(t)
	ctx := context.Background()
	ok, err := store.Claim(ctx, ingestAccountA, "job-claim", "first", jobStaleAfter)
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = store.Claim(ctx, ingestAccountA, "job-claim", "second", jobStaleAfter)
	require.NoError(t, err)
	assert.False(t, ok, "a fresh RUNNING job is not claimable")

	require.NoError(t, store.store.Mutate(ctx, jobKey(ingestAccountA, "job-claim"), func(rec *JobRecord) (bool, error) {
		rec.UpdatedAt = time.Now().Add(-2 * jobStaleAfter)
		return true, nil
	}))
	ok, err = store.Claim(ctx, ingestAccountA, "job-claim", "second", jobStaleAfter)
	require.NoError(t, err)
	assert.True(t, ok, "a stale RUNNING job is claimable")
}

func TestJobStore_UpdateOwned_ASupersededWorkerCannotOverwriteTheRecord(t *testing.T) {
	t.Parallel()
	store := newClaimJobStore(t)
	ctx := context.Background()
	ok, err := store.Claim(ctx, ingestAccountA, "job-claim", "old", jobStaleAfter)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, store.store.Mutate(ctx, jobKey(ingestAccountA, "job-claim"), func(rec *JobRecord) (bool, error) {
		rec.UpdatedAt = time.Now().Add(-2 * jobStaleAfter)
		return true, nil
	}))
	ok, err = store.Claim(ctx, ingestAccountA, "job-claim", "new", jobStaleAfter)
	require.NoError(t, err)
	require.True(t, ok)

	err = store.UpdateOwned(ctx, ingestAccountA, "job-claim", "old", func(rec *JobRecord) { rec.State = JobStateReady })
	require.ErrorIs(t, err, ErrJobSuperseded)
	rec, err := store.Get(ctx, ingestAccountA, "job-claim")
	require.NoError(t, err)
	assert.Equal(t, JobStateRunning, rec.State)
	assert.Equal(t, "new", rec.Owner)

	require.NoError(t, store.UpdateOwned(ctx, ingestAccountA, "job-claim", "new", func(rec *JobRecord) { rec.State = JobStateReady }))
}

func TestRunJob_TwoWorkersOnOneJobRunItOnce(t *testing.T) {
	t.Parallel()
	svc, _, backend, store, _ := newIngestTestSetup(t)
	ctx := context.Background()
	key := ingestPrefix + "doc1.txt"
	putObject(t, store, key, "the quick brown fox jumps over the lazy dog")
	job, err := svc.StartIngest(ctx, ingestAccountA, "idx-one", testSource(), "")
	require.NoError(t, err)

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_ = svc.RunJob(ctx, *job)
		})
	}
	wg.Wait()

	assert.Equal(t, 1, backend.replaceDocumentCallCount(ingestAccountA, "idx-one", key), "only the claiming worker ingests")
	rec, err := svc.Jobs.Get(ctx, ingestAccountA, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStateReady, rec.State)
}

func TestRunJob_ASupersededRunWritesNothingMoreOnceItNoticesTheLoss(t *testing.T) {
	t.Parallel()
	svc, _, backend, store, embedder := newIngestTestSetup(t)
	ctx := context.Background()
	first, second := ingestPrefix+"doc1.txt", ingestPrefix+"doc2.txt"
	putObject(t, store, first, "the quick brown fox jumps over the lazy dog")
	putObject(t, store, second, "pack my box with five dozen liquor jugs")
	job, err := svc.StartIngest(ctx, ingestAccountA, "idx-one", testSource(), "")
	require.NoError(t, err)
	embedder.beforeEmbed = func(callNum int) {
		if callNum != 1 {
			return
		}
		assert.NoError(t, svc.Jobs.store.Mutate(ctx, jobKey(ingestAccountA, job.ID), func(rec *JobRecord) (bool, error) {
			rec.Owner = "another-run"
			return true, nil
		}))
	}

	err = svc.RunJob(ctx, *job)

	require.ErrorIs(t, err, ErrJobSuperseded)
	assert.Equal(t, 1, backend.replaceDocumentCallCount(ingestAccountA, "idx-one", first), "the document in flight finishes")
	assert.Zero(t, backend.replaceDocumentCallCount(ingestAccountA, "idx-one", second), "no document is written after the loss")
	rec, err := svc.Jobs.Get(ctx, ingestAccountA, job.ID)
	require.NoError(t, err)
	assert.Equal(t, "another-run", rec.Owner)
	assert.Equal(t, JobStateRunning, rec.State)
}
