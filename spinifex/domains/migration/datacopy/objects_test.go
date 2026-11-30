package datacopy

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3 ETags are MD5
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func etagOf(data []byte, part int64) string {
	if int64(len(data)) <= part {
		s := md5.Sum(data) //nolint:gosec // S3 ETag
		return `"` + hex.EncodeToString(s[:]) + `"`
	}
	var all []byte
	n := 0
	for off := int64(0); off < int64(len(data)); off += part {
		s := md5.Sum(data[off:min(off+part, int64(len(data)))]) //nolint:gosec // S3 ETag
		all = append(all, s[:]...)
		n++
	}
	s := md5.Sum(all) //nolint:gosec // S3 ETag
	return fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(s[:]), n)
}

type fakeS3 struct {
	mu       sync.Mutex
	objects  map[string][]byte
	tags     map[string][]s3types.Tag
	part     int64
	parts    map[string]map[int32][]byte
	tagsOff  bool
}

func (f *fakeS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	var keys []string
	for k := range f.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(false)}
	for _, k := range keys {
		out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k), Size: aws.Int64(int64(len(f.objects[k]))), ETag: aws.String(etagOf(f.objects[k], f.part))})
	}
	return out, nil
}
func (f *fakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(f.objects[aws.ToString(in.Key)])), ContentType: aws.String("image/svg+xml")}, nil
}
func (f *fakeS3) GetObjectTagging(_ context.Context, in *s3.GetObjectTaggingInput, _ ...func(*s3.Options)) (*s3.GetObjectTaggingOutput, error) {
	return &s3.GetObjectTaggingOutput{TagSet: f.tags[aws.ToString(in.Key)]}, nil
}
func (f *fakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	b, _ := io.ReadAll(in.Body)
	f.mu.Lock()
	f.objects[aws.ToString(in.Key)] = b
	f.mu.Unlock()
	return &s3.PutObjectOutput{ETag: aws.String(etagOf(b, 1<<62))}, nil
}
func (f *fakeS3) PutObjectTagging(context.Context, *s3.PutObjectTaggingInput, ...func(*s3.Options)) (*s3.PutObjectTaggingOutput, error) {
	if f.tagsOff {
		return nil, &smithy.GenericAPIError{Code: "NotImplemented"}
	}
	return &s3.PutObjectTaggingOutput{}, nil
}
func (f *fakeS3) CreateMultipartUpload(context.Context, *s3.CreateMultipartUploadInput, ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	return &s3.CreateMultipartUploadOutput{UploadId: aws.String("u1")}, nil
}
func (f *fakeS3) UploadPart(_ context.Context, in *s3.UploadPartInput, _ ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	b, _ := io.ReadAll(in.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.parts[aws.ToString(in.Key)] == nil {
		f.parts[aws.ToString(in.Key)] = map[int32][]byte{}
	}
	f.parts[aws.ToString(in.Key)][aws.ToInt32(in.PartNumber)] = b
	return &s3.UploadPartOutput{ETag: aws.String("p")}, nil
}
func (f *fakeS3) CompleteMultipartUpload(_ context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []byte
	for _, p := range in.MultipartUpload.Parts {
		all = append(all, f.parts[aws.ToString(in.Key)][aws.ToInt32(p.PartNumber)]...)
	}
	f.objects[aws.ToString(in.Key)] = all
	return &s3.CompleteMultipartUploadOutput{ETag: aws.String(etagOf(all, int64(len(f.parts[aws.ToString(in.Key)][1]))))}, nil
}
func (f *fakeS3) AbortMultipartUpload(context.Context, *s3.AbortMultipartUploadInput, ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	return &s3.AbortMultipartUploadOutput{}, nil
}

func TestObjectCopy(t *testing.T) {
	big := bytes.Repeat([]byte("abcdefgh"), 5<<10) // 40 KiB, three 16 KiB parts
	src := &fakeS3{part: 16 << 10, objects: map[string][]byte{"a.svg": []byte("<svg/>"), "big.bin": big, "empty": {}},
		tags: map[string][]s3types.Tag{"a.svg": {{Key: aws.String("k"), Value: aws.String("v")}}}}
	dst := &fakeS3{objects: map[string][]byte{}, parts: map[string]map[int32][]byte{}, tagsOff: true}
	st, err := ObjectCopy{Source: src, Target: dst, Workers: 2, PartSize: 16 << 10}.Run(context.Background(), "src", "dst")
	require.NoError(t, err)
	assert.Equal(t, int64(3), st.Done)
	assert.Equal(t, int64(3), st.ETagMatched)
	assert.Equal(t, int64(1), st.Multipart)
	assert.Equal(t, int64(1), st.TagsNotCopied)
	assert.Equal(t, big, dst.objects["big.bin"])
	assert.Equal(t, "<svg/>", string(dst.objects["a.svg"]))
}
