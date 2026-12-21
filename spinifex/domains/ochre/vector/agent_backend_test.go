package vector

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/internal/testkit"
	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	agentAccount = "111111111111"
	agentIndex   = "idx-agent"
	agentRoleArn = "arn:aws:iam::111111111111:role/team/kb-role"
)

// fakeKBAgent records each request and answers from its fields.
type fakeKBAgent struct {
	writes  []rdsinstance.KnowledgeBaseWriteRequest
	removes []rdsinstance.KnowledgeBaseRemoveRequest
	queries []rdsinstance.KnowledgeBaseQueryRequest
	targets []string

	writeErrs   map[int]error // keyed by the 1-based call number
	removeOut   func() (int, bool, error)
	queryOut    []rdsinstance.KnowledgeBaseQueryResult
	queryErr    error
	writeOneErr error
}

var _ KnowledgeBaseAgent = (*fakeKBAgent)(nil)

func (f *fakeKBAgent) WriteKnowledgeBaseChunks(_ context.Context, _, instance string, req rdsinstance.KnowledgeBaseWriteRequest) (int, error) {
	f.writes = append(f.writes, req)
	f.targets = append(f.targets, instance)
	if err := f.writeErrs[len(f.writes)]; err != nil {
		return 0, err
	}
	if f.writeOneErr != nil {
		return 0, f.writeOneErr
	}
	return len(req.Rows), nil
}

func (f *fakeKBAgent) RemoveKnowledgeBaseSource(_ context.Context, _, instance string, req rdsinstance.KnowledgeBaseRemoveRequest) (int, bool, error) {
	f.removes = append(f.removes, req)
	f.targets = append(f.targets, instance)
	if f.removeOut != nil {
		return f.removeOut()
	}
	return 0, false, nil
}

func (f *fakeKBAgent) QueryKnowledgeBase(_ context.Context, _, instance string, req rdsinstance.KnowledgeBaseQueryRequest) ([]rdsinstance.KnowledgeBaseQueryResult, error) {
	f.queries = append(f.queries, req)
	f.targets = append(f.targets, instance)
	return f.queryOut, f.queryErr
}

func (f *fakeKBAgent) calls() int { return len(f.writes) + len(f.removes) + len(f.queries) }

// allowEveryAction is the authorizer of a role whose policy allows everything.
func allowEveryAction(context.Context, string, string, string, string) error { return nil }

func newAgentBackendFixture(t *testing.T, record Record) (VectorBackend, *fakeKBAgent) {
	t.Helper()
	return newAgentBackendWithAuthorizer(t, record, allowEveryAction)
}

func newAgentBackendWithAuthorizer(t *testing.T, record Record, authorize Authorizer) (VectorBackend, *fakeKBAgent) {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	registry := NewRegistry(js)
	now := time.Now().UTC()
	record.CreatedAt, record.UpdatedAt = now, now
	require.NoError(t, registry.Reserve(context.Background(), agentAccount, record))
	agent := &fakeKBAgent{}
	return NewAgentBackend(agent, registry, "us-east-1", authorize), agent
}

func customerRecord() Record {
	return Record{
		ID: agentIndex, Dimension: 3, State: StateReady, RoleArn: agentRoleArn,
		Store: &StoreTarget{
			Instance: "kb-db", Database: "kb", Schema: "public", Table: "chunks",
			PrimaryKeyField: "id", VectorField: "embedding", TextField: "chunks", MetadataField: "metadata",
		},
	}
}

func TestAgentBackend_RequestsNameTheStoreTheRoleAndTheDimension(t *testing.T) {
	t.Parallel()
	backend, agent := newAgentBackendFixture(t, customerRecord())
	ctx := context.Background()

	require.NoError(t, backend.ReplaceDocument(ctx, agentAccount, agentIndex, "ds-1", "docs/a.txt", []VectorRow{
		{Embedding: []float32{1, 2, 3}, Chunk: "alpha", Metadata: map[string]any{"sourceKey": "docs/a.txt"}},
	}))

	require.Len(t, agent.writes, 1)
	got := agent.writes[0]
	assert.Equal(t, "kb-db", agent.targets[0])
	assert.Equal(t, rdsinstance.KnowledgeBaseSchemaRequest{
		RoleName: "kb-role", Database: "kb", Schema: "public", Table: "chunks",
		PrimaryKeyField: "id", VectorField: "embedding", TextField: "chunks", MetadataField: "metadata", Dimension: 3,
	}, got.KnowledgeBaseSchemaRequest)
	assert.Equal(t, "ds-1", got.DataSourceID)
	assert.Equal(t, "docs/a.txt", got.ObjectKey)
	assert.True(t, got.Replace)
	require.Len(t, got.Rows, 1)
	assert.Equal(t, "alpha", got.Rows[0].Text)
	assert.Equal(t, []float32{1, 2, 3}, got.Rows[0].Vector)
	assert.NotEmpty(t, got.Rows[0].PK)
}

func TestAgentBackend_AnObjectWithNoRowsStillRemovesItsEarlierRows(t *testing.T) {
	t.Parallel()
	backend, agent := newAgentBackendFixture(t, customerRecord())

	require.NoError(t, backend.ReplaceDocument(context.Background(), agentAccount, agentIndex, "ds-1", "docs/a.txt", nil))

	require.Len(t, agent.writes, 1)
	assert.True(t, agent.writes[0].Replace)
	assert.Empty(t, agent.writes[0].Rows)
}

func TestAgentBackend_ALargeWriteSplitsAndAFailedBatchFailsTheWrite(t *testing.T) {
	t.Parallel()
	backend, agent := newAgentBackendFixture(t, customerRecord())
	big := strings.Repeat("x", 300*1024)
	rows := []VectorRow{
		{Embedding: []float32{1, 2, 3}, Chunk: big}, {Embedding: []float32{1, 2, 3}, Chunk: big}, {Embedding: []float32{1, 2, 3}, Chunk: big},
	}
	failure := errors.New("rds: the agent did not answer in time")
	agent.writeErrs = map[int]error{2: failure}

	err := backend.ReplaceDocument(context.Background(), agentAccount, agentIndex, "ds-1", "docs/a.txt", rows)

	require.ErrorIs(t, err, failure)
	require.Len(t, agent.writes, 2, "no batch after the failed one is sent")
	assert.True(t, agent.writes[0].Replace)
	assert.False(t, agent.writes[1].Replace, "only the first batch removes the earlier rows")
}

func TestAgentBackend_ALargeWriteSendsEveryRowOnce(t *testing.T) {
	t.Parallel()
	backend, agent := newAgentBackendFixture(t, customerRecord())
	big := strings.Repeat("x", 300*1024)
	rows := make([]VectorRow, 3)
	for i := range rows {
		rows[i] = VectorRow{Embedding: []float32{1, 2, 3}, Chunk: fmt.Sprintf("%d%s", i, big)}
	}

	require.NoError(t, backend.ReplaceDocument(context.Background(), agentAccount, agentIndex, "ds-1", "docs/a.txt", rows))

	require.Greater(t, len(agent.writes), 1)
	total := 0
	for _, w := range agent.writes {
		total += len(w.Rows)
	}
	assert.Equal(t, 3, total)
}

func TestAgentBackend_RefusesAnIndexWithNoStoreOrNoRoleAndSendsNothing(t *testing.T) {
	t.Parallel()
	noStore := customerRecord()
	noStore.Store = nil
	noRole := customerRecord()
	noRole.RoleArn = ""
	for name, record := range map[string]Record{"no store": noStore, "no role": noRole} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			backend, agent := newAgentBackendFixture(t, record)
			ctx := context.Background()

			require.Error(t, backend.ReplaceDocument(ctx, agentAccount, agentIndex, "ds-1", "k", nil))
			_, _, err := backend.RemoveDataSource(ctx, agentAccount, agentIndex, "ds-1", 10)
			require.Error(t, err)
			_, err = backend.Query(ctx, agentAccount, agentIndex, []float32{1, 2, 3}, 5, nil)
			require.Error(t, err)
			assert.Zero(t, agent.calls())

			exists, err := backend.IndexExists(ctx, agentAccount, agentIndex)
			require.NoError(t, err)
			assert.False(t, exists)
		})
	}
}

func TestAgentBackend_AnUnknownIndexIsNotFound(t *testing.T) {
	t.Parallel()
	backend, agent := newAgentBackendFixture(t, customerRecord())

	_, err := backend.Query(context.Background(), agentAccount, "missing", []float32{1, 2, 3}, 5, nil)

	require.ErrorIs(t, err, ErrIndexNotFound)
	assert.Zero(t, agent.calls())
}

func TestAgentBackend_SetupAndDropNeverReachTheCustomerDatabase(t *testing.T) {
	t.Parallel()
	backend, agent := newAgentBackendFixture(t, customerRecord())
	ctx := context.Background()

	require.NoError(t, backend.Init(ctx))
	require.NoError(t, backend.EnsureAccount(ctx, agentAccount))
	require.NoError(t, backend.CreateIndex(ctx, agentAccount, IndexSpec{ID: agentIndex, Dimension: 3}))
	require.NoError(t, backend.DropIndex(ctx, agentAccount, agentIndex))
	exists, err := backend.IndexExists(ctx, agentAccount, agentIndex)
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Zero(t, agent.calls())
}

func TestAgentBackend_RemoveDataSourcePassesTheBatchAndReturnsWhatTheAgentSaid(t *testing.T) {
	t.Parallel()
	backend, agent := newAgentBackendFixture(t, customerRecord())
	agent.removeOut = func() (int, bool, error) { return 7, true, nil }

	removed, more, err := backend.RemoveDataSource(context.Background(), agentAccount, agentIndex, "ds-1", 7)

	require.NoError(t, err)
	assert.Equal(t, 7, removed)
	assert.True(t, more)
	require.Len(t, agent.removes, 1)
	assert.Equal(t, "ds-1", agent.removes[0].DataSourceID)
	assert.Equal(t, 7, agent.removes[0].BatchLimit)
	assert.Equal(t, "kb-role", agent.removes[0].RoleName)
}

func TestAgentBackend_QueryMapsResultsAndClampsK(t *testing.T) {
	t.Parallel()
	backend, agent := newAgentBackendFixture(t, customerRecord())
	agent.queryOut = []rdsinstance.KnowledgeBaseQueryResult{
		{Chunk: "alpha", Metadata: map[string]any{"page": float64(2)}, SourceKey: "docs/a.txt", Score: 0.75},
	}

	results, err := backend.Query(context.Background(), agentAccount, agentIndex, []float32{1, 2, 3}, 100000, nil)

	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, QueryResult{Chunk: "alpha", Metadata: map[string]any{"page": float64(2)}, SourceKey: "docs/a.txt", Score: 0.75}, results[0])
	require.Len(t, agent.queries, 1)
	assert.Equal(t, maxQueryK, agent.queries[0].NumberOfResults)
	assert.Nil(t, agent.queries[0].Filter)

	_, err = backend.Query(context.Background(), agentAccount, agentIndex, []float32{1, 2, 3}, 0, nil)
	require.NoError(t, err)
	assert.Equal(t, defaultQueryK, agent.queries[1].NumberOfResults)
}

func TestAgentBackend_QueryMapsEveryFilterOperator(t *testing.T) {
	t.Parallel()
	cases := map[string]*Filter{
		string(FilterEquals):             Equals("k", "v"),
		string(FilterNotEquals):          NotEquals("k", "v"),
		string(FilterGreaterThan):        GreaterThan("k", 3),
		string(FilterGreaterThanOrEqual): GreaterThanOrEquals("k", 3),
		string(FilterLessThan):           LessThan("k", 3),
		string(FilterLessThanOrEqual):    LessThanOrEquals("k", 3),
		string(FilterIn):                 In("k", []string{"a", "b"}),
		string(FilterNotIn):              NotIn("k", []string{"a"}),
		string(FilterStartsWith):         StartsWith("k", "pre"),
		string(FilterStringContains):     StringContains("k", "sub"),
		string(FilterListContains):       ListContains("k", "x"),
		string(FilterAndAll):             AndAll(Equals("a", "1"), Equals("b", "2")),
		string(FilterOrAll):              OrAll(Equals("a", "1"), Equals("b", "2")),
	}
	for op, filter := range cases {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			backend, agent := newAgentBackendFixture(t, customerRecord())

			_, err := backend.Query(context.Background(), agentAccount, agentIndex, []float32{1, 2, 3}, 5, filter)

			require.NoError(t, err)
			require.Len(t, agent.queries, 1)
			require.NotNil(t, agent.queries[0].Filter)
			assert.Equal(t, op, agent.queries[0].Filter.Op)
			assert.Len(t, agent.queries[0].Filter.Children, len(filter.Children))
			if op == "in" {
				assert.Equal(t, []any{"a", "b"}, agent.queries[0].Filter.Value, "a string list becomes a list of values")
			}
		})
	}
}

func TestAgentBackend_AFilterOverTheLimitsIsAValidationErrorAndSendsNothing(t *testing.T) {
	t.Parallel()
	backend, agent := newAgentBackendFixture(t, customerRecord())
	deep := Equals("k", "v")
	for range rdsinstance.MaxKBFilterDepth + 1 {
		deep = AndAll(deep)
	}

	_, err := backend.Query(context.Background(), agentAccount, agentIndex, []float32{1, 2, 3}, 5, deep)

	require.Error(t, err)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException), "got %v", err)
	assert.Zero(t, agent.calls())
}

func TestAgentBackend_MapsWhatTheCustomerCanFixAndPassesTheRest(t *testing.T) {
	t.Parallel()
	outage := errors.New("rds: the agent did not answer in time")
	for _, tc := range []struct {
		name  string
		err   error
		fixed bool
	}{
		{"reply too large", fmt.Errorf("%w: 900000 bytes", rdsinstance.ErrKBReplyTooLarge), true},
		{"contract", rdsinstance.ErrKnowledgeBaseContractUnsupported, true},
		{"role missing", fmt.Errorf("%w: kb-role", rdsinstance.ErrKBRoleMissing), true},
		{"role refused", rdsinstance.ErrKBRoleRefused, true},
		{"database missing", rdsinstance.ErrKBDatabaseMissing, true},
		{"table missing", fmt.Errorf("%w: chunks", rdsinstance.ErrKBTableMissing), true},
		{"column missing", rdsinstance.ErrKBColumnMissing, true},
		{"dimension", rdsinstance.ErrKBDimensionMismatch, true},
		{"type", rdsinstance.ErrKBTypeMismatch, true},
		{"instance gone", errors.New(awserrors.ErrorDBInstanceNotFound), true},
		{"outage", outage, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend, agent := newAgentBackendFixture(t, customerRecord())
			agent.queryErr = tc.err
			agent.writeOneErr = tc.err
			agent.removeOut = func() (int, bool, error) { return 0, false, tc.err }
			ctx := context.Background()

			_, queryErr := backend.Query(ctx, agentAccount, agentIndex, []float32{1, 2, 3}, 5, nil)
			writeErr := backend.ReplaceDocument(ctx, agentAccount, agentIndex, "ds-1", "k", nil)
			_, _, removeErr := backend.RemoveDataSource(ctx, agentAccount, agentIndex, "ds-1", 5)

			for _, err := range []error{queryErr, writeErr, removeErr} {
				require.Error(t, err)
				if tc.fixed {
					assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorValidationException), "got %v", err)
				} else {
					assert.Equal(t, outage, err, "an outage is not a validation failure")
				}
			}
		})
	}
}
