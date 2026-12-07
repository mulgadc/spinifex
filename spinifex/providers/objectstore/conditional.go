package objectstore

import (
	"context"
	"crypto/md5" //nolint:gosec // S3 defines a single-part ETag as the MD5 of the body.
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/client"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/service/s3"
)

// ErrPreconditionFailed is a conditional write the store refused. It is a
// definite answer: the store wrote nothing.
var ErrPreconditionFailed = errors.New("conditional write precondition failed")

// WriteCondition is the precondition of a conditional PutObject. Exactly one of
// IfMatch (an ETag) and IfNoneMatch (the key must be absent) is set.
type WriteCondition struct {
	IfMatch     string
	IfNoneMatch bool
}

func (c WriteCondition) validate() error {
	if (c.IfMatch == "") == !c.IfNoneMatch {
		return errors.New("a write condition needs exactly one of IfMatch and IfNoneMatch")
	}
	return nil
}

// ConditionalPutter writes an object only when its condition holds. A refusal
// is ErrPreconditionFailed, an absent key under IfMatch is NoSuchKeyError, and
// any other error leaves the outcome unknown.
type ConditionalPutter interface {
	PutObjectIf(ctx context.Context, input *s3.PutObjectInput, cond WriteCondition) (*s3.PutObjectOutput, error)
}

var (
	_ ConditionalPutter = (*S3ObjectStore)(nil)
	_ ConditionalPutter = (*MemoryObjectStore)(nil)
)

// PutObjectIf sends the condition as a header and never retries: a retry of a
// write that landed would be refused, and a refusal must mean nothing was written.
func (s *S3ObjectStore) PutObjectIf(ctx context.Context, input *s3.PutObjectInput, cond WriteCondition) (*s3.PutObjectOutput, error) {
	if err := checkKey(input.Key); err != nil {
		return nil, err
	}
	if err := cond.validate(); err != nil {
		return nil, err
	}
	header := map[string]string{"If-None-Match": "*"}
	if cond.IfMatch != "" {
		header = map[string]string{"If-Match": cond.IfMatch}
	}
	out, err := s.client.PutObjectWithContext(ctx, input,
		request.WithSetRequestHeaders(header),
		func(r *request.Request) { r.Retryer = client.NoOpRetryer{} },
	)
	if err != nil {
		return nil, conditionalPutError(err, aws.StringValue(input.Key))
	}
	return out, nil
}

// conditionalPutError maps only the definite answers. Everything else, a 5xx
// or a 501 from a store that cannot evaluate the condition, is returned as is.
func conditionalPutError(err error, key string) error {
	var reqErr awserr.RequestFailure
	if !errors.As(err, &reqErr) {
		return err
	}
	switch {
	case reqErr.StatusCode() == http.StatusPreconditionFailed:
		return fmt.Errorf("%w: %s", ErrPreconditionFailed, key)
	case reqErr.StatusCode() == http.StatusConflict && reqErr.Code() == "ConditionalRequestConflict":
		return fmt.Errorf("%w: %s", ErrPreconditionFailed, key)
	case reqErr.StatusCode() == http.StatusNotFound:
		return &NoSuchKeyError{Key: key}
	}
	return err
}

// PutObjectIf evaluates the condition and writes under the store's lock.
func (m *MemoryObjectStore) PutObjectIf(_ context.Context, input *s3.PutObjectInput, cond WriteCondition) (*s3.PutObjectOutput, error) {
	if err := checkKey(input.Key); err != nil {
		return nil, err
	}
	if err := cond.validate(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(input.Body)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	storageKey := makeKey(*input.Bucket, *input.Key)
	current, exists := m.objects[storageKey]
	switch {
	case cond.IfNoneMatch && exists:
		return nil, fmt.Errorf("%w: %s", ErrPreconditionFailed, *input.Key)
	case cond.IfMatch != "" && !exists:
		return nil, &NoSuchKeyError{Key: *input.Key}
	case cond.IfMatch != "" && cond.IfMatch != etagOf(current):
		return nil, fmt.Errorf("%w: %s", ErrPreconditionFailed, *input.Key)
	}
	m.objects[storageKey] = data
	m.modified[storageKey] = time.Now().UTC()
	return &s3.PutObjectOutput{ETag: aws.String(etagOf(data))}, nil
}

// etagOf is the quoted hex MD5 S3 gives a single-part object.
func etagOf(data []byte) string {
	sum := md5.Sum(data) //nolint:gosec // S3 defines a single-part ETag as the MD5 of the body.
	return `"` + hex.EncodeToString(sum[:]) + `"`
}
