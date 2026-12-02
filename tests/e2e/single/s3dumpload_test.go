//go:build e2e

package single

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// s3DumpObject is one seeded object of the dump and load e2e.
type s3DumpObject struct {
	key         string
	body        []byte
	contentType string
	metadata    map[string]string
}

// spxResult is one spx run with its streams kept apart.
type spxResult struct {
	stdout, stderr string
	code           int
}

func runSpx(t *testing.T, stdin []byte, args ...string) spxResult {
	t.Helper()
	cmd := harness.SpxCmd(args...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	res := spxResult{code: exitCode(t, cmd.Run())}
	res.stdout, res.stderr = out.String(), errOut.String()
	t.Logf("$ spx %s\nexit %d\n--- stdout ---\n%s--- stderr ---\n%s", strings.Join(args, " "), res.code, printable(res.stdout), res.stderr)
	return res
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exitErr):
		return exitErr.ExitCode()
	default:
		t.Fatalf("run spx: %v", err)
		return -1
	}
}

// printable keeps an archive on stdout out of the log.
func printable(s string) string {
	if strings.ContainsRune(s, 0) {
		return fmt.Sprintf("<%d bytes of archive>\n", len(s))
	}
	return s
}

// runS3DumpLoad drives spx admin s3 dump and load against this node's
// Predastore, as the system account that the node config names.
func runS3DumpLoad(t *testing.T, fix *Fixture) {
	host := fix.Env.NodeIPs[0]
	accessKey, secretKey := harness.SystemCredentials(t, fix.Env)
	cli, err := harness.PredastoreS3WithCreds(host, accessKey, secretKey)
	require.NoError(t, err)

	id := time.Now().UnixNano()
	name := func(role string) string { return fmt.Sprintf("s3dl-%s-%d", role, id) }
	srcA, srcB, marker := name("a"), name("b"), name("m")
	copyA, copyB, filtered, piped, markerCopy, slashCopy := name("a-copy"), name("b-copy"), name("f"), name("p"), name("m-copy"), name("s-copy")
	t.Cleanup(func() {
		for _, b := range []string{srcA, srcB, marker, copyA, copyB, filtered, piped, markerCopy, slashCopy} {
			removeBucket(t, cli, b)
		}
	})

	binary := make([]byte, 300_000)
	for i := range binary {
		binary[i] = byte(i*31 + i/7)
	}
	seed := map[string][]s3DumpObject{
		srcA: {
			{key: "a.txt", body: []byte("alpha"), contentType: "text/plain", metadata: map[string]string{"owner": "ops"}},
			{key: "nested/deep/b.bin", body: binary, contentType: "application/octet-stream"},
			{key: "empty", body: []byte{}, contentType: "binary/octet-stream"},
			{key: "logs/x.log", body: []byte("log line\n"), contentType: "text/plain"},
		},
		srcB: {
			{key: "c.json", body: []byte(`{"c":1}`), contentType: "application/json", metadata: map[string]string{"k": "v"}},
		},
	}

	harness.Step(t, "1. seed two buckets as the system account")
	for bucket, objs := range seed {
		_, err := cli.CreateBucket(&s3.CreateBucketInput{Bucket: aws.String(bucket)})
		require.NoError(t, err)
		for _, o := range objs {
			putSeed(t, cli, bucket, o)
		}
	}

	dir := t.TempDir()
	archive := filepath.Join(dir, "two-buckets.tar.zst")
	selectBoth := []string{"--exclude", "*", "--include", srcA + "/*", "--include", srcB + "/*"}

	harness.Step(t, "2. dump both buckets from s3:// with filters")
	res := runSpx(t, nil, append([]string{"admin", "s3", "dump", "s3://", "-o", archive}, selectBoth...)...)
	require.Equal(t, 0, res.code)
	assert.Regexp(t, srcA+`\s+4\s+`, res.stdout)
	assert.Regexp(t, srcB+`\s+1\s+`, res.stdout)
	assert.Contains(t, res.stdout, "Dumped 5 objects")

	res = runSpx(t, nil, append([]string{"admin", "s3", "dump", "s3://", "-o", archive}, selectBoth...)...)
	assert.NotEqual(t, 0, res.code, "a dump never replaces a file")
	assert.Contains(t, res.stderr, "output file exists")

	harness.Step(t, "3. load with --rename into new buckets, then compare every object")
	res = runSpx(t, nil, "admin", "s3", "load", archive, "--rename", srcA+":"+copyA, "--rename", srcB+":"+copyB)
	require.Equal(t, 0, res.code)
	assert.Equal(t, "Loaded 5 objects, skipped 0, created 2 buckets.\n", res.stdout)
	for _, pair := range [][2]string{{srcA, copyA}, {srcB, copyB}} {
		for _, o := range seed[pair[0]] {
			compareObject(t, cli, pair[0], pair[1], o.key)
		}
		assert.Len(t, listKeys(t, cli, pair[1]), len(seed[pair[0]]), pair[1])
	}

	harness.Step(t, "4. load filters select keys by the dumped bucket/key path")
	res = runSpx(t, nil, "admin", "s3", "load", archive, "--exclude", "*", "--include", srcA+"/nested/*", "--rename", srcA+":"+filtered)
	require.Equal(t, 0, res.code)
	assert.Equal(t, "Loaded 1 objects, skipped 0, created 1 buckets.\n", res.stdout)
	assert.Equal(t, []string{"nested/deep/b.bin"}, listKeys(t, cli, filtered))
	compareObject(t, cli, srcA, filtered, "nested/deep/b.bin")

	harness.Step(t, "5. a conflict stops the load, and --skip-existing loads around it")
	res = runSpx(t, nil, "admin", "s3", "load", archive, "--rename", srcA+":"+copyA, "--rename", srcB+":"+copyB)
	assert.NotEqual(t, 0, res.code)
	assert.Contains(t, res.stderr, "5 target objects exist")
	res = runSpx(t, nil, "admin", "s3", "load", archive, "--rename", srcA+":"+filtered, "--rename", srcB+":"+copyB, "--skip-existing")
	require.Equal(t, 0, res.code)
	assert.Equal(t, "Loaded 3 objects, skipped 2, created 0 buckets.\n", res.stdout)
	for _, o := range seed[srcA] {
		compareObject(t, cli, srcA, filtered, o.key)
	}

	harness.Step(t, "6. dump to stdout piped into load from stdin")
	dump := harness.SpxCmd("admin", "s3", "dump", "s3://"+srcA+"/nested")
	load := harness.SpxCmd("admin", "s3", "load", "-", "--rename", srcA+":"+piped)
	// An OS pipe joins the two processes directly, as a shell pipe does, so
	// each one sees the other exit.
	pr, pw, err := os.Pipe()
	require.NoError(t, err)
	dump.Stdout, load.Stdin = pw, pr
	var dumpErr, loadOut, loadErr bytes.Buffer
	dump.Stderr, load.Stdout, load.Stderr = &dumpErr, &loadOut, &loadErr
	require.NoError(t, load.Start())
	require.NoError(t, dump.Start())
	require.NoError(t, pr.Close())
	require.NoError(t, pw.Close())
	dumpCode, loadCode := exitCode(t, dump.Wait()), exitCode(t, load.Wait())
	t.Logf("$ spx admin s3 dump s3://%s/nested | spx admin s3 load - --rename %s:%s\ndump exit %d, stderr:\n%sload exit %d, stdout:\n%sstderr:\n%s",
		srcA, srcA, piped, dumpCode, dumpErr.String(), loadCode, loadOut.String(), loadErr.String())
	require.Equal(t, 0, dumpCode)
	require.Equal(t, 0, loadCode)
	assert.Contains(t, dumpErr.String(), "Dumped 1 objects", "the summary goes to stderr when the archive goes to stdout")
	assert.Equal(t, "Loaded 1 objects, skipped 0, created 1 buckets.\n", loadOut.String())
	compareObject(t, cli, srcA, piped, "nested/deep/b.bin")

	harness.Step(t, "7. a directory marker key: Predastore drops the final /, so load refuses such a key")
	_, err = cli.CreateBucket(&s3.CreateBucketInput{Bucket: aws.String(marker)})
	require.NoError(t, err)
	putSeed(t, cli, marker, s3DumpObject{key: "dir/", body: []byte{}})
	putSeed(t, cli, marker, s3DumpObject{key: "dir/file", body: []byte("in dir")})
	logListing(t, cli, marker)
	markerArchive := filepath.Join(dir, "marker.tar.zst")
	runSpx(t, nil, "admin", "s3", "dump", "s3://"+marker, "-o", markerArchive)
	runSpx(t, nil, "admin", "s3", "load", markerArchive, "--rename", marker+":"+markerCopy)
	logListing(t, cli, markerCopy)

	// Predastore cannot hold "dir/", so an archive from another store that has
	// one is refused before any write, and --exclude "*/" loads the rest.
	slashArchive := filepath.Join(dir, "slash.tar")
	writeSlashArchive(t, slashArchive)
	res = runSpx(t, nil, "admin", "s3", "load", slashArchive, "--rename", "slash:"+slashCopy)
	assert.NotEqual(t, 0, res.code)
	assert.Contains(t, res.stderr, "the store can drop the final / of a key")
	assert.Contains(t, res.stderr, "slash/dir/")
	_, err = cli.HeadBucket(&s3.HeadBucketInput{Bucket: aws.String(slashCopy)})
	require.Error(t, err, "the refused load creates no bucket")
	res = runSpx(t, nil, "admin", "s3", "load", slashArchive, "--rename", "slash:"+slashCopy, "--exclude", "*/")
	require.Equal(t, 0, res.code)
	assert.Equal(t, "Loaded 1 objects, skipped 0, created 1 buckets.\n", res.stdout)
	logListing(t, cli, slashCopy)

	harness.Step(t, "8. spx admin s3 status, and the deprecated spx admin storage status")
	status := runSpx(t, nil, "admin", "s3", "status")
	assert.Equal(t, 0, status.code, "the store is healthy")
	assert.Contains(t, status.stdout, "Health:")
	legacy := runSpx(t, nil, "admin", "storage", "status")
	assert.Equal(t, status.code, legacy.code, "the deprecated command keeps its exit status")
	assert.Equal(t, "spx admin storage status is deprecated; use spx admin s3 status\n", legacy.stderr, "the note is on stderr only")
	assert.NotContains(t, legacy.stdout, "deprecated")
}

// writeSlashArchive dumps a bucket with the keys "dir/" and "dir/file" from an
// in-memory store, which keeps the final "/" as S3 does.
func writeSlashArchive(t *testing.T, path string) {
	t.Helper()
	mem := objectprovider.NewMemoryObjectStore("us-east-1")
	_, err := mem.CreateBucket(t.Context(), objectprovider.CreateBucketRequest{Bucket: "slash"})
	require.NoError(t, err)
	for key, body := range map[string]string{"dir/": "", "dir/file": "in dir"} {
		_, err := mem.PutObject(t.Context(), objectprovider.PutObjectRequest{
			Bucket: "slash", Key: key, Body: strings.NewReader(body), Size: int64(len(body)),
		})
		require.NoError(t, err)
	}
	source, err := s3dump.ParseSource("s3://slash")
	require.NoError(t, err)
	plan, err := s3dump.PlanDump(t.Context(), mem, s3dump.DumpOptions{Source: source, Region: "us-east-1", ToolVersion: "e2e"})
	require.NoError(t, err)
	_, err = s3dump.DumpToFile(t.Context(), mem, plan, path, false, nil)
	require.NoError(t, err)
}

func putSeed(t *testing.T, cli *s3.S3, bucket string, o s3DumpObject) {
	t.Helper()
	in := &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(o.key), Body: bytes.NewReader(o.body)}
	if o.contentType != "" {
		in.ContentType = aws.String(o.contentType)
	}
	if len(o.metadata) > 0 {
		in.Metadata = aws.StringMap(o.metadata)
	}
	_, err := cli.PutObject(in)
	require.NoError(t, err, "put %s/%s", bucket, o.key)
}

// compareObject requires the copy to have the body, size, content type and
// user metadata of the source.
func compareObject(t *testing.T, cli *s3.S3, srcBucket, dstBucket, key string) {
	t.Helper()
	src, srcBody := getObject(t, cli, srcBucket, key)
	dst, dstBody := getObject(t, cli, dstBucket, key)
	assert.True(t, bytes.Equal(srcBody, dstBody), "%s/%s: the body differs from %s", dstBucket, key, srcBucket)
	assert.Equal(t, aws.Int64Value(src.ContentLength), aws.Int64Value(dst.ContentLength), "%s/%s size", dstBucket, key)
	assert.Equal(t, aws.StringValue(src.ContentType), aws.StringValue(dst.ContentType), "%s/%s content type", dstBucket, key)
	assert.Equal(t, lowerKeys(src.Metadata), lowerKeys(dst.Metadata), "%s/%s metadata", dstBucket, key)
	t.Logf("head-object %s/%s: size %d, type %q, metadata %v, etag %s (source etag %s)", dstBucket, key,
		aws.Int64Value(dst.ContentLength), aws.StringValue(dst.ContentType), lowerKeys(dst.Metadata),
		aws.StringValue(dst.ETag), aws.StringValue(src.ETag))
}

func getObject(t *testing.T, cli *s3.S3, bucket, key string) (*s3.HeadObjectOutput, []byte) {
	t.Helper()
	head, err := cli.HeadObject(&s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err, "head %s/%s", bucket, key)
	out, err := cli.GetObject(&s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err, "get %s/%s", bucket, key)
	defer out.Body.Close()
	var body bytes.Buffer
	_, err = body.ReadFrom(out.Body)
	require.NoError(t, err)
	return head, body.Bytes()
}

func lowerKeys(md map[string]*string) map[string]string {
	out := map[string]string{}
	for k, v := range md {
		out[strings.ToLower(k)] = aws.StringValue(v)
	}
	return out
}

func listKeys(t *testing.T, cli *s3.S3, bucket string) []string {
	t.Helper()
	var keys []string
	err := cli.ListObjectsV2Pages(&s3.ListObjectsV2Input{Bucket: aws.String(bucket)}, func(page *s3.ListObjectsV2Output, _ bool) bool {
		for _, o := range page.Contents {
			keys = append(keys, aws.StringValue(o.Key))
		}
		return true
	})
	require.NoError(t, err, "list %s", bucket)
	return keys
}

func logListing(t *testing.T, cli *s3.S3, bucket string) {
	t.Helper()
	out, err := cli.ListObjectsV2(&s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	if err != nil {
		t.Logf("list-objects-v2 %s: %v", bucket, err)
		return
	}
	var lines []string
	for _, o := range out.Contents {
		lines = append(lines, fmt.Sprintf("%q size=%d", aws.StringValue(o.Key), aws.Int64Value(o.Size)))
	}
	t.Logf("list-objects-v2 %s returns %d keys: %s", bucket, len(lines), strings.Join(lines, ", "))
}

// removeBucket deletes every object of bucket, then the bucket. A bucket that
// the test did not reach does not exist, and that is not an error.
func removeBucket(t *testing.T, cli *s3.S3, bucket string) {
	t.Helper()
	err := cli.ListObjectsV2Pages(&s3.ListObjectsV2Input{Bucket: aws.String(bucket)}, func(page *s3.ListObjectsV2Output, _ bool) bool {
		for _, o := range page.Contents {
			if _, err := cli.DeleteObject(&s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: o.Key}); err != nil {
				t.Logf("cleanup: delete %s/%s: %v", bucket, aws.StringValue(o.Key), err)
			}
		}
		return true
	})
	if err != nil {
		if !strings.Contains(err.Error(), "NoSuchBucket") {
			t.Logf("cleanup: list %s: %v", bucket, err)
		}
		return
	}
	// A marker key that the listing reports without its slash is not deleted
	// by the loop above.
	_, _ = cli.DeleteObject(&s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String("dir/")})
	if _, err := cli.DeleteBucket(&s3.DeleteBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Errorf("cleanup: delete bucket %s: %v", bucket, err)
	}
}
