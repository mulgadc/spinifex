package datacopy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
type ObjectTarget interface {
	PutObject(ctx context.Context, in *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	PutObjectTagging(ctx context.Context, in *s3.PutObjectTaggingInput, optFns ...func(*s3.Options)) (*s3.PutObjectTaggingOutput, error)
	CreateMultipartUpload(ctx context.Context, in *s3.CreateMultipartUploadInput, optFns ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error)
	UploadPart(ctx context.Context, in *s3.UploadPartInput, optFns ...func(*s3.Options)) (*s3.UploadPartOutput, error)
	CompleteMultipartUpload(ctx context.Context, in *s3.CompleteMultipartUploadInput, optFns ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error)
	AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput, optFns ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
}

var (
	_ ObjectSource = (*s3.Client)(nil)
	_ ObjectTarget = (*s3.Client)(nil)
)

// ObjectStats counts the progress of one bucket copy.
type ObjectStats struct {
	Objects       int64 `json:"objects"`
	Done          int64 `json:"done"`
	BytesTotal    int64 `json:"bytesTotal"`
	BytesDone     int64 `json:"bytesDone"`
	ETagMatched   int64 `json:"etagMatched"`
	TagsCopied    int64 `json:"tagsCopied"`
	TagsNotCopied int64 `json:"tagsNotCopied"`
	Multipart     int64 `json:"multipart"`
}

// ObjectCopy copies every current object of one bucket in one pass. Objects
// above PartSize are sent as multipart uploads with the same part size the
// AWS CLI uses, so the ETag of a CLI upload matches.
type ObjectCopy struct {
	Source   ObjectSource
	Target   ObjectTarget
	Workers  int
	PartSize int64
	Progress func(ObjectStats)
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
	part := c.PartSize
	if part <= 0 {
		part = 8 << 20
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
		done, bytesDone, etagOK, tagsOK, tagsNo, multi atomic.Int64
		errOnce                                        sync.Once
		firstErr                                       error
		wg                                             sync.WaitGroup
	)
	snapshot := func() ObjectStats {
		s := st
		s.Done, s.BytesDone, s.ETagMatched = done.Load(), bytesDone.Load(), etagOK.Load()
		s.TagsCopied, s.TagsNotCopied, s.Multipart = tagsOK.Load(), tagsNo.Load(), multi.Load()
		return s
	}
	jobs := make(chan srcObject)
	for range max(c.Workers, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for o := range jobs {
				res, err := c.copyOne(ctx, srcBucket, dstBucket, o, part)
				if err != nil {
					errOnce.Do(func() { firstErr = fmt.Errorf("object %s: %w", o.key, err); cancel() })
					return
				}
				if res.multipart {
					multi.Add(1)
				}
				if res.etagMatch {
					etagOK.Add(1)
				}
				tagsOK.Add(res.tagsCopied)
				tagsNo.Add(res.tagsSkipped)
				done.Add(1)
				bytesDone.Add(o.size)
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
	tagsCopied  int64
	tagsSkipped int64
}

func (c ObjectCopy) copyOne(ctx context.Context, sb, db string, o srcObject, part int64) (copied, error) {
	var res copied
	g, err := c.Source.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(sb), Key: aws.String(o.key)})
	if err != nil {
		return res, fmt.Errorf("get: %w", err)
	}
	data, err := io.ReadAll(g.Body)
	_ = g.Body.Close()
	if err != nil {
		return res, fmt.Errorf("read: %w", err)
	}
	if int64(len(data)) != o.size {
		return res, fmt.Errorf("read %d bytes, listed %d", len(data), o.size)
	}
	var etag string
	if int64(len(data)) <= part {
		p, err := c.Target.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(db), Key: aws.String(o.key), Body: bytes.NewReader(data),
			ContentLength: aws.Int64(int64(len(data))), ContentType: g.ContentType, CacheControl: g.CacheControl,
			ContentEncoding: g.ContentEncoding, ContentDisposition: g.ContentDisposition, Metadata: g.Metadata})
		if err != nil {
			return res, fmt.Errorf("put: %w", err)
		}
		etag = aws.ToString(p.ETag)
	} else {
		res.multipart = true
		cu, err := c.Target.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(db), Key: aws.String(o.key),
			ContentType: g.ContentType, CacheControl: g.CacheControl, Metadata: g.Metadata})
		if err != nil {
			return res, fmt.Errorf("create multipart: %w", err)
		}
		abort := func() {
			_, _ = c.Target.AbortMultipartUpload(context.WithoutCancel(ctx), &s3.AbortMultipartUploadInput{Bucket: aws.String(db), Key: aws.String(o.key), UploadId: cu.UploadId})
		}
		var parts []s3types.CompletedPart
		for i, off := int32(1), int64(0); off < int64(len(data)); i, off = i+1, off+part {
			end := min(off+part, int64(len(data)))
			up, err := c.Target.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(db), Key: aws.String(o.key), UploadId: cu.UploadId,
				PartNumber: aws.Int32(i), Body: bytes.NewReader(data[off:end]), ContentLength: aws.Int64(end - off)})
			if err != nil {
				abort()
				return res, fmt.Errorf("upload part %d: %w", i, err)
			}
			parts = append(parts, s3types.CompletedPart{ETag: up.ETag, PartNumber: aws.Int32(i)})
		}
		cm, err := c.Target.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(db), Key: aws.String(o.key),
			UploadId: cu.UploadId, MultipartUpload: &s3types.CompletedMultipartUpload{Parts: parts}})
		if err != nil {
			abort()
			return res, fmt.Errorf("complete multipart: %w", err)
		}
		etag = aws.ToString(cm.ETag)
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

func isNotImplemented(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) && ae.ErrorCode() == "NotImplemented" {
		return true
	}
	var re interface{ HTTPStatusCode() int }
	return errors.As(err, &re) && re.HTTPStatusCode() == 501
}
