package objectprovider

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3 defines a single-part ETag as the MD5 of the body.
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// Default page sizes, as on S3.
const (
	defaultMaxKeys    = 1000
	defaultMaxBuckets = 10000
)

// MemoryObjectStore is an unversioned ObjectStore in memory. It follows the
// contract rules, is deterministic and is safe for concurrent use.
// It does not enforce the 5 MiB minimum part size, so a test can use small
// parts.
type MemoryObjectStore struct {
	region     string
	mu         sync.RWMutex
	buckets    map[string]*memoryBucket
	uploads    map[string]*memoryUpload
	nextUpload int
}

// memoryUpload is one open multipart upload and its parts.
type memoryUpload struct {
	bucket, key string
	contentType string
	metadata    map[string]string
	parts       map[int32]memoryPart
}

type memoryPart struct {
	data []byte
	etag string
}

type memoryBucket struct {
	created time.Time
	objects map[string]memoryObject
}

type memoryObject struct {
	data        []byte
	etag        string
	modified    time.Time
	contentType string
	metadata    map[string]string
}

var _ ObjectStore = (*MemoryObjectStore)(nil)

// NewMemoryObjectStore returns an empty store whose buckets report region.
func NewMemoryObjectStore(region string) *MemoryObjectStore {
	return &MemoryObjectStore{region: region, buckets: map[string]*memoryBucket{}, uploads: map[string]*memoryUpload{}}
}

func (m *MemoryObjectStore) bucket(name string) (*memoryBucket, error) {
	b, ok := m.buckets[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoSuchBucket, name)
	}
	return b, nil
}

// checkVersion accepts only the current version: this store keeps one.
func checkVersion(versionID string) error {
	if versionID != "" && versionID != "null" {
		return fmt.Errorf("%w: version %q, the memory store is unversioned", ErrInvalidArgument, versionID)
	}
	return nil
}

func (o memoryObject) describe(key string) Object {
	return Object{
		Key:          key,
		Size:         int64(len(o.data)),
		ETag:         o.etag,
		LastModified: o.modified,
		ContentType:  o.contentType,
		Metadata:     maps.Clone(o.metadata),
	}
}

func (m *MemoryObjectStore) lookup(bucket, key, versionID string) (memoryObject, error) {
	if err := CheckObject(bucket, key); err != nil {
		return memoryObject{}, err
	}
	if err := checkVersion(versionID); err != nil {
		return memoryObject{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, err := m.bucket(bucket)
	if err != nil {
		return memoryObject{}, err
	}
	obj, ok := b.objects[key]
	if !ok {
		return memoryObject{}, fmt.Errorf("%w: %s/%s", ErrNoSuchKey, bucket, key)
	}
	return obj, nil
}

func (m *MemoryObjectStore) GetObject(ctx context.Context, req GetObjectRequest) (*GetObjectResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, err := m.lookup(req.Bucket, req.Key, req.VersionID)
	if err != nil {
		return nil, err
	}
	// Stored bytes are never changed in place, so the reader can share them.
	return &GetObjectResponse{Object: obj.describe(req.Key), Body: io.NopCloser(bytes.NewReader(obj.data))}, nil
}

func (m *MemoryObjectStore) HeadObject(ctx context.Context, req HeadObjectRequest) (*HeadObjectResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	obj, err := m.lookup(req.Bucket, req.Key, req.VersionID)
	if err != nil {
		return nil, err
	}
	return &HeadObjectResponse{Object: obj.describe(req.Key)}, nil
}

func (m *MemoryObjectStore) PutObject(ctx context.Context, req PutObjectRequest) (*PutObjectResponse, error) {
	if err := CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	if req.Size < 0 {
		return nil, fmt.Errorf("%w: negative size %d", ErrInvalidArgument, req.Size)
	}
	var data []byte
	if req.Body != nil {
		var err error
		if data, err = io.ReadAll(req.Body); err != nil {
			return nil, fmt.Errorf("read body of %s/%s: %w", req.Bucket, req.Key, err)
		}
	}
	if int64(len(data)) != req.Size {
		return nil, fmt.Errorf("%w: body of %s/%s is %d bytes, size is %d", ErrInvalidArgument, req.Bucket, req.Key, len(data), req.Size)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	metadata := make(map[string]string, len(req.Metadata))
	for k, v := range req.Metadata {
		metadata[strings.ToLower(k)] = v
	}
	sum := md5.Sum(data) //nolint:gosec // S3 defines a single-part ETag as the MD5 of the body.
	obj := memoryObject{
		data:        data,
		etag:        `"` + hex.EncodeToString(sum[:]) + `"`,
		modified:    time.Now().UTC(),
		contentType: req.ContentType,
		metadata:    metadata,
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucket(req.Bucket)
	if err != nil {
		return nil, err
	}
	if _, exists := b.objects[req.Key]; exists && req.IfNoneMatch {
		return nil, fmt.Errorf("%w: %s/%s exists", ErrPreconditionFailed, req.Bucket, req.Key)
	}
	b.objects[req.Key] = obj
	return &PutObjectResponse{ETag: obj.etag}, nil
}

func (m *MemoryObjectStore) CreateMultipartUpload(ctx context.Context, req CreateMultipartUploadRequest) (*CreateMultipartUploadResponse, error) {
	if err := CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	metadata := make(map[string]string, len(req.Metadata))
	for k, v := range req.Metadata {
		metadata[strings.ToLower(k)] = v
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.bucket(req.Bucket); err != nil {
		return nil, err
	}
	m.nextUpload++
	id := fmt.Sprintf("upload-%d", m.nextUpload)
	m.uploads[id] = &memoryUpload{bucket: req.Bucket, key: req.Key, contentType: req.ContentType, metadata: metadata, parts: map[int32]memoryPart{}}
	return &CreateMultipartUploadResponse{UploadID: id}, nil
}

// upload returns the open upload id of bucket/key. The caller holds m.mu.
func (m *MemoryObjectStore) upload(bucket, key, id string) (*memoryUpload, error) {
	u, ok := m.uploads[id]
	if !ok || u.bucket != bucket || u.key != key {
		return nil, fmt.Errorf("%w: %s for %s/%s", ErrNoSuchUpload, id, bucket, key)
	}
	return u, nil
}

func (m *MemoryObjectStore) UploadPart(ctx context.Context, req UploadPartRequest) (*UploadPartResponse, error) {
	if err := CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	if req.PartNumber < 1 || req.PartNumber > 10000 {
		return nil, fmt.Errorf("%w: part number %d", ErrInvalidArgument, req.PartNumber)
	}
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, fmt.Errorf("read part %d of %s/%s: %w", req.PartNumber, req.Bucket, req.Key, err)
	}
	if int64(len(data)) != req.Size {
		return nil, fmt.Errorf("%w: part %d of %s/%s is %d bytes, size is %d", ErrInvalidArgument, req.PartNumber, req.Bucket, req.Key, len(data), req.Size)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sum := md5.Sum(data) //nolint:gosec // S3 defines a part ETag as the MD5 of the part.
	part := memoryPart{data: data, etag: `"` + hex.EncodeToString(sum[:]) + `"`}
	m.mu.Lock()
	defer m.mu.Unlock()
	u, err := m.upload(req.Bucket, req.Key, req.UploadID)
	if err != nil {
		return nil, err
	}
	u.parts[req.PartNumber] = part
	return &UploadPartResponse{ETag: part.etag}, nil
}

// CompleteMultipartUpload gives the object the ETag form of S3: the MD5 of
// the part MD5s, then "-" and the part count.
func (m *MemoryObjectStore) CompleteMultipartUpload(ctx context.Context, req CompleteMultipartUploadRequest) (*PutObjectResponse, error) {
	if err := CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	if len(req.Parts) == 0 {
		return nil, fmt.Errorf("%w: a complete needs at least one part", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u, err := m.upload(req.Bucket, req.Key, req.UploadID)
	if err != nil {
		return nil, err
	}
	b, err := m.bucket(req.Bucket)
	if err != nil {
		return nil, err
	}
	var data, sums []byte
	for i, p := range req.Parts {
		if i > 0 && p.PartNumber <= req.Parts[i-1].PartNumber {
			return nil, fmt.Errorf("%w: parts are not in ascending order", ErrInvalidArgument)
		}
		part, ok := u.parts[p.PartNumber]
		if !ok || part.etag != p.ETag {
			return nil, fmt.Errorf("%w: part %d with ETag %s was not uploaded", ErrInvalidArgument, p.PartNumber, p.ETag)
		}
		data = append(data, part.data...)
		raw, _ := hex.DecodeString(strings.Trim(part.etag, `"`))
		sums = append(sums, raw...)
	}
	sum := md5.Sum(sums) //nolint:gosec // S3 defines a multipart ETag from the part MD5s.
	obj := memoryObject{
		data:        data,
		etag:        fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(sum[:]), len(req.Parts)),
		modified:    time.Now().UTC(),
		contentType: u.contentType,
		metadata:    u.metadata,
	}
	b.objects[req.Key] = obj
	delete(m.uploads, req.UploadID)
	return &PutObjectResponse{ETag: obj.etag}, nil
}

func (m *MemoryObjectStore) AbortMultipartUpload(ctx context.Context, req AbortMultipartUploadRequest) error {
	if err := CheckObject(req.Bucket, req.Key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.upload(req.Bucket, req.Key, req.UploadID); err != nil {
		return err
	}
	delete(m.uploads, req.UploadID)
	return nil
}

// OpenUploads returns the number of uploads that are not completed or aborted.
func (m *MemoryObjectStore) OpenUploads() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.uploads)
}

func (m *MemoryObjectStore) DeleteObject(ctx context.Context, req DeleteObjectRequest) (*DeleteObjectResponse, error) {
	if err := CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	if err := checkVersion(req.VersionID); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucket(req.Bucket)
	if err != nil {
		return nil, err
	}
	delete(b.objects, req.Key)
	return &DeleteObjectResponse{}, nil
}

// ListObjects counts objects and common prefixes together against MaxKeys, as
// S3 does. The continuation token is the last key or prefix returned.
func (m *MemoryObjectStore) ListObjects(ctx context.Context, req ListObjectsRequest) (*ListObjectsResponse, error) {
	if err := CheckBucket(req.Bucket); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := int(req.MaxKeys)
	if limit <= 0 {
		limit = defaultMaxKeys
	}

	m.mu.RLock()
	defer m.mu.RUnlock()
	b, err := m.bucket(req.Bucket)
	if err != nil {
		return nil, err
	}
	keys := slices.Sorted(maps.Keys(b.objects))

	resp := &ListObjectsResponse{}
	last := req.ContinuationToken
	for _, key := range keys {
		if !strings.HasPrefix(key, req.Prefix) || (req.ContinuationToken != "" && key <= req.ContinuationToken) {
			continue
		}
		entry, isPrefix := key, false
		if req.Delimiter != "" {
			if i := strings.Index(key[len(req.Prefix):], req.Delimiter); i >= 0 {
				entry, isPrefix = key[:len(req.Prefix)+i+len(req.Delimiter)], true
			}
		}
		// Keys under a prefix already returned, on this page or before it.
		if isPrefix && entry == last {
			continue
		}
		if len(resp.Objects)+len(resp.CommonPrefixes) == limit {
			resp.IsTruncated = true
			resp.NextContinuationToken = last
			return resp, nil
		}
		if isPrefix {
			resp.CommonPrefixes = append(resp.CommonPrefixes, entry)
		} else {
			obj := b.objects[key]
			resp.Objects = append(resp.Objects, Object{Key: key, Size: int64(len(obj.data)), ETag: obj.etag, LastModified: obj.modified})
		}
		last = entry
	}
	return resp, nil
}

func (m *MemoryObjectStore) CreateBucket(ctx context.Context, req CreateBucketRequest) (*CreateBucketResponse, error) {
	if err := CheckBucket(req.Bucket); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.buckets[req.Bucket]; exists {
		return nil, fmt.Errorf("%w: %s", ErrBucketAlreadyOwned, req.Bucket)
	}
	m.buckets[req.Bucket] = &memoryBucket{created: time.Now().UTC(), objects: map[string]memoryObject{}}
	return &CreateBucketResponse{}, nil
}

func (m *MemoryObjectStore) DeleteBucket(ctx context.Context, req DeleteBucketRequest) (*DeleteBucketResponse, error) {
	if err := CheckBucket(req.Bucket); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, err := m.bucket(req.Bucket)
	if err != nil {
		return nil, err
	}
	if len(b.objects) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrBucketNotEmpty, req.Bucket)
	}
	delete(m.buckets, req.Bucket)
	return &DeleteBucketResponse{}, nil
}

// ListBuckets returns buckets in name order. The continuation token is the
// last name returned.
func (m *MemoryObjectStore) ListBuckets(ctx context.Context, req ListBucketsRequest) (*ListBucketsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit := int(req.MaxBuckets)
	if limit <= 0 {
		limit = defaultMaxBuckets
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	resp := &ListBucketsResponse{}
	for _, name := range slices.Sorted(maps.Keys(m.buckets)) {
		if name <= req.ContinuationToken {
			continue
		}
		if len(resp.Buckets) == limit {
			resp.ContinuationToken = resp.Buckets[limit-1].Name
			return resp, nil
		}
		resp.Buckets = append(resp.Buckets, Bucket{Name: name, CreationDate: m.buckets[name].created, Region: m.region})
	}
	return resp, nil
}

func (m *MemoryObjectStore) GetStatus(context.Context, GetStatusRequest) (*Status, error) {
	return &Status{Provider: "memory", Endpoint: "memory", Health: HealthHealthy}, nil
}
