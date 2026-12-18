// Package s3compat is an ObjectStore for any S3-compatible endpoint. It uses
// path-style addressing, so it needs no per-bucket DNS name.
package s3compat

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"
)

// Default timeouts. Neither limits the length of a transfer that makes
// progress.
const (
	DefaultResponseHeaderTimeout = 60 * time.Second
	DefaultIdleTimeout           = 60 * time.Second
)

// usEast1 is the Region where S3 answers a create of an owned bucket with 200
// and resets its ACL, so a create cannot tell an existing bucket from a new one.
const usEast1 = "us-east-1"

// Config selects the endpoint and the credentials.
type Config struct {
	// Endpoint is the S3 endpoint URL. A value with no scheme uses https. Empty
	// uses the AWS endpoint of Region.
	Endpoint string
	Region   string
	// CABundle is a PEM file of the CAs to trust. Empty uses the system CAs.
	CABundle string
	// AccessKey and SecretKey are static credentials. When both are empty, the
	// AWS credential chain supplies them, with Profile when it is set.
	AccessKey string
	SecretKey string
	Profile   string

	// ResponseHeaderTimeout limits the wait for response headers after the
	// request is sent. IdleTimeout limits the time between two reads of an
	// object body that return data. Zero uses the default.
	ResponseHeaderTimeout time.Duration
	IdleTimeout           time.Duration
}

// Store is an ObjectStore over the S3 API.
type Store struct {
	client        *s3.Client
	region        string
	endpoint      string // scheme and host only: the path can hold a token
	idleTimeout   time.Duration
	statusTimeout time.Duration

	// completeClient has no response-header timeout. Only
	// CompleteMultipartUpload uses it, and its caller sets the deadline.
	completeClient *http.Client
}

var _ objectprovider.ObjectStore = (*Store)(nil)

// New builds a Store. It sends no request.
func New(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Region == "" {
		return nil, fmt.Errorf("%w: a Region is required", objectprovider.ErrInvalidArgument)
	}
	if (cfg.AccessKey == "") != (cfg.SecretKey == "") {
		return nil, fmt.Errorf("%w: set both the access key and the secret key, or neither", objectprovider.ErrInvalidArgument)
	}

	endpoint, err := normaliseEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	awsCfg, completeClient, err := loadAWSConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = true
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
	})
	if endpoint == "" {
		endpoint = "https://s3." + cfg.Region + ".amazonaws.com"
	}

	idle := cfg.IdleTimeout
	if idle <= 0 {
		idle = DefaultIdleTimeout
	}
	header := cfg.ResponseHeaderTimeout
	if header <= 0 {
		header = DefaultResponseHeaderTimeout
	}
	return &Store{client: client, completeClient: completeClient, region: cfg.Region, endpoint: schemeAndHost(endpoint), idleTimeout: idle, statusTimeout: header + idle}, nil
}

// normaliseEndpoint adds https to an endpoint with no scheme. It refuses a
// scheme other than http or https, user information, a query and a fragment,
// because they can hold a credential.
func normaliseEndpoint(endpoint string) (string, error) {
	if endpoint == "" {
		return "", nil
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%w: the endpoint is not a URL", objectprovider.ErrInvalidArgument)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", fmt.Errorf("%w: the endpoint scheme must be http or https", objectprovider.ErrInvalidArgument)
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("%w: the endpoint URL must not hold user information, a query or a fragment", objectprovider.ErrInvalidArgument)
	}
	return endpoint, nil
}

// schemeAndHost drops the path of a URL, which can hold a proxy token.
func schemeAndHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "endpoint"
	}
	return u.Scheme + "://" + u.Host
}

// loadAWSConfig reads no environment or shared file for static credentials.
// The checksum settings keep bodies plain: with the SDK default, it sends
// aws-chunked bodies with trailing checksums that not every provider accepts.
// It also returns a copy of the HTTP client with no response-header timeout.
func loadAWSConfig(ctx context.Context, cfg Config) (aws.Config, *http.Client, error) {
	headerTimeout := cfg.ResponseHeaderTimeout
	if headerTimeout <= 0 {
		headerTimeout = DefaultResponseHeaderTimeout
	}
	// The SDK adds a CA bundle from the profile or AWS_CA_BUNDLE only to a
	// buildable client, so the chain path starts from one.
	buildable := awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
		tr.ResponseHeaderTimeout = headerTimeout
	})

	var awsCfg aws.Config
	if cfg.AccessKey != "" {
		awsCfg = aws.Config{
			Region:                     cfg.Region,
			Credentials:                aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")),
			HTTPClient:                 buildable,
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
			ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		}
	} else {
		opts := []func(*awsconfig.LoadOptions) error{
			awsconfig.WithRegion(cfg.Region),
			awsconfig.WithHTTPClient(buildable),
			awsconfig.WithRequestChecksumCalculation(aws.RequestChecksumCalculationWhenRequired),
			awsconfig.WithResponseChecksumValidation(aws.ResponseChecksumValidationWhenRequired),
		}
		if cfg.Profile != "" {
			opts = append(opts, awsconfig.WithSharedConfigProfile(cfg.Profile))
		}
		var err error
		if awsCfg, err = awsconfig.LoadDefaultConfig(ctx, opts...); err != nil {
			return aws.Config{}, nil, fmt.Errorf("load AWS configuration: %w", err)
		}
	}

	transport, err := finalTransport(awsCfg.HTTPClient, cfg.CABundle)
	if err != nil {
		return aws.Config{}, nil, err
	}
	noHeaderTimeout := transport.Clone()
	noHeaderTimeout.ResponseHeaderTimeout = 0
	awsCfg.HTTPClient = httpClient(transport)
	return awsCfg, httpClient(noHeaderTimeout), nil
}

// httpClient has no http.Client.Timeout: it includes the body read, so it
// fails a large transfer that makes progress. No redirect is followed, because
// it would send the signed headers to another origin. A span only with a trace.
func httpClient(transport *http.Transport) *http.Client {
	return &http.Client{
		Transport: otelhttp.NewTransport(transport, otelhttp.WithFilter(func(r *http.Request) bool {
			return trace.SpanFromContext(r.Context()).SpanContext().IsValid()
		})),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// finalTransport takes the transport of the loaded client, with any CA bundle
// the SDK added, and puts caBundle in place of the trusted CAs when it is set.
func finalTransport(client aws.HTTPClient, caBundle string) (*http.Transport, error) {
	buildable, ok := client.(*awshttp.BuildableClient)
	if !ok {
		return nil, fmt.Errorf("unexpected AWS HTTP client %T", client)
	}
	transport := buildable.GetTransport()
	if caBundle == "" {
		return transport, nil
	}
	pem, err := os.ReadFile(caBundle)
	if err != nil {
		return nil, fmt.Errorf("read CA bundle: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%w: CA bundle %s holds no PEM certificate", objectprovider.ErrInvalidArgument, caBundle)
	}
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	transport.TLSClientConfig.RootCAs = pool
	return transport, nil
}

// noRetry turns retries off for one call.
func noRetry(o *s3.Options) {
	o.Retryer = aws.NopRetryer{}
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}

// GetObject wraps the body so that a read that waits longer than the idle
// timeout for data fails with ErrUnavailable.
func (s *Store) GetObject(ctx context.Context, req objectprovider.GetObjectRequest) (*objectprovider.GetObjectResponse, error) {
	if err := objectprovider.CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithCancel(ctx)
	out, err := s.client.GetObject(reqCtx, &s3.GetObjectInput{
		Bucket:    aws.String(req.Bucket),
		Key:       aws.String(req.Key),
		VersionId: optional(req.VersionID),
	})
	if err != nil {
		cancel()
		return nil, mapError(ctx, err)
	}
	// S3 always returns the ETag of the object it reads; a 2xx without one
	// may be a proxy reply that holds no object.
	if aws.ToString(out.ETag) == "" {
		_ = out.Body.Close()
		cancel()
		return nil, errReadNoETag
	}
	return &objectprovider.GetObjectResponse{
		Object: objectprovider.Object{
			Key:          req.Key,
			Size:         aws.ToInt64(out.ContentLength),
			ETag:         aws.ToString(out.ETag),
			LastModified: aws.ToTime(out.LastModified),
			ContentType:  aws.ToString(out.ContentType),
			Metadata:     out.Metadata,
			VersionID:    aws.ToString(out.VersionId),
		},
		Body: newIdleReader(out.Body, s.idleTimeout, cancel),
	}, nil
}

func (s *Store) HeadObject(ctx context.Context, req objectprovider.HeadObjectRequest) (*objectprovider.HeadObjectResponse, error) {
	if err := objectprovider.CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket:    aws.String(req.Bucket),
		Key:       aws.String(req.Key),
		VersionId: optional(req.VersionID),
	})
	if err != nil {
		return nil, mapError(ctx, err)
	}
	return &objectprovider.HeadObjectResponse{Object: objectprovider.Object{
		Key:          req.Key,
		Size:         aws.ToInt64(out.ContentLength),
		ETag:         aws.ToString(out.ETag),
		LastModified: aws.ToTime(out.LastModified),
		ContentType:  aws.ToString(out.ContentType),
		Metadata:     out.Metadata,
		VersionID:    aws.ToString(out.VersionId),
	}}, nil
}

// PutObject never retries. A retry of a conditional write that landed is
// refused, and a retry of any other write that landed can replace a newer one.
// Over plain http the SDK signs the body hash, so Body must be an io.ReadSeeker.
func (s *Store) PutObject(ctx context.Context, req objectprovider.PutObjectRequest) (*objectprovider.PutObjectResponse, error) {
	if err := objectprovider.CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	if req.Size < 0 {
		return nil, fmt.Errorf("%w: negative size %d", objectprovider.ErrInvalidArgument, req.Size)
	}
	in := &s3.PutObjectInput{
		Bucket:        aws.String(req.Bucket),
		Key:           aws.String(req.Key),
		Body:          req.Body,
		ContentLength: aws.Int64(req.Size),
		ContentType:   optional(req.ContentType),
		Metadata:      req.Metadata,
	}
	if req.IfNoneMatch {
		in.IfNoneMatch = aws.String("*")
	}
	out, err := s.client.PutObject(ctx, in, noRetry)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	// S3 always returns the ETag of a stored object; a 2xx without one may
	// come from a proxy that never forwarded the write.
	if aws.ToString(out.ETag) == "" {
		return nil, errNoETag
	}
	return &objectprovider.PutObjectResponse{ETag: aws.ToString(out.ETag), VersionID: aws.ToString(out.VersionId)}, nil
}

// CreateMultipartUpload never retries: a retry of a create that landed opens
// a second upload that no caller knows of.
func (s *Store) CreateMultipartUpload(ctx context.Context, req objectprovider.CreateMultipartUploadRequest) (*objectprovider.CreateMultipartUploadResponse, error) {
	if err := objectprovider.CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	out, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket:      aws.String(req.Bucket),
		Key:         aws.String(req.Key),
		ContentType: optional(req.ContentType),
		Metadata:    req.Metadata,
	}, noRetry)
	if err != nil {
		return nil, mapError(ctx, err)
	}
	if aws.ToString(out.UploadId) == "" {
		return nil, errNoUploadID
	}
	return &objectprovider.CreateMultipartUploadResponse{UploadID: aws.ToString(out.UploadId)}, nil
}

// UploadPart keeps the SDK retry, because a part replaces the part of the
// same number in the same upload. Over plain http Body must be an
// io.ReadSeeker, as for PutObject.
func (s *Store) UploadPart(ctx context.Context, req objectprovider.UploadPartRequest) (*objectprovider.UploadPartResponse, error) {
	if err := objectprovider.CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	if req.Size < 0 {
		return nil, fmt.Errorf("%w: negative size %d", objectprovider.ErrInvalidArgument, req.Size)
	}
	out, err := s.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        aws.String(req.Bucket),
		Key:           aws.String(req.Key),
		UploadId:      aws.String(req.UploadID),
		PartNumber:    aws.Int32(req.PartNumber),
		Body:          req.Body,
		ContentLength: aws.Int64(req.Size),
	})
	if err != nil {
		return nil, mapError(ctx, err)
	}
	if aws.ToString(out.ETag) == "" {
		return nil, errNoETag
	}
	return &objectprovider.UploadPartResponse{ETag: aws.ToString(out.ETag)}, nil
}

// CompleteMultipartUpload never retries, as PutObject. It has no
// response-header timeout, because a store can write the whole object before
// it replies; the caller bounds the wait with ctx.
func (s *Store) CompleteMultipartUpload(ctx context.Context, req objectprovider.CompleteMultipartUploadRequest) (*objectprovider.PutObjectResponse, error) {
	if err := objectprovider.CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	parts := make([]types.CompletedPart, len(req.Parts))
	for i, p := range req.Parts {
		parts[i] = types.CompletedPart{PartNumber: aws.Int32(p.PartNumber), ETag: aws.String(p.ETag)}
	}
	out, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(req.Bucket),
		Key:             aws.String(req.Key),
		UploadId:        aws.String(req.UploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	}, noRetry, func(o *s3.Options) { o.HTTPClient = s.completeClient })
	if err != nil {
		return nil, mapError(ctx, err)
	}
	if aws.ToString(out.ETag) == "" {
		return nil, errNoETag
	}
	return &objectprovider.PutObjectResponse{ETag: aws.ToString(out.ETag), VersionID: aws.ToString(out.VersionId)}, nil
}

// AbortMultipartUpload keeps the SDK retry, because an abort is idempotent.
func (s *Store) AbortMultipartUpload(ctx context.Context, req objectprovider.AbortMultipartUploadRequest) error {
	if err := objectprovider.CheckObject(req.Bucket, req.Key); err != nil {
		return err
	}
	_, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(req.Bucket),
		Key:      aws.String(req.Key),
		UploadId: aws.String(req.UploadID),
	})
	return mapError(ctx, err)
}

// DeleteObject treats NoSuchKey as success: S3 answers 204 for an absent key,
// and some compatible providers answer 404. A delete of the current or null
// version is not retried: a retry after a lost answer deletes a newer write.
func (s *Store) DeleteObject(ctx context.Context, req objectprovider.DeleteObjectRequest) (*objectprovider.DeleteObjectResponse, error) {
	if err := objectprovider.CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	var opts []func(*s3.Options)
	if req.VersionID == "" || req.VersionID == "null" {
		opts = append(opts, noRetry)
	}
	out, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket:    aws.String(req.Bucket),
		Key:       aws.String(req.Key),
		VersionId: optional(req.VersionID),
	}, opts...)
	if err != nil {
		mapped := mapError(ctx, err)
		if errors.Is(mapped, objectprovider.ErrNoSuchKey) {
			return &objectprovider.DeleteObjectResponse{}, nil
		}
		return nil, mapped
	}
	return &objectprovider.DeleteObjectResponse{
		VersionID:    aws.ToString(out.VersionId),
		DeleteMarker: aws.ToBool(out.DeleteMarker),
	}, nil
}

func (s *Store) ListObjects(ctx context.Context, req objectprovider.ListObjectsRequest) (*objectprovider.ListObjectsResponse, error) {
	if err := objectprovider.CheckBucket(req.Bucket); err != nil {
		return nil, err
	}
	in := &s3.ListObjectsV2Input{
		Bucket:            aws.String(req.Bucket),
		Prefix:            optional(req.Prefix),
		Delimiter:         optional(req.Delimiter),
		ContinuationToken: optional(req.ContinuationToken),
		// XML cannot carry some key bytes, so keys come back URL-encoded.
		EncodingType: types.EncodingTypeUrl,
	}
	if req.MaxKeys > 0 {
		in.MaxKeys = aws.Int32(req.MaxKeys)
	}
	out, err := s.client.ListObjectsV2(ctx, in, requireListing("ListBucketResult"))
	if errors.Is(err, errNoListing) {
		return nil, fmt.Errorf("list objects in %s: %w", req.Bucket, errNoListing)
	}
	if err != nil {
		return nil, mapError(ctx, err)
	}
	decode := func(v *string) (string, error) { return aws.ToString(v), nil }
	if out.EncodingType == types.EncodingTypeUrl {
		decode = func(v *string) (string, error) {
			decoded, err := url.QueryUnescape(aws.ToString(v))
			if err != nil {
				return "", fmt.Errorf("decode listed key %q: %w", aws.ToString(v), err)
			}
			return decoded, nil
		}
	}
	resp := &objectprovider.ListObjectsResponse{
		Objects:               make([]objectprovider.Object, 0, len(out.Contents)),
		NextContinuationToken: aws.ToString(out.NextContinuationToken),
		IsTruncated:           aws.ToBool(out.IsTruncated),
	}
	for _, o := range out.Contents {
		key, err := decode(o.Key)
		if err != nil {
			return nil, err
		}
		resp.Objects = append(resp.Objects, objectprovider.Object{
			Key:          key,
			Size:         aws.ToInt64(o.Size),
			ETag:         aws.ToString(o.ETag),
			LastModified: aws.ToTime(o.LastModified),
		})
	}
	for _, p := range out.CommonPrefixes {
		prefix, err := decode(p.Prefix)
		if err != nil {
			return nil, err
		}
		resp.CommonPrefixes = append(resp.CommonPrefixes, prefix)
	}
	return resp, nil
}

// CreateBucket refuses every create in us-east-1 and sends no request, because
// there S3 answers a create of an owned bucket with 200 and resets its ACL.
func (s *Store) CreateBucket(ctx context.Context, req objectprovider.CreateBucketRequest) (*objectprovider.CreateBucketResponse, error) {
	if err := objectprovider.CheckBucket(req.Bucket); err != nil {
		return nil, err
	}
	if s.region == usEast1 {
		return nil, fmt.Errorf("%w: CreateBucket in %s cannot report an existing bucket; create %s first",
			objectprovider.ErrUnsupportedOperation, usEast1, req.Bucket)
	}
	_, err := s.client.CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String(req.Bucket),
		CreateBucketConfiguration: &types.CreateBucketConfiguration{
			LocationConstraint: types.BucketLocationConstraint(s.region),
		},
	})
	if err != nil {
		return nil, mapError(ctx, err)
	}
	return &objectprovider.CreateBucketResponse{}, nil
}

func (s *Store) DeleteBucket(ctx context.Context, req objectprovider.DeleteBucketRequest) (*objectprovider.DeleteBucketResponse, error) {
	if err := objectprovider.CheckBucket(req.Bucket); err != nil {
		return nil, err
	}
	if _, err := s.client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(req.Bucket)}); err != nil {
		return nil, mapError(ctx, err)
	}
	return &objectprovider.DeleteBucketResponse{}, nil
}

// ListBuckets always sends max-buckets, because S3 refuses an unpaged list
// for an account with a quota above 10,000 buckets. It sends no bucket-region
// filter, so the page holds the buckets of every Region.
func (s *Store) ListBuckets(ctx context.Context, req objectprovider.ListBucketsRequest) (*objectprovider.ListBucketsResponse, error) {
	maxBuckets := req.MaxBuckets
	if maxBuckets <= 0 || maxBuckets > 10000 {
		maxBuckets = 10000
	}
	out, err := s.client.ListBuckets(ctx, &s3.ListBucketsInput{
		ContinuationToken: optional(req.ContinuationToken),
		MaxBuckets:        aws.Int32(maxBuckets),
	}, requireListing(bucketListing))
	if errors.Is(err, errNoListing) {
		return nil, fmt.Errorf("list buckets: %w", errNoListing)
	}
	if err != nil {
		return nil, mapError(ctx, err)
	}
	resp := &objectprovider.ListBucketsResponse{
		Buckets:           make([]objectprovider.Bucket, 0, len(out.Buckets)),
		ContinuationToken: aws.ToString(out.ContinuationToken),
	}
	for _, b := range out.Buckets {
		resp.Buckets = append(resp.Buckets, objectprovider.Bucket{
			Name:         aws.ToString(b.Name),
			CreationDate: aws.ToTime(b.CreationDate),
			Region:       aws.ToString(b.BucketRegion),
		})
	}
	return resp, nil
}

// GetStatus times one ListBuckets of one bucket, with no retry. It reports
// unavailable when the endpoint does not answer or cannot serve now, and
// degraded when it answers with any other error.
func (s *Store) GetStatus(ctx context.Context, _ objectprovider.GetStatusRequest) (*objectprovider.Status, error) {
	status := &objectprovider.Status{Provider: "s3", Endpoint: s.endpoint, Health: objectprovider.HealthHealthy}
	probeCtx, cancel := context.WithTimeout(ctx, s.statusTimeout)
	defer cancel()
	start := time.Now()
	_, err := s.client.ListBuckets(probeCtx, &s3.ListBucketsInput{MaxBuckets: aws.Int32(1)}, noRetry, requireListing(bucketListing))
	status.Latency = time.Since(start)
	if err == nil {
		return status, nil
	}

	// The error text can hold a URL, so the status shows only a fixed message.
	status.Health = objectprovider.HealthDegraded
	message := "the endpoint refused the status request"
	if errors.Is(err, errNoListing) {
		message = "the endpoint answered the status request with no bucket listing"
	} else if errors.Is(mapError(ctx, err), objectprovider.ErrUnavailable) || probeCtx.Err() != nil {
		status.Health = objectprovider.HealthUnavailable
		message = "the endpoint did not answer the status request"
	}
	status.Details = []objectprovider.StatusSection{{
		Title:  "Error",
		Fields: []objectprovider.StatusField{{Name: "Error", Value: message}},
	}}
	return status, nil
}

// errNoListing is a 2xx listing reply with no listing, as a proxy gives for a
// route it does not serve. The SDK decodes it as an empty, final page.
var errNoListing = errors.New("the store answered with no listing")

// errNoETag is a 2xx PutObject reply with no ETag, so the write is not known
// to have reached the store.
var errNoETag = errors.New("the store answered the write with no ETag")

// errNoUploadID is a 2xx CreateMultipartUpload reply with no upload ID.
var errNoUploadID = errors.New("the store answered the create with no upload ID")

// errReadNoETag is a 2xx GetObject reply with no ETag, so the body is not
// known to be the object.
var errReadNoETag = errors.New("the store answered the read with no ETag")

// bucketListing is the root element of a ListBuckets reply.
const bucketListing = "ListAllMyBucketsResult"

// maxListingPeek bounds the bytes read to find the first element of a reply.
const maxListingPeek = 64 << 10

// requireListing fails a 2xx listing reply whose first XML element is not
// root, before the SDK decodes it.
func requireListing(root string) func(*s3.Options) {
	check := func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (middleware.DeserializeOutput, middleware.Metadata, error) {
		return checkListing(ctx, in, next, root)
	}
	return func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(stack *middleware.Stack) error {
			return stack.Deserialize.Insert(middleware.DeserializeMiddlewareFunc("RequireListing", check), "OperationDeserializer", middleware.After)
		})
	}
}

func checkListing(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler, want string) (middleware.DeserializeOutput, middleware.Metadata, error) {
	out, md, err := next.HandleDeserialize(ctx, in)
	resp, ok := out.RawResponse.(*smithyhttp.Response)
	if err != nil || !ok || resp.StatusCode < 200 || resp.StatusCode > 299 {
		return out, md, err
	}
	var peeked bytes.Buffer
	dec := xml.NewDecoder(io.TeeReader(io.LimitReader(resp.Body, maxListingPeek), &peeked))
	root := ""
	for root == "" {
		tok, err := dec.Token()
		if err != nil {
			_ = resp.Body.Close()
			return out, md, errNoListing
		}
		if start, ok := tok.(xml.StartElement); ok {
			root = start.Name.Local
		}
	}
	if root != want {
		_ = resp.Body.Close()
		return out, md, errNoListing
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(&peeked, resp.Body), resp.Body}
	return out, md, nil
}
