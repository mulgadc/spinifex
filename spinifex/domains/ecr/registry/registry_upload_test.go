package ecrregistry

import (
	"bytes"
	"context"

	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/domains/ecr"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blobPutFailStore wraps a MemoryObjectStore and fails PutObject for blob-pool
// keys, simulating a predastore write error during upload finalize.
type blobPutFailStore struct {
	*objectstore.MemoryObjectStore
}

func (s *blobPutFailStore) PutObject(ctx context.Context, input *s3.PutObjectInput) (*s3.PutObjectOutput, error) {
	if input.Key != nil && strings.HasPrefix(*input.Key, "blobs/") {
		return nil, errors.New("predastore unavailable")
	}
	return s.MemoryObjectStore.PutObject(ctx, input)
}

// TestFinishUpload_StoreFailure_CleansUp proves that when the blob PutObject
// fails on finalize, neither the temp upload object nor the upload KV record is
// left orphaned (so the uuid is reusable and no partial blob lingers).
func TestFinishUpload_StoreFailure_CleansUp(t *testing.T) {
	t.Parallel()
	mem := objectstore.NewMemoryObjectStore()
	store := &blobPutFailStore{MemoryObjectStore: mem}
	meta := newTestMetaStore(t)
	reg := NewRegistry(store, meta, testAccount)
	seedRepo(t, reg, "team/app")

	w := do(reg, http.MethodPost, "/v2/team/app/blobs/uploads/", nil, nil)
	require.Equal(t, http.StatusAccepted, w.Code)
	loc := w.Header().Get("Location")

	// PATCH a chunk so a temp upload object exists, then finalize (empty body)
	// where the blob PutObject fails — both the temp object and the upload
	// record must be cleaned up.
	data := []byte("a blob that will fail to store")
	w = do(reg, http.MethodPatch, loc, data, nil)
	require.Equal(t, http.StatusAccepted, w.Code)

	dg := digestOf(data)
	w = do(reg, http.MethodPut, loc+"?digest="+dg, nil, nil)
	require.Equal(t, http.StatusInternalServerError, w.Code)

	uploadID := strings.TrimPrefix(loc, "/v2/team/app/blobs/uploads/")
	_, _, err := meta.GetUpload(context.Background(), testAccount, uploadID)
	assert.ErrorIs(t, err, ecr.ErrNotFound, "upload record must be cleaned up after finalize failure")

	listed, err := mem.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{
		Bucket: awsString(ecr.AccountBucket(testAccount)),
		Prefix: awsString("uploads/"),
	})
	require.NoError(t, err)
	assert.Empty(t, listed.Contents, "no temp upload bytes may linger after finalize failure")
}

func awsString(s string) *string { return &s }

// TestUploadCAS_SameRevisionSingleWinner proves the serialization point: two
// updates issued from the same observed revision cannot both commit. One wins,
// the other gets ErrConflict — so a racing PATCH is rejected, never merged.
func TestUploadCAS_SameRevisionSingleWinner(t *testing.T) {
	t.Parallel()
	meta := newTestMetaStore(t)
	rev, err := meta.PutUpload(context.Background(), testAccount, "u-race", ecr.UploadState{RepoName: "r"})
	require.NoError(t, err)

	stA := ecr.UploadState{RepoName: "r", CommittedBytes: 8, BytesKey: "uploads/u-race/a"}
	stB := ecr.UploadState{RepoName: "r", CommittedBytes: 8, BytesKey: "uploads/u-race/b"}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, st := range []ecr.UploadState{stA, stB} {
		wg.Add(1)
		go func(idx int, s ecr.UploadState) {
			defer wg.Done()
			_, errs[idx] = meta.UpdateUpload(context.Background(), testAccount, "u-race", s, rev)
		}(i, st)
	}
	wg.Wait()

	wins, conflicts := 0, 0
	for _, e := range errs {
		switch {
		case e == nil:
			wins++
		case errors.Is(e, ecr.ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected error: %v", e)
		}
	}
	assert.Equal(t, 1, wins, "exactly one CAS update may commit")
	assert.Equal(t, 1, conflicts, "the racing update must conflict, not silently merge")

	// The committed record points at exactly one byte key — never a mix.
	final, _, err := meta.GetUpload(context.Background(), testAccount, "u-race")
	require.NoError(t, err)
	assert.Contains(t, []string{"uploads/u-race/a", "uploads/u-race/b"}, final.BytesKey)
}

// TestPatchUpload_ConcurrentNoCorruption fires overlapping chunked PATCHes and
// finalizes. Whichever PATCHes commit, the bytes finally stored under the blob
// digest must equal the bytes the hash was computed over — i.e. the recorded
// hash state and the recorded byte object never desynchronise.
func TestPatchUpload_ConcurrentNoCorruption(t *testing.T) {
	t.Parallel()
	meta := newTestMetaStore(t)
	for iter := range 25 {
		reg := NewRegistry(objectstore.NewMemoryObjectStore(), meta, testAccount)
		repo := "team/race"
		seedRepo(t, reg, repo)

		w := do(reg, http.MethodPost, "/v2/"+repo+"/blobs/uploads/", nil, nil)
		require.Equal(t, http.StatusAccepted, w.Code)
		loc := w.Header().Get("Location")

		var wg sync.WaitGroup
		for _, chunk := range [][]byte{[]byte("AAAA"), []byte("BBBB"), []byte("CCCC")} {
			wg.Add(1)
			go func(body []byte) {
				defer wg.Done()
				do(reg, http.MethodPatch, loc, body, nil)
			}(chunk)
		}
		wg.Wait()

		// Read the committed bytes the server recorded, finalize against their
		// digest, and require the stored blob to match exactly.
		st, _, err := reg.Meta.GetUpload(context.Background(), testAccount, strings.TrimPrefix(loc, "/v2/"+repo+"/blobs/uploads/"))
		require.NoError(t, err)
		committed, err := reg.readUploadBytesAt(context.Background(), st.BytesKey)
		require.NoError(t, err)
		dg := digestOf(committed)

		w = do(reg, http.MethodPut, loc+"?digest="+dg, nil, nil)
		require.Equal(t, http.StatusCreated, w.Code, "iter %d body: %s", iter, w.Body.String())

		w = do(reg, http.MethodGet, "/v2/"+repo+"/blobs/"+dg, nil, nil)
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, committed, w.Body.Bytes(), "stored bytes must equal the digest-verified bytes")
	}
}

// uploadReadFailStore wraps a MemoryObjectStore. On staged upload bytes it fails
// GetObject while failReads is set, halves the body while shortReads is set,
// and runs beforeRead once before the next read.
type uploadReadFailStore struct {
	*objectstore.MemoryObjectStore

	failReads  atomic.Bool
	shortReads atomic.Bool
	beforeRead atomic.Pointer[func()]
}

func (s *uploadReadFailStore) GetObject(ctx context.Context, input *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	staged := strings.HasPrefix(aws.StringValue(input.Key), "uploads/")
	if hook := s.beforeRead.Swap(nil); hook != nil && staged {
		(*hook)()
	}
	if s.failReads.Load() && staged {
		return nil, awserr.NewRequestFailure(awserr.New("InternalError", "predastore unavailable", nil), http.StatusInternalServerError, "req")
	}
	out, err := s.MemoryObjectStore.GetObject(ctx, input)
	if err != nil || !s.shortReads.Load() || !staged {
		return out, err
	}
	body, err := io.ReadAll(out.Body)
	_ = out.Body.Close()
	if err != nil {
		return nil, err
	}
	out.Body = io.NopCloser(bytes.NewReader(body[:len(body)/2]))
	return out, nil
}

func startUploadWithChunk(t *testing.T, store *uploadReadFailStore, chunk []byte) (*Registry, string, string) {
	t.Helper()
	reg := NewRegistry(store, newTestMetaStore(t), testAccount)
	seedRepo(t, reg, "team/app")
	w := do(reg, http.MethodPost, "/v2/team/app/blobs/uploads/", nil, nil)
	require.Equal(t, http.StatusAccepted, w.Code)
	loc := w.Header().Get("Location")
	w = do(reg, http.MethodPatch, loc, chunk, nil)
	require.Equal(t, http.StatusAccepted, w.Code)
	return reg, loc, strings.TrimPrefix(loc, "/v2/team/app/blobs/uploads/")
}

// TestPatchUpload_PriorReadFailure_KeepsAcknowledgedBytes proves a PATCH whose
// read of the committed bytes fails answers 5xx and changes nothing, so the
// acknowledged chunk still reaches the final blob.
func TestPatchUpload_PriorReadFailure_KeepsAcknowledgedBytes(t *testing.T) {
	t.Parallel()
	store := &uploadReadFailStore{MemoryObjectStore: objectstore.NewMemoryObjectStore()}
	reg, loc, uploadID := startUploadWithChunk(t, store, []byte("AAAA"))
	before, beforeRev, err := reg.Meta.GetUpload(context.Background(), testAccount, uploadID)
	require.NoError(t, err)

	store.failReads.Store(true)
	w := do(reg, http.MethodPatch, loc, []byte("BBBB"), nil)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	store.failReads.Store(false)

	after, afterRev, err := reg.Meta.GetUpload(context.Background(), testAccount, uploadID)
	require.NoError(t, err)
	assert.Equal(t, beforeRev, afterRev, "a failed PATCH must not update the upload record")
	assert.Equal(t, before.BytesKey, after.BytesKey)
	prior, err := reg.readUploadBytesAt(context.Background(), after.BytesKey)
	require.NoError(t, err)
	assert.Equal(t, []byte("AAAA"), prior, "the acknowledged chunk must survive")

	w = do(reg, http.MethodPatch, loc, []byte("BBBB"), nil)
	require.Equal(t, http.StatusAccepted, w.Code)
	dg := digestOf([]byte("AAAABBBB"))
	w = do(reg, http.MethodPut, loc+"?digest="+dg, nil, nil)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	w = do(reg, http.MethodGet, "/v2/team/app/blobs/"+dg, nil, nil)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, []byte("AAAABBBB"), w.Body.Bytes())
}

// TestFinishUpload_PriorReadFailure_KeepsUpload proves a final PUT whose read of
// the committed bytes fails publishes no blob and keeps the staged upload, so a
// retry stores the full bytes.
func TestFinishUpload_PriorReadFailure_KeepsUpload(t *testing.T) {
	t.Parallel()
	store := &uploadReadFailStore{MemoryObjectStore: objectstore.NewMemoryObjectStore()}
	reg, loc, uploadID := startUploadWithChunk(t, store, []byte("AAAA"))
	dg := digestOf([]byte("AAAABBBB"))

	store.failReads.Store(true)
	w := do(reg, http.MethodPut, loc+"?digest="+dg, []byte("BBBB"), nil)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	store.failReads.Store(false)

	_, _, err := reg.Meta.GetUpload(context.Background(), testAccount, uploadID)
	require.NoError(t, err, "a failed finalize must keep the staged upload")
	w = do(reg, http.MethodHead, "/v2/team/app/blobs/"+dg, nil, nil)
	assert.Equal(t, http.StatusNotFound, w.Code, "no blob may publish from a failed read")

	w = do(reg, http.MethodPut, loc+"?digest="+dg, []byte("BBBB"), nil)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	w = do(reg, http.MethodGet, "/v2/team/app/blobs/"+dg, nil, nil)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, []byte("AAAABBBB"), w.Body.Bytes())
}

// TestFinishUpload_StagedObjectMissing_PublishesNothing proves a final PUT that
// finds the staged object gone, as after a concurrent PATCH, publishes no blob.
func TestFinishUpload_StagedObjectMissing_PublishesNothing(t *testing.T) {
	t.Parallel()
	store := &uploadReadFailStore{MemoryObjectStore: objectstore.NewMemoryObjectStore()}
	reg, loc, uploadID := startUploadWithChunk(t, store, []byte("AAAA"))
	st, _, err := reg.Meta.GetUpload(context.Background(), testAccount, uploadID)
	require.NoError(t, err)
	require.NoError(t, reg.deleteUploadBytesAt(context.Background(), st.BytesKey))

	dg := digestOf([]byte("AAAABBBB"))
	w := do(reg, http.MethodPut, loc+"?digest="+dg, []byte("BBBB"), nil)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	w = do(reg, http.MethodHead, "/v2/team/app/blobs/"+dg, nil, nil)
	assert.Equal(t, http.StatusNotFound, w.Code, "no blob may publish from missing staged bytes")
}

// TestPatchUpload_ShortPriorRead_KeepsAcknowledgedBytes proves a PATCH whose
// read of the committed bytes returns too few bytes without an error answers
// 5xx and changes nothing, so the acknowledged chunk still reaches the blob.
func TestPatchUpload_ShortPriorRead_KeepsAcknowledgedBytes(t *testing.T) {
	t.Parallel()
	store := &uploadReadFailStore{MemoryObjectStore: objectstore.NewMemoryObjectStore()}
	reg, loc, uploadID := startUploadWithChunk(t, store, []byte("AAAA"))
	before, beforeRev, err := reg.Meta.GetUpload(context.Background(), testAccount, uploadID)
	require.NoError(t, err)

	store.shortReads.Store(true)
	w := do(reg, http.MethodPatch, loc, []byte("BBBB"), nil)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	store.shortReads.Store(false)

	after, afterRev, err := reg.Meta.GetUpload(context.Background(), testAccount, uploadID)
	require.NoError(t, err)
	assert.Equal(t, beforeRev, afterRev, "a short-read PATCH must not update the upload record")
	assert.Equal(t, before.BytesKey, after.BytesKey)
	prior, err := reg.readUploadBytesAt(context.Background(), after.BytesKey)
	require.NoError(t, err)
	assert.Equal(t, []byte("AAAA"), prior, "the acknowledged chunk must survive")

	w = do(reg, http.MethodPatch, loc, []byte("BBBB"), nil)
	require.Equal(t, http.StatusAccepted, w.Code)
	dg := digestOf([]byte("AAAABBBB"))
	w = do(reg, http.MethodPut, loc+"?digest="+dg, nil, nil)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	w = do(reg, http.MethodGet, "/v2/team/app/blobs/"+dg, nil, nil)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, []byte("AAAABBBB"), w.Body.Bytes())
}

// TestPatchUpload_LostRaceAfterPriorDeleted_Conflicts proves a PATCH that finds
// the prior object deleted by a concurrent winning PATCH answers 409, and the
// winner's bytes reach the blob.
func TestPatchUpload_LostRaceAfterPriorDeleted_Conflicts(t *testing.T) {
	t.Parallel()
	store := &uploadReadFailStore{MemoryObjectStore: objectstore.NewMemoryObjectStore()}
	reg, loc, _ := startUploadWithChunk(t, store, []byte("AAAA"))

	var winner *httptest.ResponseRecorder
	race := func() { winner = do(reg, http.MethodPatch, loc, []byte("CCCC"), nil) }
	store.beforeRead.Store(&race)
	w := do(reg, http.MethodPatch, loc, []byte("BBBB"), nil)
	require.Equal(t, http.StatusAccepted, winner.Code)
	assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())

	dg := digestOf([]byte("AAAACCCC"))
	w = do(reg, http.MethodPut, loc+"?digest="+dg, nil, nil)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	w = do(reg, http.MethodGet, "/v2/team/app/blobs/"+dg, nil, nil)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, []byte("AAAACCCC"), w.Body.Bytes())
}
