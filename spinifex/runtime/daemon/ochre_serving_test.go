// Exercises unexported ochre daemon wiring with no exported surface to
// drive it through.
//
//test:in-package
package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	rdsv1 "github.com/mulgadc/spinifex/contracts/rds/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ochrevector "github.com/mulgadc/spinifex/spinifex/domains/ochre/vector"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/roles/awsgw/policyauth"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	servingAccount = "111111111111"
	servingIndex   = "idx-serving"
	servingRoleArn = "arn:aws:iam::111111111111:role/kb-role"
)

// servingAgent answers every store operation and records the queries it gets.
type servingAgent struct {
	queries int
	removes atomic.Int32
}

var _ ochrevector.KnowledgeBaseAgent = (*servingAgent)(nil)

func (a *servingAgent) WriteKnowledgeBaseChunks(context.Context, string, string, rdsv1.KnowledgeBaseWriteRequest) (int, error) {
	return 0, nil
}

func (a *servingAgent) RemoveKnowledgeBaseSource(context.Context, string, string, rdsv1.KnowledgeBaseRemoveRequest) (int, bool, error) {
	a.removes.Add(1)
	return 0, false, nil
}

func (a *servingAgent) QueryKnowledgeBase(context.Context, string, string, rdsv1.KnowledgeBaseQueryRequest) ([]rdsv1.KnowledgeBaseQueryResult, error) {
	a.queries++
	return []rdsv1.KnowledgeBaseQueryResult{{Chunk: "from the customer table", SourceKey: "docs/a.txt", Score: 0.9}}, nil
}

func reserveServingIndex(t *testing.T, registry *ochrevector.Registry) {
	t.Helper()
	now := time.Now().UTC()
	require.NoError(t, registry.Reserve(context.Background(), servingAccount, ochrevector.Record{
		ID: servingIndex, Dimension: 2, EmbeddingModel: "stub-embed", State: ochrevector.StateCreating, RoleArn: servingRoleArn,
		Store: &ochrevector.StoreTarget{
			Instance: "kb-db", Database: "kb", Schema: "public", Table: "chunks",
			PrimaryKeyField: "id", VectorField: "embedding", TextField: "chunks", MetadataField: "metadata",
		},
		CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, registry.SetState(context.Background(), servingAccount, servingIndex, ochrevector.StateReady))
}

func allowServingActions(context.Context, string, string, string, string) error { return nil }

func TestNewOchreServing_ServesFromTheCustomerTable(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	registry := ochrevector.NewRegistry(js)
	reserveServingIndex(t, registry)
	agent := &servingAgent{}

	serving := newOchreServing(ochreServingDeps{
		JS: js, Registry: registry, Jobs: ochrevector.NewJobStore(js), Agent: agent, Region: "us-east-1",
		Authorizer: allowServingActions,
	})

	results, err := serving.backend.Query(context.Background(), servingAccount, servingIndex, []float32{1, 2}, 3, nil)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "from the customer table", results[0].Chunk)
	assert.Equal(t, 1, agent.queries, "the query went to the customer's agent")
}

func TestNewOchreServing_ANilAuthorizerDeniesTheQuery(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	registry := ochrevector.NewRegistry(js)
	reserveServingIndex(t, registry)
	agent := &servingAgent{}

	serving := newOchreServing(ochreServingDeps{
		JS: js, Registry: registry, Jobs: ochrevector.NewJobStore(js), Agent: agent, Region: "us-east-1",
	})

	_, err := serving.backend.Query(context.Background(), servingAccount, servingIndex, []float32{1, 2}, 3, nil)
	require.Error(t, err)
	assert.Zero(t, agent.queries)
}

func TestNewOchreServing_ANilStoreFactoryFailsTheIngestJob(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	registry := ochrevector.NewRegistry(js)
	reserveServingIndex(t, registry)
	serving := newOchreServing(ochreServingDeps{
		JS: js, Registry: registry, Jobs: ochrevector.NewJobStore(js), Agent: &servingAgent{}, Region: "us-east-1",
		Authorizer: allowServingActions,
	})
	ctx := context.Background()
	source := ochrevector.SourceSpec{Bucket: "docs", Prefix: "kb/", ChunkSize: 100, ChunkOverlap: 10, EmbeddingModel: "stub-embed", Dimension: 2}
	job, err := serving.ingest.StartIngest(ctx, servingAccount, servingIndex, source, "ds-1")
	require.NoError(t, err)

	require.Error(t, serving.ingest.RunJob(ctx, *job))

	got, err := serving.ingest.Jobs.Get(ctx, servingAccount, job.ID)
	require.NoError(t, err)
	assert.Equal(t, ochrevector.JobStateFailed, got.State)
}

func TestNewOchreServing_AFactoryErrorFailsTheIngestJobClosed(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	registry := ochrevector.NewRegistry(js)
	reserveServingIndex(t, registry)
	serving := newOchreServing(ochreServingDeps{
		JS: js, Registry: registry, Jobs: ochrevector.NewJobStore(js), Agent: &servingAgent{}, Region: "us-east-1",
		StoreFactory: failClosedStoreFactory(context.DeadlineExceeded), Authorizer: allowServingActions,
	})
	ctx := context.Background()
	source := ochrevector.SourceSpec{Bucket: "docs", Prefix: "kb/", ChunkSize: 100, ChunkOverlap: 10, EmbeddingModel: "stub-embed", Dimension: 2}
	job, err := serving.ingest.StartIngest(ctx, servingAccount, servingIndex, source, "ds-1")
	require.NoError(t, err)

	require.Error(t, serving.ingest.RunJob(ctx, *job))

	got, err := serving.ingest.Jobs.Get(ctx, servingAccount, job.ID)
	require.NoError(t, err)
	assert.Equal(t, ochrevector.JobStateFailed, got.State)
}

// Start-up registers every vector subject; a knowledge base operation does
// not wait on any platform store.
func TestStartOchreVector_RegistersTheVectorSubjects(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "master.key"), make([]byte, 32), 0o600))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := &config.Config{}
	cfg.Region = "us-east-1"
	d := &Daemon{
		config: cfg, configPath: filepath.Join(dir, "spinifex.toml"), natsConn: nc, ctx: ctx, node: "node-1",
		natsSubscriptions: map[string]*nats.Subscription{},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.startOchreVector()
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("start-up is blocked")
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	for _, subject := range []string{
		ochrevector.SubjectCreateIndex, ochrevector.SubjectDeleteIndex, ochrevector.SubjectListIndexes, ochrevector.SubjectIngest,
		ochrevector.SubjectDescribeJob, ochrevector.SubjectQuery, ochrevector.SubjectListJobs, ochrevector.SubjectStopJob,
	} {
		assert.Contains(t, d.natsSubscriptions, subject)
	}
	assert.NotNil(t, d.ochreVectorService)
}

// A delete recorded after start-up is finished by the scheduler's own tick,
// through the customer's agent.
func TestRunOchreIngestScheduler_FinishesADeleteOnItsTick(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	registry := ochrevector.NewRegistry(js)
	reserveServingIndex(t, registry)
	kbs, sources := ochrevector.NewKBStore(js), ochrevector.NewDataSourceStore(js)
	agent := &servingAgent{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	serving := newOchreServing(ochreServingDeps{
		JS: js, Registry: registry, Jobs: ochrevector.NewJobStore(js), KBs: kbs, DataSources: sources,
		Agent: agent, Region: "us-east-1", Authorizer: allowServingActions,
	})
	require.NoError(t, kbs.Create(ctx, servingAccount, ochrevector.KBRecord{ID: "kb-1", IndexID: servingIndex, Status: ochrevector.StateReady}))
	require.NoError(t, sources.Create(ctx, servingAccount, ochrevector.DataSourceRecord{
		ID: "ds-1", KnowledgeBaseID: "kb-1", Status: ochrevector.StateReady, DataDeletionPolicy: ochrevector.DataDeletionPolicyDelete,
	}))

	d := &Daemon{ctx: ctx}
	go d.runOchreIngestScheduler(serving.ingest, serving.reaper, 10*time.Millisecond)

	require.NoError(t, sources.MarkDeleting(ctx, servingAccount, "ds-1"))
	require.Eventually(t, func() bool {
		rec, err := sources.Get(ctx, servingAccount, "ds-1")
		return err == nil && rec == nil
	}, 10*time.Second, 20*time.Millisecond)
	assert.Positive(t, agent.removes.Load(), "the rows were removed through the customer's agent")
}

func TestNewOchreServing_ARoleBedrockCanNoLongerAssumeDeniesTheQuery(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	registry := ochrevector.NewRegistry(js)
	reserveServingIndex(t, registry)
	agent := &servingAgent{}
	assumer := &fakeAssumer{err: errors.New("AccessDenied")}

	serving := newOchreServing(ochreServingDeps{
		JS: js, Registry: registry, Jobs: ochrevector.NewJobStore(js), Agent: agent, Region: "us-east-1",
		Authorizer: policyauth.New(nil).AssumingRoleAuthorizer(assumer),
	})

	_, err := serving.backend.Query(context.Background(), servingAccount, servingIndex, []float32{1, 2}, 3, nil)

	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorAccessDeniedException), "got %v", err)
	assert.Equal(t, servingRoleArn, assumer.got.RoleARN, "the role was assumed before anything was sent")
	assert.Zero(t, agent.queries, "a refused role never reaches the agent")
}
