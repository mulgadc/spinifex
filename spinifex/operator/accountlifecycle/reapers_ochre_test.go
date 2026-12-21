package accountlifecycle

//test:in-package — the reaper kinds are unexported and the stage runner is
// the engine's own, so the run goes through the engine.

import (
	"context"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	ochreTermAccount  = "111111111111"
	ochreOtherAccount = "222222222222"
)

type ochreRecords struct {
	registry *ochrevector.Registry
	kbs      *ochrevector.KBStore
	sources  *ochrevector.DataSourceStore
	jobs     *ochrevector.JobStore
}

func seedOchreAccount(t *testing.T, js jetstream.JetStream, r ochreRecords, account string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	require.NoError(t, r.registry.Reserve(ctx, account, ochrevector.Record{ID: "idx-1", Dimension: 2, State: ochrevector.StateReady, CreatedAt: now, UpdatedAt: now}))
	require.NoError(t, r.kbs.Create(ctx, account, ochrevector.KBRecord{ID: "kb-1", IndexID: "idx-1", Status: ochrevector.StateReady}))
	for _, id := range []string{"ds-1", "ds-2"} {
		require.NoError(t, r.sources.Create(ctx, account, ochrevector.DataSourceRecord{ID: id, KnowledgeBaseID: "kb-1", Status: ochrevector.StateReady}))
	}
	require.NoError(t, r.jobs.Reserve(ctx, account, ochrevector.JobRecord{ID: "job-1", IndexID: "idx-1", DataSourceID: "ds-1", State: ochrevector.JobStatePending, CreatedAt: now, UpdatedAt: now}))
}

func (r ochreRecords) count(t *testing.T, account string) int {
	t.Helper()
	ctx := context.Background()
	idx, err := r.registry.List(ctx, account)
	require.NoError(t, err)
	kbs, err := r.kbs.List(ctx, account)
	require.NoError(t, err)
	sources, err := r.sources.List(ctx, account)
	require.NoError(t, err)
	jobs, err := r.jobs.List(ctx, account)
	require.NoError(t, err)
	return len(idx) + len(kbs) + len(sources) + len(jobs)
}

// The reapers hold no agent and no vector backend, so a termination run cannot
// reach a customer's instance or remove a row.
func TestOchreReapersRemoveOnlyTheTerminatedAccountsRecords(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	r := ochreRecords{
		registry: ochrevector.NewRegistry(js), kbs: ochrevector.NewKBStore(js),
		sources: ochrevector.NewDataSourceStore(js), jobs: ochrevector.NewJobStore(js),
	}
	seedOchreAccount(t, js, r, ochreTermAccount)
	seedOchreAccount(t, js, r, ochreOtherAccount)
	require.Equal(t, 5, r.count(t, ochreTermAccount))

	engine := NewEngine(nil, OchreReapers(js)...)
	engine.Timeouts = Timeouts{StageDrain: 5 * time.Second, DrainPoll: 10 * time.Millisecond}

	result, err := engine.runStage(t.Context(), StagePlatform, Request{AccountID: ochreTermAccount})
	require.NoError(t, err)
	assert.Empty(t, result.Stuck)
	assert.Len(t, result.Deleted, 5)
	assert.Zero(t, r.count(t, ochreTermAccount))
	assert.Equal(t, 5, r.count(t, ochreOtherAccount), "another account keeps its records")

	again, err := engine.runStage(t.Context(), StagePlatform, Request{AccountID: ochreTermAccount})
	require.NoError(t, err)
	assert.Empty(t, again.Deleted)
	assert.Empty(t, again.Stuck)
}
