// Package conformance checks the objectprovider.ObjectStore contract rules. It
// tests no implementation's internals, so it runs unchanged against every
// implementation, including one that shares its buckets with other tests.
package conformance

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Harness is the store under test.
type Harness struct {
	// Store is the store under test. Its buckets can hold data from other
	// tests: the suite uses only buckets with names it made.
	Store objectprovider.ObjectStore

	// MakeBucket creates a bucket without the store, for a store that refuses
	// CreateBucket with ErrUnsupportedOperation. It can be nil otherwise.
	MakeBucket func(t *testing.T, name string)
}

// maxListPages bounds a drain, so a token that does not advance fails the test
// instead of hanging it.
const maxListPages = 100

// deleteVisibleWithin bounds the wait for a delete to reach every replica.
const deleteVisibleWithin = 5 * time.Second

// RunSuite runs every contract rule against the harness.
func RunSuite(t *testing.T, h Harness) {
	t.Run("UnsafeKey", func(t *testing.T) { testUnsafeKey(t, h) })
	t.Run("PutGetHead", func(t *testing.T) { testPutGetHead(t, h) })
	t.Run("MissingObject", func(t *testing.T) { testMissingObject(t, h) })
	t.Run("IfNoneMatch", func(t *testing.T) { testIfNoneMatch(t, h) })
	t.Run("IfNoneMatchRace", func(t *testing.T) { testIfNoneMatchRace(t, h) })
	t.Run("Multipart", func(t *testing.T) { testMultipart(t, h) })
	t.Run("MultipartAbort", func(t *testing.T) { testMultipartAbort(t, h) })
	t.Run("DeleteObject", func(t *testing.T) { testDeleteObject(t, h) })
	t.Run("CreateBucketOwned", func(t *testing.T) { testCreateBucketOwned(t, h) })
	t.Run("DeleteBucket", func(t *testing.T) { testDeleteBucket(t, h) })
	t.Run("ListObjectsPaging", func(t *testing.T) { testListObjectsPaging(t, h) })
	t.Run("ListObjectsDelimiter", func(t *testing.T) { testListObjectsDelimiter(t, h) })
	t.Run("ListObjectsKeyBytes", func(t *testing.T) { testListObjectsKeyBytes(t, h) })
	t.Run("ListBucketsPaging", func(t *testing.T) { testListBucketsPaging(t, h) })
	t.Run("GetStatus", func(t *testing.T) { testGetStatus(t, h) })
}

// uniqueName is a valid bucket name that no other run uses.
func uniqueName(t *testing.T) string {
	t.Helper()
	b := make([]byte, 6)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return "conformance-" + hex.EncodeToString(b)
}

// newBucket creates an empty bucket and removes it, with its objects, when the
// test ends.
func newBucket(t *testing.T, h Harness) string {
	t.Helper()
	name := uniqueName(t)
	_, err := h.Store.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: name})
	if errors.Is(err, objectprovider.ErrUnsupportedOperation) {
		require.NotNil(t, h.MakeBucket, "the store refuses CreateBucket and the harness has no MakeBucket")
		h.MakeBucket(t, name)
	} else {
		require.NoError(t, err)
	}
	t.Cleanup(func() { removeBucket(t, h.Store, name) })
	return name
}

func removeBucket(t *testing.T, store objectprovider.ObjectStore, bucket string) {
	t.Helper()
	ctx := context.Background()
	objects, _, err := objectprovider.ListAll(ctx, store, objectprovider.ListObjectsRequest{Bucket: bucket})
	if errors.Is(err, objectprovider.ErrNoSuchBucket) {
		return
	}
	require.NoError(t, err)
	for _, o := range objects {
		_, err := store.DeleteObject(ctx, objectprovider.DeleteObjectRequest{Bucket: bucket, Key: o.Key})
		require.NoError(t, err)
	}
	_, err = store.DeleteBucket(ctx, objectprovider.DeleteBucketRequest{Bucket: bucket})
	if !errors.Is(err, objectprovider.ErrNoSuchBucket) {
		require.NoError(t, err)
	}
}

func put(t *testing.T, store objectprovider.ObjectStore, bucket, key string, body []byte) {
	t.Helper()
	_, err := store.PutObject(t.Context(), objectprovider.PutObjectRequest{
		Bucket: bucket, Key: key, Body: bytes.NewReader(body), Size: int64(len(body)),
	})
	require.NoError(t, err)
}

func read(t *testing.T, store objectprovider.ObjectStore, bucket, key string) []byte {
	t.Helper()
	resp, err := store.GetObject(t.Context(), objectprovider.GetObjectRequest{Bucket: bucket, Key: key})
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return data
}

// testUnsafeKey uses a bucket that does not exist: a store that sent the
// request would answer ErrNoSuchBucket, not ErrUnsafeKey.
func testUnsafeKey(t *testing.T, h Harness) {
	ctx := t.Context()
	bucket := uniqueName(t)
	for _, key := range []string{".", "..", "./a", "a/.", "a/../b", "a/./b", "../other-bucket/key"} {
		_, err := h.Store.GetObject(ctx, objectprovider.GetObjectRequest{Bucket: bucket, Key: key})
		require.ErrorIs(t, err, objectprovider.ErrUnsafeKey, "GetObject %q", key)
		_, err = h.Store.HeadObject(ctx, objectprovider.HeadObjectRequest{Bucket: bucket, Key: key})
		require.ErrorIs(t, err, objectprovider.ErrUnsafeKey, "HeadObject %q", key)
		_, err = h.Store.PutObject(ctx, objectprovider.PutObjectRequest{Bucket: bucket, Key: key, Body: bytes.NewReader(nil)})
		require.ErrorIs(t, err, objectprovider.ErrUnsafeKey, "PutObject %q", key)
		_, err = h.Store.DeleteObject(ctx, objectprovider.DeleteObjectRequest{Bucket: bucket, Key: key})
		require.ErrorIs(t, err, objectprovider.ErrUnsafeKey, "DeleteObject %q", key)
	}
}

func testPutGetHead(t *testing.T, h Harness) {
	ctx := t.Context()
	bucket := newBucket(t, h)
	body := []byte("binary\x00body\xff")

	putResp, err := h.Store.PutObject(ctx, objectprovider.PutObjectRequest{
		Bucket: bucket, Key: "dir/object.bin", Body: bytes.NewReader(body), Size: int64(len(body)),
		ContentType: "application/x-test", Metadata: map[string]string{"origin": "conformance"},
	})
	require.NoError(t, err)
	require.NotEmpty(t, putResp.ETag)

	got, err := h.Store.GetObject(ctx, objectprovider.GetObjectRequest{Bucket: bucket, Key: "dir/object.bin"})
	require.NoError(t, err)
	data, err := io.ReadAll(got.Body)
	require.NoError(t, got.Body.Close())
	require.NoError(t, err)
	assert.Equal(t, body, data)
	assert.Equal(t, int64(len(body)), got.Object.Size)
	assert.Equal(t, putResp.ETag, got.Object.ETag)
	assert.Equal(t, "application/x-test", got.Object.ContentType)
	assert.Equal(t, map[string]string{"origin": "conformance"}, got.Object.Metadata)
	assert.False(t, got.Object.LastModified.IsZero())

	head, err := h.Store.HeadObject(ctx, objectprovider.HeadObjectRequest{Bucket: bucket, Key: "dir/object.bin"})
	require.NoError(t, err)
	assert.Equal(t, got.Object.Size, head.Object.Size)
	assert.Equal(t, got.Object.ETag, head.Object.ETag)
	assert.Equal(t, got.Object.ContentType, head.Object.ContentType)
	assert.Equal(t, got.Object.Metadata, head.Object.Metadata)

	put(t, h.Store, bucket, "empty", nil)
	assert.Empty(t, read(t, h.Store, bucket, "empty"))
}

func testMissingObject(t *testing.T, h Harness) {
	ctx := t.Context()
	bucket := newBucket(t, h)
	_, err := h.Store.GetObject(ctx, objectprovider.GetObjectRequest{Bucket: bucket, Key: "absent"})
	require.ErrorIs(t, err, objectprovider.ErrNoSuchKey)
	_, err = h.Store.HeadObject(ctx, objectprovider.HeadObjectRequest{Bucket: bucket, Key: "absent"})
	require.ErrorIs(t, err, objectprovider.ErrNoSuchKey)
	_, err = h.Store.ListObjects(ctx, objectprovider.ListObjectsRequest{Bucket: uniqueName(t)})
	require.ErrorIs(t, err, objectprovider.ErrNoSuchBucket)
}

func testIfNoneMatch(t *testing.T, h Harness) {
	ctx := t.Context()
	bucket := newBucket(t, h)
	first := []byte("first")
	_, err := h.Store.PutObject(ctx, objectprovider.PutObjectRequest{
		Bucket: bucket, Key: "k", Body: bytes.NewReader(first), Size: int64(len(first)), IfNoneMatch: true,
	})
	require.NoError(t, err, "IfNoneMatch on an absent key writes")

	second := []byte("second")
	_, err = h.Store.PutObject(ctx, objectprovider.PutObjectRequest{
		Bucket: bucket, Key: "k", Body: bytes.NewReader(second), Size: int64(len(second)), IfNoneMatch: true,
	})
	require.ErrorIs(t, err, objectprovider.ErrPreconditionFailed)
	assert.Equal(t, first, read(t, h.Store, bucket, "k"), "a refused write must not change the object")
}

// testIfNoneMatchRace writes one key from several clients at once: exactly
// one write lands, and the stored body is the body of that write.
func testIfNoneMatchRace(t *testing.T, h Harness) {
	ctx := t.Context()
	bucket := newBucket(t, h)
	const bodies = "abcdefgh"
	writers := len(bodies)

	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i := range writers {
		wg.Go(func() {
			body := []byte{bodies[i]}
			_, errs[i] = h.Store.PutObject(ctx, objectprovider.PutObjectRequest{
				Bucket: bucket, Key: "race", Body: bytes.NewReader(body), Size: 1, IfNoneMatch: true,
			})
		})
	}
	wg.Wait()

	winner := -1
	for i, err := range errs {
		if err == nil {
			require.Equal(t, -1, winner, "writers %d and %d both wrote", winner, i)
			winner = i
			continue
		}
		require.ErrorIs(t, err, objectprovider.ErrPreconditionFailed, "writer %d", i)
	}
	require.NotEqual(t, -1, winner, "no writer wrote")
	assert.Equal(t, []byte{bodies[winner]}, read(t, h.Store, bucket, "race"))
}

func testDeleteObject(t *testing.T, h Harness) {
	ctx := t.Context()
	bucket := newBucket(t, h)
	put(t, h.Store, bucket, "doomed", []byte("x"))
	put(t, h.Store, bucket, "kept", []byte("y"))

	_, err := h.Store.DeleteObject(ctx, objectprovider.DeleteObjectRequest{Bucket: bucket, Key: "doomed"})
	require.NoError(t, err)
	// The contract does not require read-after-delete consistency: a Predastore
	// read can come from a meta replica that has not applied the delete yet.
	require.Eventually(t, func() bool {
		_, err := h.Store.HeadObject(ctx, objectprovider.HeadObjectRequest{Bucket: bucket, Key: "doomed"})
		return errors.Is(err, objectprovider.ErrNoSuchKey)
	}, deleteVisibleWithin, 10*time.Millisecond, "a deleted key must stop being visible")
	assert.Equal(t, []byte("y"), read(t, h.Store, bucket, "kept"))

	_, err = h.Store.DeleteObject(ctx, objectprovider.DeleteObjectRequest{Bucket: bucket, Key: "doomed"})
	require.NoError(t, err, "a delete of an absent key succeeds, as on S3")
}

// testCreateBucketOwned accepts either contract branch: ErrBucketAlreadyOwned,
// or ErrUnsupportedOperation on every create. Both must leave the bucket as it was.
func testCreateBucketOwned(t *testing.T, h Harness) {
	ctx := t.Context()
	bucket := newBucket(t, h)
	put(t, h.Store, bucket, "k", []byte("v"))

	_, err := h.Store.CreateBucket(ctx, objectprovider.CreateBucketRequest{Bucket: bucket})
	if !errors.Is(err, objectprovider.ErrUnsupportedOperation) {
		require.ErrorIs(t, err, objectprovider.ErrBucketAlreadyOwned)
	} else {
		_, err = h.Store.CreateBucket(ctx, objectprovider.CreateBucketRequest{Bucket: uniqueName(t)})
		require.ErrorIs(t, err, objectprovider.ErrUnsupportedOperation, "a store that refuses one create refuses every create")
	}
	assert.Equal(t, []byte("v"), read(t, h.Store, bucket, "k"))
}

func testDeleteBucket(t *testing.T, h Harness) {
	ctx := t.Context()
	bucket := newBucket(t, h)
	put(t, h.Store, bucket, "k", []byte("v"))

	_, err := h.Store.DeleteBucket(ctx, objectprovider.DeleteBucketRequest{Bucket: bucket})
	require.ErrorIs(t, err, objectprovider.ErrBucketNotEmpty)
	assert.Equal(t, []byte("v"), read(t, h.Store, bucket, "k"))

	_, err = h.Store.DeleteObject(ctx, objectprovider.DeleteObjectRequest{Bucket: bucket, Key: "k"})
	require.NoError(t, err)
	// The object delete can take a short time to reach every replica.
	require.Eventually(t, func() bool {
		_, err := h.Store.DeleteBucket(ctx, objectprovider.DeleteBucketRequest{Bucket: bucket})
		return err == nil
	}, deleteVisibleWithin, 10*time.Millisecond, "an emptied bucket must be deletable")

	_, err = h.Store.DeleteBucket(ctx, objectprovider.DeleteBucketRequest{Bucket: uniqueName(t)})
	require.ErrorIs(t, err, objectprovider.ErrNoSuchBucket)
}

// drainObjects reads every page and keeps duplicates, so a token that replays
// a boundary is visible.
func drainObjects(t *testing.T, store objectprovider.ObjectStore, req objectprovider.ListObjectsRequest) ([]string, []string) {
	t.Helper()
	var keys, prefixes []string
	for pages := 0; ; pages++ {
		require.Less(t, pages, maxListPages, "ListObjects did not finish; the token does not advance")
		resp, err := store.ListObjects(t.Context(), req)
		require.NoError(t, err)
		require.LessOrEqual(t, len(resp.Objects)+len(resp.CommonPrefixes), int(req.MaxKeys), "page larger than MaxKeys")
		for _, o := range resp.Objects {
			keys = append(keys, o.Key)
		}
		prefixes = append(prefixes, resp.CommonPrefixes...)
		if !resp.IsTruncated {
			return keys, prefixes
		}
		require.NotEmpty(t, resp.NextContinuationToken, "truncated page with no token")
		req.ContinuationToken = resp.NextContinuationToken
	}
}

func testListObjectsPaging(t *testing.T, h Harness) {
	bucket := newBucket(t, h)
	keys := []string{"m", "a/2", "z", "a/1", "b", "a/10", "c/d/e"}
	for _, k := range keys {
		put(t, h.Store, bucket, k, []byte(k))
	}
	want := slices.Sorted(slices.Values(keys))

	for _, pageSize := range []int32{1, 2, 3, 100} {
		got, _ := drainObjects(t, h.Store, objectprovider.ListObjectsRequest{Bucket: bucket, MaxKeys: pageSize})
		assert.Equal(t, want, got, "page size %d", pageSize)
	}

	got, _ := drainObjects(t, h.Store, objectprovider.ListObjectsRequest{Bucket: bucket, Prefix: "a/", MaxKeys: 2})
	assert.Equal(t, []string{"a/1", "a/10", "a/2"}, got)

	all, _, err := objectprovider.ListAll(t.Context(), h.Store, objectprovider.ListObjectsRequest{Bucket: bucket, MaxKeys: 2})
	require.NoError(t, err)
	require.Len(t, all, len(keys))
	for i, o := range all {
		assert.Equal(t, want[i], o.Key)
		assert.Equal(t, int64(len(o.Key)), o.Size)
	}
}

func testListObjectsDelimiter(t *testing.T, h Harness) {
	bucket := newBucket(t, h)
	for _, k := range []string{"a/1", "a/2", "b", "c/x/y", "c/z", "d"} {
		put(t, h.Store, bucket, k, []byte(k))
	}
	for _, pageSize := range []int32{1, 2, 100} {
		keys, prefixes := drainObjects(t, h.Store, objectprovider.ListObjectsRequest{Bucket: bucket, Delimiter: "/", MaxKeys: pageSize})
		assert.Equal(t, []string{"b", "d"}, keys, "page size %d", pageSize)
		assert.Equal(t, []string{"a/", "c/"}, prefixes, "page size %d", pageSize)
	}
	keys, prefixes := drainObjects(t, h.Store, objectprovider.ListObjectsRequest{Bucket: bucket, Prefix: "c/", Delimiter: "/", MaxKeys: 1})
	assert.Equal(t, []string{"c/z"}, keys)
	assert.Equal(t, []string{"c/x/"}, prefixes)
}

// testListObjectsKeyBytes lists keys with bytes that XML cannot carry or that
// a decoder could change, and reads each object back by its listed key.
func testListObjectsKeyBytes(t *testing.T, h Harness) {
	bucket := newBucket(t, h)
	keys := []string{"ctl\x01key", "100%done", "plus+sign", "space key", "dir+x/a b"}
	for _, k := range keys {
		put(t, h.Store, bucket, k, []byte(k))
	}
	objects, prefixes, err := objectprovider.ListAll(t.Context(), h.Store, objectprovider.ListObjectsRequest{Bucket: bucket, Delimiter: "/"})
	require.NoError(t, err)
	assert.Equal(t, []string{"dir+x/"}, prefixes)
	var listed []string
	for _, o := range objects {
		listed = append(listed, o.Key)
		assert.Equal(t, []byte(o.Key), read(t, h.Store, bucket, o.Key))
	}
	assert.ElementsMatch(t, keys[:4], listed)
}

// testListBucketsPaging checks only the suite's own buckets, because a shared
// store holds others. A store may return more than MaxBuckets when it does not
// page, but the pages together must hold each bucket once.
func testListBucketsPaging(t *testing.T, h Harness) {
	mine := map[string]bool{}
	for range 3 {
		mine[newBucket(t, h)] = true
	}

	seen := map[string]int{}
	var token, lastName string
	for pages := 0; ; pages++ {
		require.Less(t, pages, maxListPages, "ListBuckets did not finish; the token does not advance")
		resp, err := h.Store.ListBuckets(t.Context(), objectprovider.ListBucketsRequest{ContinuationToken: token, MaxBuckets: 1})
		require.NoError(t, err)
		for _, b := range resp.Buckets {
			if token != "" {
				require.Greater(t, b.Name, lastName, "a page must resume after the last bucket of the page before")
			}
			seen[b.Name]++
			if mine[b.Name] {
				assert.False(t, b.CreationDate.IsZero(), "bucket %s has no creation date", b.Name)
			}
		}
		if len(resp.Buckets) > 0 {
			lastName = resp.Buckets[len(resp.Buckets)-1].Name
		}
		if resp.ContinuationToken == "" {
			break
		}
		token = resp.ContinuationToken
	}
	for name := range mine {
		assert.Equal(t, 1, seen[name], "bucket %s", name)
	}
}

func testGetStatus(t *testing.T, h Harness) {
	status, err := h.Store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err)
	assert.Equal(t, objectprovider.HealthHealthy, status.Health, "details: %+v", status.Details)
	assert.NotEmpty(t, status.Provider)
}

// minPart is the smallest part that S3 accepts before the last part.
const minPart = 5 << 20

// testMultipart writes two parts of the minimum size and a short last part,
// in that order, with distinct bytes in each so that a wrong order shows.
func testMultipart(t *testing.T, h Harness) {
	ctx := t.Context()
	bucket := newBucket(t, h)
	const key = "dir/multipart.bin"
	sizes := []int{minPart, minPart, 1000}
	created, err := h.Store.CreateMultipartUpload(ctx, objectprovider.CreateMultipartUploadRequest{
		Bucket: bucket, Key: key, ContentType: "application/x-test", Metadata: map[string]string{"origin": "conformance"},
	})
	require.NoError(t, err)
	require.NotEmpty(t, created.UploadID)

	var body []byte
	var parts []objectprovider.CompletedPart
	for i, size := range sizes {
		part := bytes.Repeat([]byte{byte('a' + i)}, size)
		body = append(body, part...)
		n := int32(i + 1)
		up, err := h.Store.UploadPart(ctx, objectprovider.UploadPartRequest{
			Bucket: bucket, Key: key, UploadID: created.UploadID, PartNumber: n, Body: bytes.NewReader(part), Size: int64(size),
		})
		require.NoError(t, err, "part %d", n)
		require.NotEmpty(t, up.ETag)
		parts = append(parts, objectprovider.CompletedPart{PartNumber: n, ETag: up.ETag})
	}
	_, err = h.Store.HeadObject(ctx, objectprovider.HeadObjectRequest{Bucket: bucket, Key: key})
	require.ErrorIs(t, err, objectprovider.ErrNoSuchKey, "an upload is not an object before its complete")

	done, err := h.Store.CompleteMultipartUpload(ctx, objectprovider.CompleteMultipartUploadRequest{
		Bucket: bucket, Key: key, UploadID: created.UploadID, Parts: parts,
	})
	require.NoError(t, err)
	require.NotEmpty(t, done.ETag)

	assert.True(t, bytes.Equal(body, read(t, h.Store, bucket, key)), "the body is the parts in order")
	head, err := h.Store.HeadObject(ctx, objectprovider.HeadObjectRequest{Bucket: bucket, Key: key})
	require.NoError(t, err)
	assert.Equal(t, int64(len(body)), head.Object.Size)
	assert.Equal(t, done.ETag, head.Object.ETag, "the complete returns the ETag that a read gives")
	assert.Equal(t, "application/x-test", head.Object.ContentType)
	assert.Equal(t, map[string]string{"origin": "conformance"}, head.Object.Metadata)

	// S3 answers ErrNoSuchUpload here, and not every store does. The rule is
	// that a late abort never removes the object.
	_ = h.Store.AbortMultipartUpload(ctx, objectprovider.AbortMultipartUploadRequest{Bucket: bucket, Key: key, UploadID: created.UploadID})
	assert.True(t, bytes.Equal(body, read(t, h.Store, bucket, key)), "an abort after the complete leaves the object")
}

func testMultipartAbort(t *testing.T, h Harness) {
	ctx := t.Context()
	bucket := newBucket(t, h)
	const key = "aborted"
	created, err := h.Store.CreateMultipartUpload(ctx, objectprovider.CreateMultipartUploadRequest{Bucket: bucket, Key: key})
	require.NoError(t, err)
	part := []byte("part")
	_, err = h.Store.UploadPart(ctx, objectprovider.UploadPartRequest{
		Bucket: bucket, Key: key, UploadID: created.UploadID, PartNumber: 1, Body: bytes.NewReader(part), Size: int64(len(part)),
	})
	require.NoError(t, err)

	req := objectprovider.AbortMultipartUploadRequest{Bucket: bucket, Key: key, UploadID: created.UploadID}
	require.NoError(t, h.Store.AbortMultipartUpload(ctx, req))
	_, err = h.Store.HeadObject(ctx, objectprovider.HeadObjectRequest{Bucket: bucket, Key: key})
	require.ErrorIs(t, err, objectprovider.ErrNoSuchKey, "an aborted upload writes no object")

	req.UploadID = "no-such-upload"
	require.ErrorIs(t, h.Store.AbortMultipartUpload(ctx, req), objectprovider.ErrNoSuchUpload)
}
