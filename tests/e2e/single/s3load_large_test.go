//go:build e2e

package single

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/aws-sdk-go/service/s3/s3manager"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// largeObjectSize is above the 5 GiB limit of a single PutObject by one 64
// MiB part and one byte, so the last part is short.
const largeObjectSize = 5<<30 + 64<<20 + 1

// patternReader gives size bytes in which each 1 MiB block holds its own
// index, so a part written at the wrong offset changes the SHA-256.
type patternReader struct {
	off, size int64
}

func (r *patternReader) Read(p []byte) (int, error) {
	if r.off >= r.size {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), r.size-r.off))
	for i := range n {
		pos := r.off + int64(i)
		var word [8]byte
		binary.BigEndian.PutUint64(word[:], uint64(pos>>20))
		p[i] = word[pos%8]
	}
	r.off += int64(n)
	return n, nil
}

// runS3LoadAboveSinglePutLimit dumps and loads an object above 5 GiB. It needs
// about 16 GiB free for Predastore and 5.1 GiB in TMPDIR for the spool, so it
// runs only with SPINIFEX_E2E_LARGE_OBJECT=1.
func runS3LoadAboveSinglePutLimit(t *testing.T, fix *Fixture) {
	if os.Getenv("SPINIFEX_E2E_LARGE_OBJECT") != "1" {
		t.Skip("set SPINIFEX_E2E_LARGE_OBJECT=1 to write an object above 5 GiB")
	}
	host := fix.Env.NodeIPs[0]
	accessKey, secretKey := harness.SystemCredentials(t, fix.Env)
	cli, err := harness.PredastoreS3WithCreds(host, accessKey, secretKey)
	require.NoError(t, err)

	id := time.Now().UnixNano()
	src, dst := fmt.Sprintf("s3dl-large-%d", id), fmt.Sprintf("s3dl-large-copy-%d", id)
	t.Cleanup(func() {
		removeBucket(t, cli, src)
		removeBucket(t, cli, dst)
	})
	const key = "large/object.bin"

	harness.Step(t, "1. write an object above 5 GiB with a multipart upload")
	_, err = cli.CreateBucket(&s3.CreateBucketInput{Bucket: aws.String(src)})
	require.NoError(t, err)
	up := s3manager.NewUploaderWithClient(cli, func(u *s3manager.Uploader) { u.PartSize = 64 << 20 })
	_, err = up.Upload(&s3manager.UploadInput{
		Bucket:      aws.String(src),
		Key:         aws.String(key),
		Body:        &patternReader{size: largeObjectSize},
		ContentType: aws.String("application/x-spinifex-test"),
		Metadata:    aws.StringMap(map[string]string{"purpose": "large-load"}),
	})
	require.NoError(t, err)
	want := patternSHA256(t, largeObjectSize)

	harness.Step(t, "2. dump the bucket to a file")
	archive := filepath.Join(t.TempDir(), "large.tar.zst")
	res := runSpx(t, nil, "admin", "s3", "dump", "s3://"+src, "-o", archive)
	require.Equal(t, 0, res.code)
	assert.Contains(t, res.stdout, "Dumped 1 objects")

	harness.Step(t, "3. load the file into a new bucket")
	start := time.Now()
	res = runSpx(t, nil, "admin", "s3", "load", archive, "--rename", src+":"+dst)
	t.Logf("load took %s", time.Since(start).Round(time.Second))
	require.Equal(t, 0, res.code, "load of an object above 5 GiB")
	assert.Equal(t, "Loaded 1 objects, skipped 0, created 1 buckets.\n", res.stdout)

	harness.Step(t, "4. compare the content type, the metadata and the SHA-256 of the body")
	srcHead, err := cli.HeadObject(&s3.HeadObjectInput{Bucket: aws.String(src), Key: aws.String(key)})
	require.NoError(t, err)
	dstHead, err := cli.HeadObject(&s3.HeadObjectInput{Bucket: aws.String(dst), Key: aws.String(key)})
	require.NoError(t, err)
	assert.Equal(t, int64(largeObjectSize), aws.Int64Value(dstHead.ContentLength))
	assert.Equal(t, aws.StringValue(srcHead.ContentType), aws.StringValue(dstHead.ContentType))
	assert.Equal(t, lowerKeys(srcHead.Metadata), lowerKeys(dstHead.Metadata))
	assert.Equal(t, want, objectSHA256(t, cli, dst, key), "the loaded body")
	t.Logf("source etag %s, loaded etag %s", aws.StringValue(srcHead.ETag), aws.StringValue(dstHead.ETag))
}

func patternSHA256(t *testing.T, size int64) string {
	t.Helper()
	h := sha256.New()
	_, err := io.Copy(h, &patternReader{size: size})
	require.NoError(t, err)
	return hex.EncodeToString(h.Sum(nil))
}

func objectSHA256(t *testing.T, cli *s3.S3, bucket, key string) string {
	t.Helper()
	out, err := cli.GetObjectWithContext(t.Context(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}, request.WithResponseReadTimeout(time.Minute))
	require.NoError(t, err, "get %s/%s", bucket, key)
	defer out.Body.Close()
	h := sha256.New()
	_, err = io.Copy(h, out.Body)
	require.NoError(t, err, "read %s/%s", bucket, key)
	return hex.EncodeToString(h.Sum(nil))
}
