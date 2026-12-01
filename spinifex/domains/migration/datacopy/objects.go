package datacopy

import (
	"context"
	"crypto/md5" //nolint:gosec // S3 ETags are MD5
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// ObjectSource is the part of the S3 client that reads the AWS bucket.
type ObjectSource interface {
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	GetObjectTagging(ctx context.Context, in *s3.GetObjectTaggingInput, optFns ...func(*s3.Options)) (*s3.GetObjectTaggingOutput, error)
}

// ObjectTarget is the part of the S3 client that writes the Spinifex bucket.
// It has no multipart call: every object is one create-only PutObject.
type ObjectTarget interface {
	PutObject(ctx context.Context, in *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	PutObjectTagging(ctx context.Context, in *s3.PutObjectTaggingInput, optFns ...func(*s3.Options)) (*s3.PutObjectTaggingOutput, error)
}

var (
	_ ObjectSource = (*s3.Client)(nil)
	_ ObjectTarget = (*s3.Client)(nil)
)

// MaxSingleObject is the largest object one PutObject can carry.
const MaxSingleObject = 5 << 30

// maxNotes bounds the per-object differences a pass keeps.
const maxNotes = 20

// ErrConditionalUnsupported means the target cannot make a write create-only.
var ErrConditionalUnsupported = errors.New("the target cannot evaluate If-None-Match, so a write cannot be create-only")

// ObjectStats counts the progress of one bucket copy.
type ObjectStats struct {
	Objects       int64 `json:"objects"`
	Done          int64 `json:"done"`
	BytesTotal    int64 `json:"bytesTotal"`
	BytesDone     int64 `json:"bytesDone"`
	ETagMatched   int64 `json:"etagMatched"`
	TagsCopied    int64 `json:"tagsCopied"`
	TagsNotCopied int64 `json:"tagsNotCopied"`
	// Multipart counts objects that AWS uploaded in parts. Their ETag differs
	// in Spinifex.
	Multipart int64 `json:"multipart"`
	// Conflicts counts keys that another writer made first; they stay as they are.
	Conflicts int64 `json:"conflicts"`
	// TooLarge counts objects above MaxSingleObject, which this pass does not copy.
	TooLarge int64 `json:"tooLarge"`
	// Notes names the first objects that differ, up to a bound.
	Notes []string `json:"notes,omitempty"`
}

// ObjectCopy copies every current object of one bucket in one pass. Each
// object is one PutObject with If-None-Match, so no write replaces an object.
type ObjectCopy struct {
	Source  ObjectSource
	Target  ObjectTarget
	Workers int
	// MaxObject overrides MaxSingleObject.
	MaxObject int64
	Progress  func(ObjectStats)
}

type srcObject struct {
	key  string
	size int64
	etag string
}

// Run copies srcBucket into dstBucket, which must exist.
func (c ObjectCopy) Run(ctx context.Context, srcBucket, dstBucket string) (ObjectStats, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	limit := c.MaxObject
	if limit <= 0 {
		limit = MaxSingleObject
	}
	var st ObjectStats
	var objs []srcObject
	var token *string
	for {
		out, err := c.Source.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(srcBucket), ContinuationToken: token})
		if err != nil {
			return st, fmt.Errorf("list %s: %w", srcBucket, err)
		}
		for _, o := range out.Contents {
			objs = append(objs, srcObject{key: aws.ToString(o.Key), size: aws.ToInt64(o.Size), etag: aws.ToString(o.ETag)})
			st.BytesTotal += aws.ToInt64(o.Size)
		}
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		token = out.NextContinuationToken
	}
	st.Objects = int64(len(objs))

	var (
		done, bytesDone, etagOK, tagsOK, tagsNo, multi, conflicts, tooLarge atomic.Int64
		notesMu                                                          sync.Mutex
		notes                                                            []string
		errOnce                                                          sync.Once
		firstErr                                                         error
		wg                                                               sync.WaitGroup
	)
	note := func(msg string) {
		notesMu.Lock()
		defer notesMu.Unlock()
		if len(notes) < maxNotes {
			notes = append(notes, msg)
		}
	}
	snapshot := func() ObjectStats {
		s := st
		s.Done, s.BytesDone, s.ETagMatched = done.Load(), bytesDone.Load(), etagOK.Load()
		s.TagsCopied, s.TagsNotCopied, s.Multipart = tagsOK.Load(), tagsNo.Load(), multi.Load()
		s.Conflicts, s.TooLarge = conflicts.Load(), tooLarge.Load()
		notesMu.Lock()
		s.Notes = append([]string(nil), notes...)
		notesMu.Unlock()
		return s
	}
	jobs := make(chan srcObject)
	for range max(c.Workers, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for o := range jobs {
				res, err := c.copyOne(ctx, srcBucket, dstBucket, o, limit)
				if err != nil {
					errOnce.Do(func() { firstErr = fmt.Errorf("object %s: %w", o.key, err); cancel() })
					return
				}
				if res.multipart {
					multi.Add(1)
					note(fmt.Sprintf("%s: AWS uploaded it in parts, so its ETag differs in Spinifex; the content is the same", o.key))
				}
				switch {
				case res.conflict:
					conflicts.Add(1)
					note(o.key + ": another writer made the key first; the object is not replaced")
				case res.tooLarge:
					tooLarge.Add(1)
					note(o.key + ": larger than 5 GiB; copy it with the customer-run copy")
				default:
					if res.etagMatch {
						etagOK.Add(1)
					}
					tagsOK.Add(res.tagsCopied)
					tagsNo.Add(res.tagsSkipped)
					done.Add(1)
					bytesDone.Add(o.size)
				}
				if c.Progress != nil {
					c.Progress(snapshot())
				}
			}
		}()
	}
feed:
	for _, o := range objs {
		select {
		case jobs <- o:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return snapshot(), firstErr
	}
	return snapshot(), ctx.Err()
}

type copied struct {
	multipart   bool
	etagMatch   bool
	conflict    bool
	tooLarge    bool
	tagsCopied  int64
	tagsSkipped int64
}

// md5Reader counts and hashes the bytes that pass through it.
type md5Reader struct {
	r io.Reader
	h hash.Hash
	n int64
}

func (m *md5Reader) Read(p []byte) (int, error) {
	n, err := m.r.Read(p)
	m.h.Write(p[:n])
	m.n += int64(n)
	return n, err
}

func (c ObjectCopy) copyOne(ctx context.Context, sb, db string, o srcObject, limit int64) (copied, error) {
	var res copied
	res.multipart = strings.Contains(o.etag, "-")
	if o.size > limit {
		res.tooLarge = true
		return res, nil
	}
	g, err := c.Source.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(sb), Key: aws.String(o.key)})
	if err != nil {
		return res, fmt.Errorf("get: %w", err)
	}
	defer func() { _ = g.Body.Close() }()
	body := &md5Reader{r: g.Body, h: md5.New()} //nolint:gosec // S3 ETags are MD5
	length := o.size
	if g.ContentLength != nil {
		length = *g.ContentLength
	}
	p, err := c.Target.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(db), Key: aws.String(o.key), Body: body,
		ContentLength: aws.Int64(length), IfNoneMatch: aws.String("*"), ContentType: g.ContentType, CacheControl: g.CacheControl,
		ContentEncoding: g.ContentEncoding, ContentDisposition: g.ContentDisposition, Metadata: g.Metadata})
	if err != nil {
		switch {
		case isPreconditionFailed(err):
			res.conflict = true
			return res, nil
		case isNotImplemented(err):
			return res, ErrConditionalUnsupported
		}
		return res, fmt.Errorf("put: %w", err)
	}
	if body.n != o.size {
		return res, fmt.Errorf("read %d bytes, listed %d", body.n, o.size)
	}
	etag := aws.ToString(p.ETag)
	if sum := hex.EncodeToString(body.h.Sum(nil)); etag != "" && strings.Trim(etag, `"`) != sum {
		return res, fmt.Errorf("target ETag %s differs from the MD5 %s of the streamed bytes", etag, sum)
	}
	res.etagMatch = etag != "" && etag == o.etag

	tg, err := c.Source.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(sb), Key: aws.String(o.key)})
	if err != nil || len(tg.TagSet) == 0 {
		return res, nil
	}
	_, err = c.Target.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{Bucket: aws.String(db), Key: aws.String(o.key),
		Tagging: &s3types.Tagging{TagSet: tg.TagSet}})
	if err == nil {
		res.tagsCopied = int64(len(tg.TagSet))
		return res, nil
	}
	if isNotImplemented(err) {
		res.tagsSkipped = int64(len(tg.TagSet))
		return res, nil
	}
	return res, fmt.Errorf("put tagging: %w", err)
}

func isPreconditionFailed(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) && ae.ErrorCode() == "PreconditionFailed" {
		return true
	}
	var re interface{ HTTPStatusCode() int }
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusPreconditionFailed
}

func isNotImplemented(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) && ae.ErrorCode() == "NotImplemented" {
		return true
	}
	var re interface{ HTTPStatusCode() int }
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusNotImplemented
}
