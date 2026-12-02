package objectprovider_test

import (
	"context"
	"testing"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/stretchr/testify/assert"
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

// cyclingStore answers each page with the next token of tokens, in a cycle.
type cyclingStore struct {
	*objectprovider.MemoryObjectStore

	tokens []string
	calls  int
}

var _ objectprovider.ObjectStore = (*cyclingStore)(nil)

func (s *cyclingStore) ListObjects(context.Context, objectprovider.ListObjectsRequest) (*objectprovider.ListObjectsResponse, error) {
	token := s.tokens[s.calls%len(s.tokens)]
	s.calls++
	return &objectprovider.ListObjectsResponse{IsTruncated: true, NextContinuationToken: token}, nil
}

func TestListAllRefusesARepeatedToken(t *testing.T) {
	for name, tokens := range map[string][]string{"same": {"same"}, "alternating": {"a", "b"}} {
		t.Run(name, func(t *testing.T) {
			store := &cyclingStore{MemoryObjectStore: objectprovider.NewMemoryObjectStore("r"), tokens: tokens}
			_, _, err := objectprovider.ListAll(t.Context(), store, objectprovider.ListObjectsRequest{Bucket: "b"})
			require.ErrorContains(t, err, "already used")
			assert.Equal(t, len(tokens)+1, store.calls)
		})
	}
}

func TestListAllStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := objectprovider.ListAll(ctx, objectprovider.NewMemoryObjectStore("r"), objectprovider.ListObjectsRequest{Bucket: "b"})
	require.ErrorIs(t, err, context.Canceled)
}
