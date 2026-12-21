package s3compat_test

import (
	"fmt"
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

// isolateAWSConfig points the SDK at empty config files, so that only the
// variables of the test supply credentials and settings.
func isolateAWSConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", dir+"/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", dir+"/credentials")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CA_BUNDLE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	return dir
}

func TestChainCredentialsWithAWSCABundle(t *testing.T) {
	fx := testpredastore.Start(t)
	isolateAWSConfig(t)
	t.Setenv("AWS_CA_BUNDLE", os.Getenv("SSL_CERT_FILE"))
	t.Setenv("AWS_ACCESS_KEY_ID", fx.AccessKey)
	t.Setenv("AWS_SECRET_ACCESS_KEY", fx.SecretKey)

	store, err := s3compat.New(t.Context(), s3compat.Config{Endpoint: fx.Host, Region: fx.Region})
	require.NoError(t, err)
	status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err)
	assert.Equal(t, objectprovider.HealthHealthy, status.Health, "%+v", status.Details)
}

func TestProfileWithCABundle(t *testing.T) {
	fx := testpredastore.Start(t)
	dir := isolateAWSConfig(t)
	require.NoError(t, os.WriteFile(dir+"/config", []byte("[profile objtest]\nca_bundle = "+os.Getenv("SSL_CERT_FILE")+"\n"), 0o600))
	require.NoError(t, os.WriteFile(dir+"/credentials", []byte("[objtest]\naws_access_key_id = "+fx.AccessKey+"\naws_secret_access_key = "+fx.SecretKey+"\n"), 0o600))

	store, err := s3compat.New(t.Context(), s3compat.Config{Endpoint: fx.Host, Region: fx.Region, Profile: "objtest"})
	require.NoError(t, err)
	status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err)
	assert.Equal(t, objectprovider.HealthHealthy, status.Health, "%+v", status.Details)
}

func TestEndpointPathTokenNotShown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	store, err := s3compat.New(t.Context(), s3compat.Config{Endpoint: "http://" + addr + "/tok-123/", Region: "eu-west-1", AccessKey: "AKID", SecretKey: "secret"})
	require.NoError(t, err)
	status, err := store.GetStatus(t.Context(), objectprovider.GetStatusRequest{})
	require.NoError(t, err)
	assert.Equal(t, "http://"+addr, status.Endpoint)
	assert.NotContains(t, fmt.Sprintf("%+v", *status), "tok-123")

	_, err = store.DeleteObject(t.Context(), objectprovider.DeleteObjectRequest{Bucket: "bucket", Key: "key"})
	require.ErrorIs(t, err, objectprovider.ErrUnavailable)
	assert.Contains(t, err.Error(), addr, "the error still names the endpoint host")
	assert.NotContains(t, err.Error(), "tok-123")
}
