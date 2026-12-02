package s3compat_test

import (
	"net"
	"os"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/mulgadc/spinifex/spinifex/providers/object/conformance"
	"github.com/mulgadc/spinifex/spinifex/providers/object/s3compat"
	testpredastore "github.com/mulgadc/spinifex/tests/fixtures/predastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fixtureStore(t *testing.T, secretKey string) (*s3compat.Store, *testpredastore.Fixture) {
	t.Helper()
	fx := testpredastore.Start(t)
	store, err := s3compat.New(t.Context(), s3compat.Config{
		Endpoint:  fx.Host,
		Region:    fx.Region,
		CABundle:  os.Getenv("SSL_CERT_FILE"),
		AccessKey: fx.AccessKey,
		SecretKey: secretKey,
	})
	require.NoError(t, err)
	return store, fx
}

func TestStoreConformanceAgainstPredastore(t *testing.T) {
	store, fx := fixtureStore(t, testpredastore.SecretKey)
	conformance.RunSuite(t, conformance.Harness{Store: store, MakeBucket: makeBucket(fx)})
}

func TestGetStatusClosedPortIsUnavailable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	store, err := s3compat.New(t.Context(), s3compat.Config{Endpoint: "http://" + addr, Region: "eu-west-1", AccessKey: "AKID", SecretKey: "secret"})
	require.NoError(t, err)
	status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err, "an unreachable store is a status, not an error")
	assert.Equal(t, objectprovider.HealthUnavailable, status.Health, "%+v", status.Details)
	assert.Equal(t, "http://"+addr, status.Endpoint)
	require.Len(t, status.Details, 1)
	assert.NotEmpty(t, status.Details[0].Fields)
}

func TestGetStatusBadCredentialsIsDegraded(t *testing.T) {
	store, _ := fixtureStore(t, "not-the-secret")
	status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err)
	assert.Equal(t, objectprovider.HealthDegraded, status.Health)
	for _, section := range status.Details {
		for _, field := range section.Fields {
			assert.NotContains(t, field.Value, "not-the-secret", "a status must not show the secret key")
		}
	}
}

func TestNewRefusesIncompleteConfig(t *testing.T) {
	_, err := s3compat.New(t.Context(), s3compat.Config{Endpoint: "http://127.0.0.1:1"})
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument, "Region is required")
	_, err = s3compat.New(t.Context(), s3compat.Config{Region: "r", AccessKey: "AKID"})
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument, "a secret key is required with an access key")

	bundle := t.TempDir() + "/bundle.pem"
	require.NoError(t, os.WriteFile(bundle, []byte("not a certificate"), 0o600))
	_, err = s3compat.New(t.Context(), s3compat.Config{Region: "r", CABundle: bundle})
	require.ErrorIs(t, err, objectprovider.ErrInvalidArgument)
	_, err = s3compat.New(t.Context(), s3compat.Config{Region: "r", CABundle: t.TempDir() + "/absent.pem"})
	require.ErrorContains(t, err, "read CA bundle")
}

// makeBucket creates a bucket on the fixture with a plain S3 client. The
// fixture Region is us-east-1, where the stores refuse CreateBucket.
func makeBucket(fx *testpredastore.Fixture) func(t *testing.T, name string) {
	client := s3.New(s3.Options{
		Region:       fx.Region,
		BaseEndpoint: aws.String("https://" + fx.Host),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(fx.AccessKey, fx.SecretKey, ""),
	})
	return func(t *testing.T, name string) {
		t.Helper()
		_, err := client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(name)})
		require.NoError(t, err, "create bucket %s on the Predastore fixture", name)
	}
}
