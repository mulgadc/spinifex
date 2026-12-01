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
	if part <= 0 {
		part = 1 << 62
	}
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
	mu      sync.Mutex
	objects map[string][]byte
	tags    map[string][]s3types.Tag
	part    int64
	tagsOff bool
	// puts holds the If-None-Match header of each PutObject.
	puts []string
	// refuse makes a PutObject fail with this error.
	refuse map[string]error
	// badETag makes PutObject answer an ETag that is not the MD5.
	badETag bool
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
	b := f.objects[aws.ToString(in.Key)]
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(b)), ContentLength: aws.Int64(int64(len(b))), ContentType: aws.String("image/svg+xml")}, nil
}

func (f *fakeS3) GetObjectTagging(_ context.Context, in *s3.GetObjectTaggingInput, _ ...func(*s3.Options)) (*s3.GetObjectTaggingOutput, error) {
	return &s3.GetObjectTaggingOutput{TagSet: f.tags[aws.ToString(in.Key)]}, nil
}

func (f *fakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.mu.Lock()
	f.puts = append(f.puts, aws.ToString(in.IfNoneMatch))
	err := f.refuse[aws.ToString(in.Key)]
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	b, _ := io.ReadAll(in.Body)
	f.mu.Lock()
	f.objects[aws.ToString(in.Key)] = b
	f.mu.Unlock()
	if f.badETag {
		return &s3.PutObjectOutput{ETag: aws.String(`"00000000000000000000000000000000"`)}, nil
	}
	return &s3.PutObjectOutput{ETag: aws.String(etagOf(b, 1<<62))}, nil
}

func (f *fakeS3) PutObjectTagging(context.Context, *s3.PutObjectTaggingInput, ...func(*s3.Options)) (*s3.PutObjectTaggingOutput, error) {
	if f.tagsOff {
		return nil, &smithy.GenericAPIError{Code: "NotImplemented"}
	}
	return &s3.PutObjectTaggingOutput{}, nil
}

func newDst() *fakeS3 { return &fakeS3{objects: map[string][]byte{}} }

func TestObjectCopyIsCreateOnly(t *testing.T) {
	big := bytes.Repeat([]byte("abcdefgh"), 5<<10) // 40 KiB, uploaded to AWS in 16 KiB parts
	src := &fakeS3{part: 16 << 10, objects: map[string][]byte{"a.svg": []byte("<svg/>"), "big.bin": big, "empty": {}},
		tags: map[string][]s3types.Tag{"a.svg": {{Key: aws.String("k"), Value: aws.String("v")}}}}
	dst := newDst()
	dst.tagsOff = true
	st, err := ObjectCopy{Source: src, Target: dst, Workers: 2}.Run(context.Background(), "src", "dst")
	require.NoError(t, err)
	assert.Equal(t, int64(3), st.Done)
	assert.Equal(t, int64(2), st.ETagMatched, "the multipart ETag of AWS cannot match")
	assert.Equal(t, int64(1), st.Multipart)
	assert.Equal(t, int64(1), st.TagsNotCopied)
	assert.Equal(t, big, dst.objects["big.bin"])
	assert.Equal(t, "<svg/>", string(dst.objects["a.svg"]))
	assert.Equal(t, []string{"*", "*", "*"}, dst.puts, "every write carries If-None-Match: *")
	require.Len(t, st.Notes, 1)
	assert.Contains(t, st.Notes[0], "big.bin")
}

func TestObjectCopyKeepsTheObjectOfAnotherWriter(t *testing.T) {
	src := &fakeS3{objects: map[string][]byte{"mine": []byte("a"), "taken": []byte("b")}}
	dst := newDst()
	dst.refuse = map[string]error{"taken": &smithy.GenericAPIError{Code: "PreconditionFailed"}}
	st, err := ObjectCopy{Source: src, Target: dst, Workers: 1}.Run(context.Background(), "src", "dst")
	require.NoError(t, err)
	assert.Equal(t, int64(1), st.Done)
	assert.Equal(t, int64(1), st.Conflicts)
	_, wrote := dst.objects["taken"]
	assert.False(t, wrote, "the object of the other writer stays")
	require.Len(t, st.Notes, 1)
	assert.Contains(t, st.Notes[0], "taken")
}

func TestObjectCopyFailsWhenTheTargetCannotEvaluateTheHeader(t *testing.T) {
	src := &fakeS3{objects: map[string][]byte{"a": []byte("a")}}
	dst := newDst()
	dst.refuse = map[string]error{"a": &smithy.GenericAPIError{Code: "NotImplemented"}}
	_, err := ObjectCopy{Source: src, Target: dst, Workers: 1}.Run(context.Background(), "src", "dst")
	require.ErrorIs(t, err, ErrConditionalUnsupported)
}

func TestObjectCopySkipsAnObjectAboveTheSingleWriteLimit(t *testing.T) {
	src := &fakeS3{objects: map[string][]byte{"small": []byte("12"), "huge": []byte("123456789")}}
	dst := newDst()
	st, err := ObjectCopy{Source: src, Target: dst, Workers: 1, MaxObject: 5}.Run(context.Background(), "src", "dst")
	require.NoError(t, err)
	assert.Equal(t, int64(1), st.TooLarge)
	assert.Equal(t, int64(1), st.Done)
	assert.NotContains(t, dst.objects, "huge")
	require.Len(t, st.Notes, 1)
	assert.Contains(t, st.Notes[0], "huge")
}

func TestObjectCopyFailsOnAnETagThatIsNotTheStreamedMD5(t *testing.T) {
	src := &fakeS3{objects: map[string][]byte{"a": []byte("a")}}
	dst := newDst()
	dst.badETag = true
	_, err := ObjectCopy{Source: src, Target: dst, Workers: 1}.Run(context.Background(), "src", "dst")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "differs from the MD5")
}
