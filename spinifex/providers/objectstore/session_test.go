package objectstore_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tokenSeenBy(t *testing.T, build func(host string) *objectstore.S3ObjectStore) string {
	t.Helper()
	var token string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token = r.Header.Get("X-Amz-Security-Token")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	_, err := build(srv.URL).GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String("k")})
	require.NoError(t, err)
	return token
}

func TestNewS3ObjectStoreWithSession_SendsTheSessionToken(t *testing.T) {
	t.Parallel()
	got := tokenSeenBy(t, func(host string) *objectstore.S3ObjectStore {
		return objectstore.NewS3ObjectStoreWithSession(host, "ap-southeast-2", "AKIAEXAMPLE", "secret", "session-token-value")
	})
	assert.Equal(t, "session-token-value", got)
}

func TestNewS3ObjectStoreFromConfig_SendsNoSessionToken(t *testing.T) {
	t.Parallel()
	got := tokenSeenBy(t, func(host string) *objectstore.S3ObjectStore {
		return objectstore.NewS3ObjectStoreFromConfig(host, "ap-southeast-2", "AKIAEXAMPLE", "secret")
	})
	assert.Empty(t, got)
}
