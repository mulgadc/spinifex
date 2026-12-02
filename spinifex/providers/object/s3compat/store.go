// Package s3compat is an ObjectStore for any S3-compatible endpoint. It uses
// path-style addressing, so it needs no per-bucket DNS name.
package s3compat

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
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
	client      *s3.Client
	region      string
	endpoint    string
	idleTimeout time.Duration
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

	httpClient, err := newHTTPClient(cfg)
	if err != nil {
		return nil, err
	}
	awsCfg, err := loadAWSConfig(ctx, cfg, httpClient)
	if err != nil {
		return nil, err
	}

	endpoint := cfg.Endpoint
	if endpoint != "" && !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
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
	return &Store{client: client, region: cfg.Region, endpoint: endpoint, idleTimeout: idle}, nil
}

// newHTTPClient sets no http.Client.Timeout: that limit includes the body read,
// so it fails a large transfer that is still making progress.
func newHTTPClient(cfg Config) (*http.Client, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("http.DefaultTransport is not an *http.Transport")
	}
	transport := base.Clone()
	transport.ResponseHeaderTimeout = cfg.ResponseHeaderTimeout
	if transport.ResponseHeaderTimeout <= 0 {
		transport.ResponseHeaderTimeout = DefaultResponseHeaderTimeout
	}
	if cfg.CABundle != "" {
		pem, err := os.ReadFile(cfg.CABundle)
		if err != nil {
			return nil, fmt.Errorf("read CA bundle: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%w: CA bundle %s holds no PEM certificate", objectprovider.ErrInvalidArgument, cfg.CABundle)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	// A span per request only when the caller has a trace, so a background
	// loop does not start a new trace for each S3 call.
	return &http.Client{Transport: otelhttp.NewTransport(transport, otelhttp.WithFilter(func(r *http.Request) bool {
		return trace.SpanFromContext(r.Context()).SpanContext().IsValid()
	}))}, nil
}

// loadAWSConfig reads no environment or shared file for static credentials.
// The checksum settings keep bodies plain: with the SDK default, it sends
// aws-chunked bodies with trailing checksums that not every provider accepts.
func loadAWSConfig(ctx context.Context, cfg Config, httpClient *http.Client) (aws.Config, error) {
	if cfg.AccessKey != "" {
		return aws.Config{
			Region:                     cfg.Region,
			Credentials:                aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")),
			HTTPClient:                 httpClient,
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
			ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		}, nil
	}
	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(cfg.Region),
		awsconfig.WithHTTPClient(httpClient),
		awsconfig.WithRequestChecksumCalculation(aws.RequestChecksumCalculationWhenRequired),
		awsconfig.WithResponseChecksumValidation(aws.ResponseChecksumValidationWhenRequired),
	}
	if cfg.Profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(cfg.Profile))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return aws.Config{}, fmt.Errorf("load AWS configuration: %w", err)
	}
	return awsCfg, nil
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
		return nil, mapError(err)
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
		return nil, mapError(err)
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

// PutObject does not retry a conditional write: a retry of a write that landed
// is refused, and a refusal must mean that nothing was written.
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
	var opts []func(*s3.Options)
	if req.IfNoneMatch {
		in.IfNoneMatch = aws.String("*")
		opts = append(opts, noRetry)
	}
	out, err := s.client.PutObject(ctx, in, opts...)
	if err != nil {
		return nil, mapError(err)
	}
	return &objectprovider.PutObjectResponse{ETag: aws.ToString(out.ETag), VersionID: aws.ToString(out.VersionId)}, nil
}

// DeleteObject treats NoSuchKey as success: S3 answers 204 for an absent key,
// and some compatible providers answer 404.
func (s *Store) DeleteObject(ctx context.Context, req objectprovider.DeleteObjectRequest) (*objectprovider.DeleteObjectResponse, error) {
	if err := objectprovider.CheckObject(req.Bucket, req.Key); err != nil {
		return nil, err
	}
	out, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket:    aws.String(req.Bucket),
		Key:       aws.String(req.Key),
		VersionId: optional(req.VersionID),
	})
	if err != nil {
		mapped := mapError(err)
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
	}
	if req.MaxKeys > 0 {
		in.MaxKeys = aws.Int32(req.MaxKeys)
	}
	out, err := s.client.ListObjectsV2(ctx, in)
	if err != nil {
		return nil, mapError(err)
	}
	resp := &objectprovider.ListObjectsResponse{
		Objects:               make([]objectprovider.Object, 0, len(out.Contents)),
		NextContinuationToken: aws.ToString(out.NextContinuationToken),
		IsTruncated:           aws.ToBool(out.IsTruncated),
	}
	for _, o := range out.Contents {
		resp.Objects = append(resp.Objects, objectprovider.Object{
			Key:          aws.ToString(o.Key),
			Size:         aws.ToInt64(o.Size),
			ETag:         aws.ToString(o.ETag),
			LastModified: aws.ToTime(o.LastModified),
		})
	}
	for _, p := range out.CommonPrefixes {
		resp.CommonPrefixes = append(resp.CommonPrefixes, aws.ToString(p.Prefix))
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
		return nil, mapError(err)
	}
	return &objectprovider.CreateBucketResponse{}, nil
}

func (s *Store) DeleteBucket(ctx context.Context, req objectprovider.DeleteBucketRequest) (*objectprovider.DeleteBucketResponse, error) {
	if err := objectprovider.CheckBucket(req.Bucket); err != nil {
		return nil, err
	}
	if _, err := s.client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(req.Bucket)}); err != nil {
		return nil, mapError(err)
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
	})
	if err != nil {
		return nil, mapError(err)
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
	start := time.Now()
	_, err := s.client.ListBuckets(ctx, &s3.ListBucketsInput{MaxBuckets: aws.Int32(1)}, noRetry)
	status.Latency = time.Since(start)
	if err == nil {
		return status, nil
	}

	mapped := mapError(err)
	status.Health = objectprovider.HealthDegraded
	if errors.Is(mapped, objectprovider.ErrUnavailable) || ctx.Err() != nil {
		status.Health = objectprovider.HealthUnavailable
	}
	status.Details = []objectprovider.StatusSection{{
		Title:  "Error",
		Fields: []objectprovider.StatusField{{Name: "Error", Value: err.Error()}},
	}}
	return status, nil
}
