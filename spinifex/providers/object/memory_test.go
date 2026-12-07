package objectprovider_test

import (
	"bytes"
	"context"
	"testing"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/mulgadc/spinifex/spinifex/providers/object/conformance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemoryObjectStoreConformance(t *testing.T) {
	conformance.RunSuite(t, conformance.Harness{Store: objectprovider.NewMemoryObjectStore("ap-southeast-2")})
}

func TestMemoryListBucketsReportsRegion(t *testing.T) {
	store := objectprovider.NewMemoryObjectStore("eu-west-2")
	_, err := store.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: "b"})
	require.NoError(t, err)
	resp, err := store.ListBuckets(t.Context(), objectprovider.ListBucketsRequest{})
	require.NoError(t, err)
	require.Len(t, resp.Buckets, 1)
	assert.Equal(t, "eu-west-2", resp.Buckets[0].Region)
}

func TestMemoryPutRefusesWrongSize(t *testing.T) {
	store := objectprovider.NewMemoryObjectStore("r")
	_, err := store.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: "b"})
	require.NoError(t, err)

	_, err = store.PutObject(t.Context(), objectprovider.PutObjectRequest{Bucket: "b", Key: "k", Body: bytes.NewReader([]byte("abc")), Size: 2})
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument)
	_, err = store.PutObject(t.Context(), objectprovider.PutObjectRequest{Bucket: "b", Key: "k", Size: -1})
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument)
	_, err = store.HeadObject(t.Context(), objectprovider.HeadObjectRequest{Bucket: "b", Key: "k"})
	require.ErrorIs(t, err, objectprovider.ErrNoSuchKey, "a refused write stores nothing")
}

func TestMemoryRefusesVersions(t *testing.T) {
	store := objectprovider.NewMemoryObjectStore("r")
	_, err := store.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: "b"})
	require.NoError(t, err)
	_, err = store.PutObject(t.Context(), objectprovider.PutObjectRequest{Bucket: "b", Key: "k", Body: bytes.NewReader([]byte("v")), Size: 1})
	require.NoError(t, err)

	_, err = store.GetObject(t.Context(), objectprovider.GetObjectRequest{Bucket: "b", Key: "k", VersionID: "v1"})
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument)
	_, err = store.DeleteObject(t.Context(), objectprovider.DeleteObjectRequest{Bucket: "b", Key: "k", VersionID: "v1"})
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument)

	head, err := store.HeadObject(t.Context(), objectprovider.HeadObjectRequest{Bucket: "b", Key: "k", VersionID: "null"})
	require.NoError(t, err, "null names the current version of an unversioned object")
	assert.Equal(t, int64(1), head.Object.Size)
}

func TestMemoryMetadataKeysAreLowerCase(t *testing.T) {
	store := objectprovider.NewMemoryObjectStore("r")
	_, err := store.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: "b"})
	require.NoError(t, err)
	_, err = store.PutObject(t.Context(), objectprovider.PutObjectRequest{
		Bucket: "b", Key: "k", Body: bytes.NewReader(nil), Metadata: map[string]string{"Origin-Host": "x"},
	})
	require.NoError(t, err)
	head, err := store.HeadObject(t.Context(), objectprovider.HeadObjectRequest{Bucket: "b", Key: "k"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"origin-host": "x"}, head.Object.Metadata)
}

func TestMemoryHonoursCancelledContext(t *testing.T) {
	store := objectprovider.NewMemoryObjectStore("r")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := store.CreateBucket(ctx, objectprovider.CreateBucketRequest{Bucket: "b"})
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.ListBuckets(t.Context(), objectprovider.ListBucketsRequest{})
	require.NoError(t, err)
}

func TestCheckBucket(t *testing.T) {
	for _, name := range []string{"", ".", "..", "a/b"} {
		require.ErrorIs(t, objectprovider.CheckBucket(name), objectprovider.ErrInvalidArgument, "bucket %q", name)
	}
	require.NoError(t, objectprovider.CheckBucket("my-bucket"))
	require.ErrorIs(t, objectprovider.CheckKey(""), objectprovider.ErrInvalidArgument)
	require.NoError(t, objectprovider.CheckKey("a/b..c/.d"), "dots inside a segment are safe")
}

func TestMemoryListingHoldsOnlyListingFields(t *testing.T) {
	store := objectprovider.NewMemoryObjectStore("r")
	_, err := store.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: "b"})
	require.NoError(t, err)
	_, err = store.PutObject(t.Context(), objectprovider.PutObjectRequest{
		Bucket: "b", Key: "k", Body: bytes.NewReader([]byte("v")), Size: 1, ContentType: "text/plain", Metadata: map[string]string{"a": "b"},
	})
	require.NoError(t, err)
	resp, err := store.ListObjects(t.Context(), objectprovider.ListObjectsRequest{Bucket: "b"})
	require.NoError(t, err)
	require.Len(t, resp.Objects, 1)
	assert.Empty(t, resp.Objects[0].ContentType, "S3 listings carry no content type")
	assert.Nil(t, resp.Objects[0].Metadata, "S3 listings carry no user metadata")
	assert.Equal(t, int64(1), resp.Objects[0].Size)
}
