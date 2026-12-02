// Package objecttest has test helpers for the object store implementations.
package objecttest

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	testpredastore "github.com/mulgadc/spinifex/tests/fixtures/predastore"
)

// MakeBucket returns a function that creates a bucket on the fixture with a
// plain S3 client. The fixture Region is us-east-1, where the stores refuse
// CreateBucket, so the conformance suite needs another way to make buckets.
func MakeBucket(fx *testpredastore.Fixture) func(t *testing.T, name string) {
	client := s3.New(s3.Options{
		Region:       fx.Region,
		BaseEndpoint: aws.String("https://" + fx.Host),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(fx.AccessKey, fx.SecretKey, ""),
	})
	return func(t *testing.T, name string) {
		t.Helper()
		if _, err := client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
			t.Fatalf("create bucket %s on the Predastore fixture: %v", name, err)
		}
	}
}
