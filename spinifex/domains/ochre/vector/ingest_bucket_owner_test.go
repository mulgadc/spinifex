// Reuses the in-package ingest test doubles (fake backend, stub embedder),
// which have no exported surface.
//
//test:in-package
package vector

import (
	"context"
	"crypto/tls"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	testpredastore "github.com/mulgadc/spinifex/tests/fixtures/predastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fixtureStore opens the predastore fixture with its credentials. They can
// read every bucket, as the platform key in the daemon can.
func fixtureStore(t *testing.T) *objectstore.S3ObjectStore {
	t.Helper()
	fx := testpredastore.Start(t)
	sess := session.Must(session.NewSession(&aws.Config{
		Region:           aws.String(fx.Region),
		Endpoint:         aws.String("https://" + fx.Host),
		Credentials:      credentials.NewStaticCredentials(fx.AccessKey, fx.SecretKey, ""),
		S3ForcePathStyle: aws.Bool(true),
		HTTPClient: &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed cert of the localhost-only fixture
		}},
	}))
	return objectstore.NewS3ObjectStore(s3.New(sess))
}

// putOwnedSource writes one text object into a new bucket that the fixture
// account owns, and returns a source spec that names it.
func putOwnedSource(t *testing.T, store *objectstore.S3ObjectStore, bucket, body string) SourceSpec {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.EnsureBucket(ctx, bucket))
	_, err := store.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(ingestPrefix + "plan.txt"),
		Body:   strings.NewReader(body),
	})
	require.NoError(t, err)
	src := testSource()
	src.Bucket = bucket
	return src
}

func reserveIndex(t *testing.T, registry *Registry, accountID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	require.NoError(t, registry.Reserve(ctx, accountID, Record{
		ID: "idx-one", Dimension: 2, EmbeddingModel: "stub-embed", State: StateCreating, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, registry.SetState(ctx, accountID, "idx-one", StateReady))
}

// An ingestion job reads its source with the platform key, so the store must
// refuse a bucket that the job account does not own.
func TestRunJob_FixtureRefusesBucketOfAnotherAccount(t *testing.T) {
	t.Parallel()
	svc, _, backend, _, embedder := newIngestTestSetup(t)
	store := fixtureStore(t)
	svc.Store = store
	require.NotEqual(t, testpredastore.AccountID, ingestAccountA)
	src := putOwnedSource(t, store, "ochre-owner-other", "CANARY text of another account")
	ctx := context.Background()

	job, err := svc.StartIngest(ctx, ingestAccountA, "idx-one", src, "")
	require.NoError(t, err)
	require.ErrorContains(t, svc.RunJob(ctx, *job), "AccessDenied")

	got, err := svc.Jobs.Get(ctx, ingestAccountA, job.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, JobStateFailed, got.State)
	assert.Zero(t, got.DocumentsDone)
	assert.Zero(t, embedder.callCount())
	assert.Empty(t, backend.documentRows(ingestAccountA, "idx-one", ingestPrefix+"plan.txt"))
}

func TestRunJob_FixtureReadsBucketOfJobAccount(t *testing.T) {
	t.Parallel()
	svc, registry, backend, _, _ := newIngestTestSetup(t)
	store := fixtureStore(t)
	svc.Store = store
	owner := testpredastore.AccountID
	reserveIndex(t, registry, owner)
	src := putOwnedSource(t, store, "ochre-owner-same", "text the job account owns")
	ctx := context.Background()

	job, err := svc.StartIngest(ctx, owner, "idx-one", src, "")
	require.NoError(t, err)
	require.NoError(t, svc.RunJob(ctx, *job))

	got, err := svc.Jobs.Get(ctx, owner, job.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, JobStateReady, got.State)
	assert.Equal(t, 1, got.DocumentsDone)
	assert.NotEmpty(t, backend.documentRows(owner, "idx-one", ingestPrefix+"plan.txt"))
}
