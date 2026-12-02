package objectprovider_test

import (
	"context"
	"testing"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/stretchr/testify/require"
)

// tokenlessStore reports a truncated page with no token to resume from.
type tokenlessStore struct {
	*objectprovider.MemoryObjectStore
}

var _ objectprovider.ObjectStore = tokenlessStore{}

func (tokenlessStore) ListObjects(context.Context, objectprovider.ListObjectsRequest) (*objectprovider.ListObjectsResponse, error) {
	return &objectprovider.ListObjectsResponse{
		Objects:     []objectprovider.Object{{Key: "first-page-only"}},
		IsTruncated: true,
	}, nil
}

func TestListAllRefusesTruncationWithoutToken(t *testing.T) {
	store := tokenlessStore{objectprovider.NewMemoryObjectStore("r")}
	objects, _, err := objectprovider.ListAll(t.Context(), store, objectprovider.ListObjectsRequest{Bucket: "b"})
	require.ErrorContains(t, err, "no continuation token")
	require.Nil(t, objects, "a partial listing must not be returned as if complete")
}

func TestListAllReturnsBucketError(t *testing.T) {
	store := objectprovider.NewMemoryObjectStore("r")
	_, _, err := objectprovider.ListAll(t.Context(), store, objectprovider.ListObjectsRequest{Bucket: "absent"})
	require.ErrorIs(t, err, objectprovider.ErrNoSuchBucket)
}

// repeatingStore answers every page with the same continuation token.
type repeatingStore struct {
	*objectprovider.MemoryObjectStore
}

var _ objectprovider.ObjectStore = repeatingStore{}

func (repeatingStore) ListObjects(context.Context, objectprovider.ListObjectsRequest) (*objectprovider.ListObjectsResponse, error) {
	return &objectprovider.ListObjectsResponse{IsTruncated: true, NextContinuationToken: "same"}, nil
}

func TestListAllRefusesATokenThatDoesNotAdvance(t *testing.T) {
	_, _, err := objectprovider.ListAll(t.Context(), repeatingStore{objectprovider.NewMemoryObjectStore("r")}, objectprovider.ListObjectsRequest{Bucket: "b"})
	require.ErrorContains(t, err, "same continuation token")
}

func TestListAllStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := objectprovider.ListAll(ctx, objectprovider.NewMemoryObjectStore("r"), objectprovider.ListObjectsRequest{Bucket: "b"})
	require.ErrorIs(t, err, context.Canceled)
}
