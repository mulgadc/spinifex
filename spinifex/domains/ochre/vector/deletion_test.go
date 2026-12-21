package vector

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	deleteAccount = "111111111111"
	deleteIndexID = "idx-del"
	deleteKBID    = "kb-del"
)

type deletionFixture struct {
	registry *Registry
	kbs      *KBStore
	sources  *DataSourceStore
	jobs     *JobStore
	backend  *fakeBackend
	reaper   *DeletionReaper
	ingest   *IngestService
	embedder *stubEmbedder
}

// newDeletionFixture holds one knowledge base on one READY index, with the data
// sources named by policies (id to policy), each with one row.
func newDeletionFixture(t *testing.T, policies map[string]string) *deletionFixture {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	f := &deletionFixture{
		registry: NewRegistry(js), kbs: NewKBStore(js), sources: NewDataSourceStore(js), jobs: NewJobStore(js),
		backend: newFakeBackend(), embedder: &stubEmbedder{},
	}
	now := time.Now().UTC()
	require.NoError(t, f.registry.Reserve(ctx, deleteAccount, Record{
		ID: deleteIndexID, Dimension: 2, EmbeddingModel: "stub-embed", State: StateCreating, RoleArn: testExecutionRoleArn, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, f.registry.SetState(ctx, deleteAccount, deleteIndexID, StateReady))
	require.NoError(t, f.kbs.Create(ctx, deleteAccount, KBRecord{ID: deleteKBID, Name: "kb", Status: StateReady, IndexID: deleteIndexID}))
	for id, policy := range policies {
		require.NoError(t, f.sources.Create(ctx, deleteAccount, DataSourceRecord{
			ID: id, KnowledgeBaseID: deleteKBID, Name: id, Status: StateReady, Source: testSource(), DataDeletionPolicy: policy,
		}))
		require.NoError(t, f.backend.ReplaceDocument(ctx, deleteAccount, deleteIndexID, id, "docs/a.txt", []VectorRow{{Embedding: []float32{1, 2}, Chunk: "row of " + id}}))
	}
	f.reaper = &DeletionReaper{KBs: f.kbs, DataSources: f.sources, Jobs: f.jobs, Backend: f.backend, Indexes: NewService(f.registry, f.backend)}
	f.ingest = NewIngestService(f.jobs, f.registry, f.backend, storeFactoryOf(objectstore.NewMemoryObjectStore()), f.embedder)
	f.ingest.DataSources = f.sources
	return f
}

func (f *deletionFixture) rows(dataSourceID string) int {
	return len(f.backend.dataSourceRows(deleteAccount, deleteIndexID, dataSourceID, "docs/a.txt"))
}

func (f *deletionFixture) sourceRecord(t *testing.T, id string) *DataSourceRecord {
	t.Helper()
	rec, err := f.sources.Get(context.Background(), deleteAccount, id)
	require.NoError(t, err)
	return rec
}

func TestDeletionReaper_ADeleteSourceRemovesOnlyItsRowsAndItsRecord(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-1": DataDeletionPolicyDelete, "ds-2": DataDeletionPolicyDelete})
	ctx := context.Background()
	require.NoError(t, f.sources.MarkDeleting(ctx, deleteAccount, "ds-1"))

	require.NoError(t, f.reaper.Run(ctx))

	assert.Zero(t, f.rows("ds-1"))
	assert.Equal(t, 1, f.rows("ds-2"), "another data source keeps its rows")
	assert.Nil(t, f.sourceRecord(t, "ds-1"))
	assert.NotNil(t, f.sourceRecord(t, "ds-2"))
}

func TestDeletionReaper_ARetainSourceSendsNoRemoveAndStillLosesItsRecord(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-r": DataDeletionPolicyRetain})
	ctx := context.Background()
	require.NoError(t, f.sources.MarkDeleting(ctx, deleteAccount, "ds-r"))

	require.NoError(t, f.reaper.Run(ctx))

	assert.Zero(t, f.backend.removeCalls, "RETAIN sends no remove")
	assert.Equal(t, 1, f.rows("ds-r"))
	assert.Nil(t, f.sourceRecord(t, "ds-r"))
}

func TestDeletionReaper_AFailedRemovalStaysPendingAndRetries(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-1": DataDeletionPolicyDelete})
	ctx := context.Background()
	require.NoError(t, f.sources.MarkDeleting(ctx, deleteAccount, "ds-1"))
	f.backend.failRemove = errors.New("rds: the agent did not answer in time")

	err := f.reaper.Run(ctx)

	require.ErrorContains(t, err, "did not answer")
	rec := f.sourceRecord(t, "ds-1")
	require.NotNil(t, rec, "the record stays while its rows remain")
	assert.Equal(t, StateDeleting, rec.Status)
	assert.Equal(t, 1, f.rows("ds-1"))

	f.backend.failRemove = nil
	require.NoError(t, f.reaper.Run(ctx))
	assert.Zero(t, f.rows("ds-1"))
	assert.Nil(t, f.sourceRecord(t, "ds-1"))
}

// The agent refuses the removal while another table cascades from the chunk
// table. The record stays DELETING, the rows stay, and the reason reaches the log.
func TestDeletionReaper_ACascadeRefusalKeepsTheSourceDeletingWithItsReason(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-1": DataDeletionPolicyDelete})
	ctx := context.Background()
	require.NoError(t, f.sources.MarkDeleting(ctx, deleteAccount, "ds-1"))
	f.backend.failRemove = errors.New("cascade-refused: another table has a foreign key onto the knowledge base table that cascades, sets null or sets default on delete")

	err := f.reaper.Run(ctx)
	require.ErrorContains(t, err, "cascade-refused")
	require.ErrorContains(t, f.reaper.Run(ctx), "cascade-refused", "the reaper tries again on its next pass")

	rec := f.sourceRecord(t, "ds-1")
	require.NotNil(t, rec)
	assert.Equal(t, StateDeleting, rec.Status)
	assert.Equal(t, 1, f.rows("ds-1"))
}

func TestDeletionReaper_APendingJobHoldsTheDeleteUntilTheJobStopsWithoutWriting(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-1": DataDeletionPolicyDelete})
	ctx := context.Background()
	job, err := f.ingest.StartIngest(ctx, deleteAccount, deleteIndexID, testSource(), "ds-1")
	require.NoError(t, err)
	require.NoError(t, f.sources.MarkDeleting(ctx, deleteAccount, "ds-1"))

	require.NoError(t, f.reaper.Run(ctx))
	assert.Equal(t, 1, f.rows("ds-1"), "nothing is removed while a job is pending")
	assert.NotNil(t, f.sourceRecord(t, "ds-1"))

	require.NoError(t, f.ingest.Sweep(ctx))
	got, err := f.jobs.Get(ctx, deleteAccount, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStateStopped, got.State)
	assert.Zero(t, f.embedder.callCount(), "the stopped job read and embedded nothing")
	assert.Zero(t, f.backend.replaceDocumentCallCount(deleteAccount, deleteIndexID, ingestPrefix+"a.txt"))

	require.NoError(t, f.reaper.Run(ctx))
	assert.Zero(t, f.rows("ds-1"), "no retrievable rows remain")
	assert.Nil(t, f.sourceRecord(t, "ds-1"))
}

func TestDeletionReaper_AKnowledgeBaseAppliesEachSourcesPolicyThenRemovesItself(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-d": DataDeletionPolicyDelete, "ds-r": DataDeletionPolicyRetain})
	ctx := context.Background()
	require.NoError(t, f.sources.MarkDeleting(ctx, deleteAccount, "ds-d"))
	require.NoError(t, f.sources.MarkDeleting(ctx, deleteAccount, "ds-r"))
	require.NoError(t, f.kbs.MarkDeleting(ctx, deleteAccount, deleteKBID))

	require.NoError(t, f.reaper.Run(ctx))

	assert.Zero(t, f.rows("ds-d"))
	assert.Equal(t, 1, f.rows("ds-r"), "the RETAIN source keeps its rows")
	kb, err := f.kbs.Get(ctx, deleteAccount, deleteKBID)
	require.NoError(t, err)
	assert.Nil(t, kb)
	idx, err := f.registry.Get(ctx, deleteAccount, deleteIndexID)
	require.NoError(t, err)
	assert.Nil(t, idx)
}

func TestDeletionReaper_AKnowledgeBaseWaitsForAFailingSource(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-d": DataDeletionPolicyDelete})
	ctx := context.Background()
	require.NoError(t, f.sources.MarkDeleting(ctx, deleteAccount, "ds-d"))
	require.NoError(t, f.kbs.MarkDeleting(ctx, deleteAccount, deleteKBID))
	f.backend.failRemove = errors.New("rds: unavailable")

	require.Error(t, f.reaper.Run(ctx))

	kb, err := f.kbs.Get(ctx, deleteAccount, deleteKBID)
	require.NoError(t, err)
	require.NotNil(t, kb, "the knowledge base stays until its rows are removed")
	assert.Equal(t, StateDeleting, kb.Status)
	assert.Equal(t, 1, f.rows("ds-d"))
}

func TestDeletionReaper_ALiveRecordIsLeftAlone(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-1": DataDeletionPolicyDelete})

	require.NoError(t, f.reaper.Run(context.Background()))

	assert.Zero(t, f.backend.removeCalls)
	assert.NotNil(t, f.sourceRecord(t, "ds-1"))
}

// Verifies: ADR-0003:S8. A removal that blocks in the backend does not hold
// the delete requests: the intent is recorded and the request returns.
func TestDeletionReaper_ARequestReturnsWhileARemovalIsBlocked(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-1": DataDeletionPolicyDelete, "ds-2": DataDeletionPolicyDelete})
	ctx := context.Background()
	gate := make(chan struct{})
	f.backend.mu.Lock()
	f.backend.removeGate = gate
	f.backend.mu.Unlock()

	require.NoError(t, f.sources.MarkDeleting(ctx, deleteAccount, "ds-1"))
	done := make(chan error, 1)
	go func() { done <- f.reaper.Run(ctx) }()
	require.Eventually(t, func() bool {
		f.backend.mu.Lock()
		defer f.backend.mu.Unlock()
		return f.backend.removeCalls == 0 && len(f.backend.docs) > 0
	}, 5*time.Second, 5*time.Millisecond)

	require.NoError(t, f.sources.MarkDeleting(ctx, deleteAccount, "ds-2"), "the request path does not wait on the removal")
	assert.Equal(t, 1, f.rows("ds-2"), "no row of the new intent is removed by the request")
	assert.Equal(t, StateDeleting, f.sourceRecord(t, "ds-2").Status)

	close(gate)
	require.NoError(t, <-done)
}

func TestDeletionReaper_ADeleteFinishesWhenTheStoreInstanceIsGone(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-1": DataDeletionPolicyDelete})
	ctx := context.Background()
	f.backend.failRemove = fmt.Errorf("%w: ValidationException", ErrStoreInstanceGone)
	require.NoError(t, f.kbs.MarkDeleting(ctx, deleteAccount, deleteKBID))
	require.NoError(t, f.sources.MarkDeleting(ctx, deleteAccount, "ds-1"))

	require.NoError(t, f.reaper.Run(ctx))
	assert.Nil(t, f.sourceRecord(t, "ds-1"), "no instance means no rows, so the source record goes")
	kb, err := f.kbs.Get(ctx, deleteAccount, deleteKBID)
	require.NoError(t, err)
	assert.Nil(t, kb)
}

// An account termination removes the data source record while a job is
// pending; the job stops without reading or writing anything.
func TestIngest_AJobWhoseDataSourceRecordIsGoneStopsWithoutWriting(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-1": DataDeletionPolicyDelete})
	ctx := context.Background()
	job, err := f.ingest.StartIngest(ctx, deleteAccount, deleteIndexID, testSource(), "ds-1")
	require.NoError(t, err)
	require.NoError(t, f.sources.Delete(ctx, deleteAccount, "ds-1"))

	require.NoError(t, f.ingest.Sweep(ctx))
	got, err := f.jobs.Get(ctx, deleteAccount, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStateStopped, got.State)
	assert.Zero(t, f.embedder.callCount())
	assert.Zero(t, f.backend.replaceDocumentCallCount(deleteAccount, deleteIndexID, ingestPrefix+"a.txt"))
}

func TestDeletionReaper_ADeletingKnowledgeBaseConvergesWithItsUnmarkedSourcesByTheirOwnPolicy(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-del": DataDeletionPolicyDelete, "ds-keep": DataDeletionPolicyRetain})
	ctx := context.Background()
	require.NoError(t, f.kbs.MarkDeleting(ctx, deleteAccount, deleteKBID))
	require.Equal(t, StateReady, f.sourceRecord(t, "ds-del").Status, "only the parent is marked")

	require.NoError(t, f.reaper.Run(ctx))

	assert.Zero(t, f.rows("ds-del"), "a DELETE source loses its rows")
	assert.Equal(t, 1, f.rows("ds-keep"), "a RETAIN source keeps its rows")
	assert.Nil(t, f.sourceRecord(t, "ds-del"))
	assert.Nil(t, f.sourceRecord(t, "ds-keep"))
	got, err := f.kbs.Get(ctx, deleteAccount, deleteKBID)
	require.NoError(t, err)
	assert.Nil(t, got, "the knowledge base record goes once its sources are gone")
}

func TestDeletionReaper_ASourceOfAnotherKnowledgeBaseIsLeftAlone(t *testing.T) {
	t.Parallel()
	f := newDeletionFixture(t, map[string]string{"ds-1": DataDeletionPolicyDelete})
	ctx := context.Background()
	require.NoError(t, f.kbs.Create(ctx, deleteAccount, KBRecord{ID: "kb-other", Name: "other", Status: StateReady, IndexID: deleteIndexID}))
	require.NoError(t, f.sources.Create(ctx, deleteAccount, DataSourceRecord{
		ID: "ds-other", KnowledgeBaseID: "kb-other", Name: "other", Status: StateReady, Source: testSource(), DataDeletionPolicy: DataDeletionPolicyDelete,
	}))
	require.NoError(t, f.kbs.MarkDeleting(ctx, deleteAccount, deleteKBID))

	require.NoError(t, f.reaper.Run(ctx))

	assert.Nil(t, f.sourceRecord(t, "ds-1"))
	require.NotNil(t, f.sourceRecord(t, "ds-other"))
	assert.Equal(t, StateReady, f.sourceRecord(t, "ds-other").Status)
}
