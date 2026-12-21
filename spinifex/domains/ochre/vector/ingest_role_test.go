package vector

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	roleIndex = "idx-role"
	roleArn   = "arn:aws:iam::111111111111:role/kb-role"
)

// countingStore records each call and can deny listing or reads.
type countingStore struct {
	objectstore.ObjectStore

	mu       sync.Mutex
	lists    int
	gets     int
	denyList error
	denyGet  error
}

func (c *countingStore) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	c.mu.Lock()
	c.lists++
	c.mu.Unlock()
	if c.denyList != nil {
		return nil, c.denyList
	}
	return c.ObjectStore.ListObjectsV2(ctx, in)
}

func (c *countingStore) GetObject(ctx context.Context, in *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	c.mu.Lock()
	c.gets++
	c.mu.Unlock()
	if c.denyGet != nil {
		return nil, c.denyGet
	}
	return c.ObjectStore.GetObject(ctx, in)
}

func (c *countingStore) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lists + c.gets
}

// roleSetup is an ingest service whose jobs read as the execution role: the
// role's store holds the documents and counts the calls it receives.
type roleSetup struct {
	svc       *IngestService
	backend   *fakeBackend
	role      *countingStore
	embedder  *stubEmbedder
	factory   func(ctx context.Context, accountID, role, session string) (objectstore.ObjectStore, time.Time, error)
	sessions  []string
	factories int
}

func newRoleSetup(t *testing.T, documents ...string) *roleSetup {
	t.Helper()
	svc, registry, backend, _, embedder := newIngestTestSetup(t)
	now := time.Now().UTC()
	require.NoError(t, registry.Reserve(context.Background(), ingestAccountA, Record{
		ID: roleIndex, Dimension: 2, EmbeddingModel: "stub-embed", State: StateReady, RoleArn: roleArn, CreatedAt: now, UpdatedAt: now,
	}))
	roleMem := objectstore.NewMemoryObjectStore()
	for _, key := range documents {
		putObject(t, roleMem, key, "role copy of "+key)
	}
	setup := &roleSetup{svc: svc, backend: backend, embedder: embedder, role: &countingStore{ObjectStore: roleMem}}
	setup.factory = func(_ context.Context, accountID, role, session string) (objectstore.ObjectStore, time.Time, error) {
		setup.factories++
		setup.sessions = append(setup.sessions, session)
		assert.Equal(t, ingestAccountA, accountID)
		assert.Equal(t, roleArn, role)
		return setup.role, time.Now().Add(time.Hour), nil
	}
	svc.StoreFor = func(ctx context.Context, accountID, role, session string) (objectstore.ObjectStore, time.Time, error) {
		return setup.factory(ctx, accountID, role, session)
	}
	return setup
}

func (r *roleSetup) run(t *testing.T) (*JobRecord, error) {
	t.Helper()
	ctx := context.Background()
	job, err := r.svc.StartIngest(ctx, ingestAccountA, roleIndex, testSource(), "ds-1")
	require.NoError(t, err)
	runErr := r.svc.RunJob(ctx, *job)
	got, err := r.svc.Jobs.Get(ctx, ingestAccountA, job.ID)
	require.NoError(t, err)
	return got, runErr
}

func TestRunJob_ReadsAsTheExecutionRole(t *testing.T) {
	t.Parallel()
	key := ingestPrefix + "doc.txt"
	r := newRoleSetup(t, key)

	job, err := r.run(t)

	require.NoError(t, err)
	assert.Equal(t, JobStateReady, job.State)
	assert.Positive(t, r.role.lists)
	assert.Positive(t, r.role.gets)
	rows := r.backend.dataSourceRows(ingestAccountA, roleIndex, "ds-1", key)
	require.NotEmpty(t, rows)
	assert.Contains(t, rows[0].Chunk, "role copy")
	assert.Equal(t, []string{job.ID}, r.sessions, "the session is named for the job")
}

func TestRunJob_ARoleThatCannotReadFailsTheJobWithZeroRows(t *testing.T) {
	t.Parallel()
	accessDenied := errors.New("AccessDenied: not authorized to perform s3:GetObject")
	keys := []string{ingestPrefix + "a.txt", ingestPrefix + "b.txt"}
	r := newRoleSetup(t, keys...)
	r.role.denyGet = accessDenied

	job, err := r.run(t)

	require.Error(t, err)
	assert.Equal(t, JobStateFailed, job.State)
	assert.Zero(t, job.DocumentsDone)
	for _, key := range keys {
		assert.Zero(t, r.backend.replaceDocumentCallCount(ingestAccountA, roleIndex, key), "no rows written for %s", key)
		assert.Empty(t, r.backend.dataSourceRows(ingestAccountA, roleIndex, "ds-1", key))
	}
}

func TestRunJob_ARoleThatCannotListFailsTheJobBeforeAnyRead(t *testing.T) {
	t.Parallel()
	r := newRoleSetup(t, ingestPrefix+"a.txt")
	r.role.denyList = errors.New("AccessDenied: not authorized to perform s3:ListBucket")

	job, err := r.run(t)

	require.Error(t, err)
	assert.Equal(t, JobStateFailed, job.State)
	assert.Zero(t, r.role.gets)
	assert.Zero(t, r.backend.replaceDocumentCallCount(ingestAccountA, roleIndex, ingestPrefix+"a.txt"))
}

func TestRunJob_OneDeniedDocumentFailsOnlyThatDocument(t *testing.T) {
	t.Parallel()
	good, bad := ingestPrefix+"good.txt", ingestPrefix+"bad.txt"
	r := newRoleSetup(t, good, bad)
	r.role.ObjectStore = &denyKeyStore{ObjectStore: r.role.ObjectStore, key: bad}

	job, err := r.run(t)

	require.NoError(t, err)
	assert.Equal(t, 1, job.DocumentsDone)
	require.Len(t, job.FailedDocuments, 1)
	assert.Equal(t, bad, job.FailedDocuments[0].SourceKey)
	assert.NotEmpty(t, r.backend.dataSourceRows(ingestAccountA, roleIndex, "ds-1", good))
	assert.Empty(t, r.backend.dataSourceRows(ingestAccountA, roleIndex, "ds-1", bad))
}

// denyKeyStore denies reads of one key.
type denyKeyStore struct {
	objectstore.ObjectStore

	key string
}

func (d *denyKeyStore) GetObject(ctx context.Context, in *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	if aws.StringValue(in.Key) == d.key {
		return nil, errors.New("AccessDenied")
	}
	return d.ObjectStore.GetObject(ctx, in)
}

func TestRunJob_AFactoryErrorFailsClosedWithoutTheCredentialInTheError(t *testing.T) {
	t.Parallel()
	r := newRoleSetup(t, ingestPrefix+"a.txt")
	r.svc.StoreFor = func(context.Context, string, string, string) (objectstore.ObjectStore, time.Time, error) {
		return nil, time.Time{}, errors.New("AccessDenied")
	}

	job, err := r.run(t)

	require.Error(t, err)
	assert.Equal(t, JobStateFailed, job.State)
	assert.Zero(t, r.role.calls())
	assert.Zero(t, r.backend.replaceDocumentCallCount(ingestAccountA, roleIndex, ingestPrefix+"a.txt"))
}

func TestRunJob_AnIndexWithNoRoleFailsClosed(t *testing.T) {
	t.Parallel()
	svc, registry, backend, platform, _ := newIngestTestSetup(t)
	putObject(t, platform, ingestPrefix+"a.txt", "text")
	now := time.Now().UTC()
	require.NoError(t, registry.Reserve(context.Background(), ingestAccountA, Record{
		ID: "idx-norole", Dimension: 2, EmbeddingModel: "stub-embed", State: StateReady, CreatedAt: now, UpdatedAt: now,
	}))
	svc.StoreFor = func(context.Context, string, string, string) (objectstore.ObjectStore, time.Time, error) {
		t.Fatal("no role to assume")
		return nil, time.Time{}, nil
	}
	ctx := context.Background()
	job, err := svc.StartIngest(ctx, ingestAccountA, "idx-norole", testSource(), "ds-1")
	require.NoError(t, err)

	require.Error(t, svc.RunJob(ctx, *job))

	got, err := svc.Jobs.Get(ctx, ingestAccountA, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStateFailed, got.State)
	assert.Zero(t, backend.replaceDocumentCallCount(ingestAccountA, "idx-one", ingestPrefix+"a.txt"))
}

// The 900 s credentials of a long job are renewed before a document when fewer
// than 120 s remain, and not before.
func TestRunJob_RenewsCredentialsBeforeADocumentNearExpiry(t *testing.T) {
	t.Parallel()
	keys := []string{ingestPrefix + "a.txt", ingestPrefix + "b.txt", ingestPrefix + "c.txt"}
	r := newRoleSetup(t, keys...)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r.svc.Now = func() time.Time { return clock }
	var issued []time.Time
	r.svc.StoreFor = func(context.Context, string, string, string) (objectstore.ObjectStore, time.Time, error) {
		expiry := clock.Add(300 * time.Second)
		issued = append(issued, expiry)
		return r.role, expiry, nil
	}
	// The first document's embed call runs with 300 s left; 200 s later 100 s
	// remain, under the 120 s margin.
	r.embedder.beforeEmbed = func(call int) {
		if call == 1 {
			clock = clock.Add(200 * time.Second)
		}
	}

	job, err := r.run(t)

	require.NoError(t, err)
	assert.Equal(t, 3, job.DocumentsDone)
	assert.Len(t, issued, 2, "one session to start, one renewal before the second document, none before the third")
}

func TestRunJob_ARenewalFailureFailsTheJobAndSkipsLaterDocuments(t *testing.T) {
	t.Parallel()
	keys := []string{ingestPrefix + "a.txt", ingestPrefix + "b.txt"}
	r := newRoleSetup(t, keys...)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r.svc.Now = func() time.Time { return clock }
	calls := 0
	r.svc.StoreFor = func(context.Context, string, string, string) (objectstore.ObjectStore, time.Time, error) {
		calls++
		if calls > 1 {
			return nil, time.Time{}, errors.New("AccessDenied")
		}
		return r.role, clock.Add(300 * time.Second), nil
	}
	r.embedder.beforeEmbed = func(call int) {
		if call == 1 {
			clock = clock.Add(250 * time.Second)
		}
	}

	job, err := r.run(t)

	require.Error(t, err)
	assert.Equal(t, JobStateFailed, job.State)
	assert.Equal(t, 1, job.DocumentsDone)
}

func TestIngestSessionName(t *testing.T) {
	t.Parallel()
	valid := "0a1b2c3d-1111-2222-3333-444455556666"
	assert.Equal(t, valid, ingestSessionName(valid), "a job ID that fits is the session name")

	for _, id := range []string{"job with spaces", "j", strings.Repeat("a", 90), "-leading", "über-job"} {
		name := ingestSessionName(id)
		assert.True(t, sessionNameRegex.MatchString(name), "%q became %q", id, name)
		assert.True(t, strings.HasPrefix(name, "ingest-"), "%q became %q", id, name)
		assert.LessOrEqual(t, len(name), 63)
	}
}

func TestRunJob_ANilStoreFactoryFailsTheJobWithZeroRows(t *testing.T) {
	t.Parallel()
	svc, _, backend, mem, _ := newIngestTestSetup(t)
	putObject(t, mem, ingestPrefix+"a.txt", "text")
	svc.StoreFor = nil
	ctx := context.Background()
	job, err := svc.StartIngest(ctx, ingestAccountA, "idx-one", testSource(), "ds-1")
	require.NoError(t, err)

	require.Error(t, svc.RunJob(ctx, *job))

	got, err := svc.Jobs.Get(ctx, ingestAccountA, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobStateFailed, got.State)
	assert.Zero(t, backend.replaceDocumentCallCount(ingestAccountA, "idx-one", ingestPrefix+"a.txt"))
}
