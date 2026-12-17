// Package objectprovider defines ObjectStore, the provider-neutral contract
// through which Spinifex reaches object storage. Its types use generic object
// storage terms and no AWS SDK type, so any S3-compatible provider can sit
// behind it.
package objectprovider

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"
)

// ObjectStore is an object store. Each method has the name and meaning of the
// S3 operation it maps to. Errors match the sentinels in errors.go.
type ObjectStore interface {
	GetObject(context.Context, GetObjectRequest) (*GetObjectResponse, error)
	HeadObject(context.Context, HeadObjectRequest) (*HeadObjectResponse, error)
	PutObject(context.Context, PutObjectRequest) (*PutObjectResponse, error)
	// The four multipart methods write one object in parts, as S3 does for an
	// object above the single PutObject limit.
	CreateMultipartUpload(context.Context, CreateMultipartUploadRequest) (*CreateMultipartUploadResponse, error)
	UploadPart(context.Context, UploadPartRequest) (*UploadPartResponse, error)
	CompleteMultipartUpload(context.Context, CompleteMultipartUploadRequest) (*PutObjectResponse, error)
	// AbortMultipartUpload of an unknown upload fails with ErrNoSuchUpload.
	AbortMultipartUpload(context.Context, AbortMultipartUploadRequest) error
	// DeleteObject of an absent key succeeds, as on S3.
	DeleteObject(context.Context, DeleteObjectRequest) (*DeleteObjectResponse, error)
	ListObjects(context.Context, ListObjectsRequest) (*ListObjectsResponse, error)
	// CreateBucket of a bucket the caller owns fails with ErrBucketAlreadyOwned.
	// A store that cannot tell an owned bucket from a new one refuses every
	// create with ErrUnsupportedOperation.
	CreateBucket(context.Context, CreateBucketRequest) (*CreateBucketResponse, error)
	DeleteBucket(context.Context, DeleteBucketRequest) (*DeleteBucketResponse, error)
	ListBuckets(context.Context, ListBucketsRequest) (*ListBucketsResponse, error)
	// GetStatus reports an unreachable store as HealthUnavailable, not as an
	// error. An error means the request itself was invalid.
	GetStatus(context.Context, GetStatusRequest) (*Status, error)
}

// Object describes one stored object. A listing fills only Key, Size, ETag and
// LastModified.
type Object struct {
	Key          string
	Size         int64
	ETag         string
	LastModified time.Time
	ContentType  string
	// Metadata is the user metadata. Its keys are lower case, as S3 returns them.
	Metadata  map[string]string
	VersionID string
}

type GetObjectRequest struct {
	Bucket    string
	Key       string
	VersionID string
}

// GetObjectResponse holds the object body. The caller must close Body.
type GetObjectResponse struct {
	Object Object
	Body   io.ReadCloser
}

type HeadObjectRequest struct {
	Bucket    string
	Key       string
	VersionID string
}

type HeadObjectResponse struct {
	Object Object
}

// PutObjectRequest writes one object from one stream. Size is the exact length
// of Body. IfNoneMatch writes only when the key is absent, and a refusal is
// ErrPreconditionFailed.
type PutObjectRequest struct {
	Bucket      string
	Key         string
	Body        io.Reader
	Size        int64
	ContentType string
	Metadata    map[string]string
	IfNoneMatch bool
}

type PutObjectResponse struct {
	ETag      string
	VersionID string
}

// CreateMultipartUploadRequest starts an upload. The content type and the
// metadata are those of the object that the complete writes.
type CreateMultipartUploadRequest struct {
	Bucket      string
	Key         string
	ContentType string
	Metadata    map[string]string
}

type CreateMultipartUploadResponse struct {
	UploadID string
}

// UploadPartRequest sends one part. Size is the exact length of Body. A part
// with the number of an earlier part replaces it.
type UploadPartRequest struct {
	Bucket     string
	Key        string
	UploadID   string
	PartNumber int32
	Body       io.Reader
	Size       int64
}

type UploadPartResponse struct {
	ETag string
}

// CompletedPart is one uploaded part, as the complete lists it.
type CompletedPart struct {
	PartNumber int32
	ETag       string
}

// CompleteMultipartUploadRequest writes the object from Parts, in order. It
// replaces an object at the key, because it carries no condition.
type CompleteMultipartUploadRequest struct {
	Bucket   string
	Key      string
	UploadID string
	Parts    []CompletedPart
}

type AbortMultipartUploadRequest struct {
	Bucket   string
	Key      string
	UploadID string
}

type DeleteObjectRequest struct {
	Bucket    string
	Key       string
	VersionID string
}

type DeleteObjectResponse struct {
	VersionID    string
	DeleteMarker bool
}

// ListObjectsRequest lists one page in key order. A MaxKeys of zero or less
// uses the store's default page size.
type ListObjectsRequest struct {
	Bucket            string
	Prefix            string
	Delimiter         string
	ContinuationToken string
	MaxKeys           int32
}

type ListObjectsResponse struct {
	Objects               []Object
	CommonPrefixes        []string
	NextContinuationToken string
	IsTruncated           bool
}

type CreateBucketRequest struct {
	Bucket string
}

type CreateBucketResponse struct{}

type DeleteBucketRequest struct {
	Bucket string
}

type DeleteBucketResponse struct{}

// ListBucketsRequest lists one page of the caller's buckets in every Region. A
// MaxBuckets of zero or less uses the store's default page size. A store can
// return more buckets than MaxBuckets when it does not page.
type ListBucketsRequest struct {
	ContinuationToken string
	MaxBuckets        int32
}

// Bucket is one bucket. Region is empty when the store does not report one.
type Bucket struct {
	Name         string
	CreationDate time.Time
	Region       string
}

// ListBucketsResponse holds one page. An empty ContinuationToken means that
// no more pages remain.
type ListBucketsResponse struct {
	Buckets           []Bucket
	ContinuationToken string
}

type GetStatusRequest struct{}

// Health is the overall state of a store.
type Health string

const (
	HealthHealthy     Health = "healthy"
	HealthDegraded    Health = "degraded"
	HealthUnavailable Health = "unavailable"
)

// Status is the health of a store and the time that the probe took.
type Status struct {
	Provider string
	Endpoint string
	Health   Health
	Latency  time.Duration
	Details  []StatusSection
}

// StatusSection is provider-specific data, such as Raft state.
type StatusSection struct {
	Title  string
	Fields []StatusField
	Table  *StatusTable
}

type StatusField struct {
	Name  string
	Value string
}

type StatusTable struct {
	Columns []string
	Rows    [][]string
}

// CheckKey refuses an empty key, and a key with a "." or ".." segment with
// ErrUnsafeKey. Every implementation calls it before any request.
func CheckKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: empty object key", ErrInvalidArgument)
	}
	for seg := range strings.SplitSeq(key, "/") {
		if seg == "." || seg == ".." {
			return fmt.Errorf("%w: %q", ErrUnsafeKey, key)
		}
	}
	return nil
}

// CheckBucket refuses a bucket name that a path-style request cannot address
// as one bucket: empty, "." or "..", or a name with a "/".
func CheckBucket(bucket string) error {
	if bucket == "" || bucket == "." || bucket == ".." || strings.Contains(bucket, "/") {
		return fmt.Errorf("%w: bucket name %q", ErrInvalidArgument, bucket)
	}
	return nil
}

// CheckObject is CheckBucket and CheckKey together.
func CheckObject(bucket, key string) error {
	if err := CheckBucket(bucket); err != nil {
		return err
	}
	return CheckKey(key)
}
