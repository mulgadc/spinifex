package cli_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/operator/cli"
	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/mulgadc/spinifex/spinifex/providers/object/s3compat"
	testpredastore "github.com/mulgadc/spinifex/tests/fixtures/predastore"
)

// hideHostAWSConfig hides the shared AWS files, profile and CA bundle of the
// host, which the store would otherwise read.
func hideHostAWSConfig(t *testing.T) {
	t.Helper()
	absent := filepath.Join(t.TempDir(), "absent")
	t.Setenv("AWS_CONFIG_FILE", absent)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", absent)
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CA_BUNDLE", "")
}

// predastoreCLI runs spx admin s3 against the Predastore fixture, with the
// fixture's credentials and CA and no AWS file of the host.
type predastoreCLI struct {
	fx    *testpredastore.Fixture
	ca    string
	store objectprovider.ObjectStore
}

func newPredastoreCLI(t *testing.T) *predastoreCLI {
	t.Helper()
	if testing.Short() {
		t.Skip("starts a Predastore fixture")
	}
	fx := testpredastore.Start(t)
	hideHostAWSConfig(t)
	t.Setenv("AWS_ACCESS_KEY_ID", fx.AccessKey)
	t.Setenv("AWS_SECRET_ACCESS_KEY", fx.SecretKey)
	ca := os.Getenv("SSL_CERT_FILE")
	require.NotEmpty(t, ca, "the fixture sets SSL_CERT_FILE to its certificate")
	store, err := s3compat.New(t.Context(), s3compat.Config{
		Endpoint: "https://" + fx.Host, Region: fx.Region, CABundle: ca, AccessKey: fx.AccessKey, SecretKey: fx.SecretKey,
	})
	require.NoError(t, err)
	return &predastoreCLI{fx: fx, ca: ca, store: store}
}

func (p *predastoreCLI) run(stdin io.Reader, args ...string) (stdout, stderr string, err error) {
	var out, errOut bytes.Buffer
	full := append([]string{"admin", "s3"}, args...)
	full = append(full, "--endpoint-url", "https://"+p.fx.Host, "--region", p.fx.Region, "--ca-bundle", p.ca)
	err = cli.ExecuteRootStdio(full, stdin, &out, &errOut)
	return out.String(), errOut.String(), err
}

// createBucket uses the S3 API directly: the store refuses CreateBucket in
// us-east-1, the fixture's Region.
func (p *predastoreCLI) createBucket(t *testing.T, name string) {
	t.Helper()
	pem, err := os.ReadFile(p.ca)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(pem))
	client := s3.New(s3.Options{
		Region:       p.fx.Region,
		BaseEndpoint: aws.String("https://" + p.fx.Host),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(p.fx.AccessKey, p.fx.SecretKey, ""),
		HTTPClient: &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
	})
	_, err = client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(name)})
	require.NoError(t, err)
}

type cliObject struct {
	body        string
	contentType string
	metadata    map[string]string
}

var cliObjects = map[string]cliObject{
	"a.txt":           {"alpha", "text/plain", map[string]string{"owner": "ops"}},
	"nested/deep/b":   {"bravo", "application/octet-stream", nil},
	"nested/c.json":   {`{"c":1}`, "application/json", map[string]string{"k": "v"}},
	"empty":           {"", "binary/octet-stream", nil},
	"logs/2026/d.log": {"delta", "text/plain", nil},
}

func (p *predastoreCLI) fill(t *testing.T, bucket string) {
	t.Helper()
	p.createBucket(t, bucket)
	for key, o := range cliObjects {
		_, err := p.store.PutObject(t.Context(), objectprovider.PutObjectRequest{
			Bucket: bucket, Key: key, Body: strings.NewReader(o.body), Size: int64(len(o.body)),
			ContentType: o.contentType, Metadata: o.metadata,
		})
		require.NoError(t, err)
	}
}

func (p *predastoreCLI) object(t *testing.T, bucket, key string) cliObject {
	t.Helper()
	resp, err := p.store.GetObject(t.Context(), objectprovider.GetObjectRequest{Bucket: bucket, Key: key})
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	md := resp.Object.Metadata
	if len(md) == 0 {
		md = nil
	}
	return cliObject{string(body), resp.Object.ContentType, md}
}

func TestS3DumpLoadThroughFileAndRename(t *testing.T) {
	p := newPredastoreCLI(t)
	p.fill(t, "cli-dump-src")
	p.createBucket(t, "cli-dump-copy")
	archive := filepath.Join(t.TempDir(), "src.tar.zst")

	stdout, _, err := p.run(nil, "dump", "s3://cli-dump-src", "-o", archive)
	require.NoError(t, err)
	assert.Contains(t, stdout, "cli-dump-src  5")
	assert.Contains(t, stdout, "Dumped 5 objects")

	_, _, err = p.run(nil, "dump", "s3://cli-dump-src", "-o", archive)
	require.ErrorIs(t, err, s3dump.ErrOutputExists, "a dump never replaces a file")

	stdout, _, err = p.run(nil, "load", archive, "--rename", "cli-dump-src:cli-dump-copy", "--dry-run")
	require.NoError(t, err)
	assert.Contains(t, stdout, "Write: s3://cli-dump-copy/nested/deep/b (5 bytes)")
	assert.Contains(t, stdout, "0 buckets to create, 5 objects to write, 0 to skip")

	stdout, _, err = p.run(nil, "load", archive, "--rename", "cli-dump-src:cli-dump-copy")
	require.NoError(t, err)
	assert.Equal(t, "Loaded 5 objects, skipped 0, created 0 buckets.\n", stdout)
	for key, want := range cliObjects {
		assert.Equal(t, want, p.object(t, "cli-dump-copy", key), key)
	}

	_, _, err = p.run(nil, "load", archive, "--rename", "cli-dump-src:cli-dump-copy")
	require.ErrorIs(t, err, s3dump.ErrConflict)
	stdout, _, err = p.run(nil, "load", archive, "--rename", "cli-dump-src:cli-dump-copy", "--skip-existing")
	require.NoError(t, err)
	assert.Equal(t, "Loaded 0 objects, skipped 5, created 0 buckets.\n", stdout)
}

func TestS3DumpLoadThroughPipe(t *testing.T) {
	p := newPredastoreCLI(t)
	p.fill(t, "cli-pipe-src")
	p.createBucket(t, "cli-pipe-copy")

	archive, summary, err := p.run(nil, "dump", "s3://cli-pipe-src/nested", "--no-compress")
	require.NoError(t, err)
	assert.Contains(t, summary, "Dumped 2 objects", "the summary goes to stderr when the archive goes to stdout")
	ar, err := s3dump.NewReader(strings.NewReader(archive))
	require.NoError(t, err)
	assert.False(t, ar.Compressed())
	ar.Close()

	stdout, _, err := p.run(strings.NewReader(archive), "load", "-", "--rename", "cli-pipe-src:cli-pipe-copy")
	require.NoError(t, err)
	assert.Equal(t, "Loaded 2 objects, skipped 0, created 0 buckets.\n", stdout)
	assert.Equal(t, cliObjects["nested/c.json"], p.object(t, "cli-pipe-copy", "nested/c.json"))
}

func TestS3DumpFiltersKeepTheirOrder(t *testing.T) {
	p := newPredastoreCLI(t)
	p.fill(t, "cli-order-src")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--exclude", "*", "--include", "nested/*"}, "cli-order-src  2"},
		{[]string{"--include", "nested/*", "--exclude", "*"}, "cli-order-src  0"},
		{[]string{"--exclude", "*.txt", "--exclude", "*.log"}, "cli-order-src  3"},
		{[]string{"--exclude", ""}, "cli-order-src  5"},
		{[]string{"--exclude", "*", "--include", ""}, "cli-order-src  0"},
		{nil, "cli-order-src  5"},
	} {
		stdout, _, err := p.run(nil, append([]string{"dump", "s3://cli-order-src", "--dry-run"}, tc.args...)...)
		require.NoError(t, err)
		assert.Contains(t, stdout, tc.want, tc.args)
		assert.Contains(t, stdout, "Dry run: nothing was written.")
	}
}

func TestS3LoadBucketCreationRefusedInUSEast1(t *testing.T) {
	p := newPredastoreCLI(t)
	p.fill(t, "cli-east-src")
	archive, _, err := p.run(nil, "dump", "s3://cli-east-src")
	require.NoError(t, err)

	_, stderr, err := p.run(strings.NewReader(archive), "load", "--rename", "cli-east-src:cli-east-missing")
	require.ErrorIs(t, err, objectprovider.ErrUnsupportedOperation)
	assert.ErrorContains(t, err, "cli-east-missing")
	assert.Contains(t, stderr, "0 objects written")
	_, err = p.store.HeadObject(context.Background(), objectprovider.HeadObjectRequest{Bucket: "cli-east-missing", Key: "a.txt"})
	require.Error(t, err)
}

// slashArchive dumps the keys "dir/" and "dir/file" from an in-memory store,
// which keeps the final "/" as S3 does.
func slashArchive(t *testing.T) []byte {
	t.Helper()
	mem := objectprovider.NewMemoryObjectStore("us-east-1")
	_, err := mem.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: "cli-slash"})
	require.NoError(t, err)
	for _, key := range []string{"dir/", "dir/file"} {
		_, err := mem.PutObject(t.Context(), objectprovider.PutObjectRequest{Bucket: "cli-slash", Key: key, Body: strings.NewReader("")})
		require.NoError(t, err)
	}
	source, err := s3dump.ParseSource("s3://cli-slash")
	require.NoError(t, err)
	plan, err := s3dump.PlanDump(t.Context(), mem, s3dump.DumpOptions{Source: source, Region: "us-east-1", ToolVersion: "test"})
	require.NoError(t, err)
	var buf bytes.Buffer
	_, err = s3dump.WriteDump(t.Context(), mem, plan, &buf, false)
	require.NoError(t, err)
	return buf.Bytes()
}

// The fixture is a Predastore behind --endpoint-url, so the type of the store
// does not show that it drops the final "/".
func TestS3LoadRefusesTrailingSlashKeysOnAnEndpoint(t *testing.T) {
	p := newPredastoreCLI(t)
	p.createBucket(t, "cli-slash-copy")
	archive := slashArchive(t)

	_, _, err := p.run(bytes.NewReader(archive), "load", "-", "--rename", "cli-slash:cli-slash-copy")
	require.ErrorIs(t, err, s3dump.ErrTrailingSlash)
	assert.ErrorContains(t, err, "cli-slash/dir/")
	assert.ErrorContains(t, err, "--endpoint-keeps-trailing-slash")
	_, err = p.store.HeadObject(t.Context(), objectprovider.HeadObjectRequest{Bucket: "cli-slash-copy", Key: "dir/file"})
	require.ErrorIs(t, err, objectprovider.ErrNoSuchKey, "the refusal comes before any write")

	stdout, _, err := p.run(bytes.NewReader(archive), "load", "-", "--rename", "cli-slash:cli-slash-copy", "--exclude", "*/")
	require.NoError(t, err)
	assert.Equal(t, "Loaded 1 objects, skipped 0, created 0 buckets.\n", stdout)
}

func TestS3DumpLoadFlagErrors(t *testing.T) {
	hideHostAWSConfig(t)
	for name, args := range map[string][]string{
		"bad source":                      {"dump", "http://bucket"},
		"bad rename":                      {"load", "--rename", "nocolon", "-"},
		"trailing slash with no endpoint": {"load", "--endpoint-keeps-trailing-slash", "-"},
	} {
		t.Run(name, func(t *testing.T) {
			err := cli.ExecuteRootStdio(append([]string{"admin", "s3"}, args...), strings.NewReader(""), io.Discard, io.Discard)
			require.Error(t, err)
		})
	}
}

func TestLoadDryRunMarksMultipartObjects(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, cli.PrintLoadPlan(&out, &s3dump.LoadPlan{Write: []s3dump.PlannedObject{
		{Bucket: "b", Key: "at-limit", Size: s3dump.MaxSinglePut},
		{Bucket: "b", Key: "above", Size: s3dump.MaxSinglePut + 1},
	}}))
	assert.Contains(t, out.String(), "Write: s3://b/at-limit (5368709120 bytes)\n")
	assert.Contains(t, out.String(), "Write: s3://b/above (5368709121 bytes) (multipart)\n")
}
