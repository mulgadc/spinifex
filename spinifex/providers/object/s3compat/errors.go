package s3compat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
)

// codeErrors maps S3 error codes to sentinels; other codes fall back to the
// HTTP status. NotFound is a HEAD 404, which has no body. A conditional
// request conflict is a concurrent operation on the key, not a refusal.
var codeErrors = map[string]error{
	"NoSuchKey":                  objectprovider.ErrNoSuchKey,
	"NotFound":                   objectprovider.ErrNoSuchKey,
	"NoSuchBucket":               objectprovider.ErrNoSuchBucket,
	"BucketAlreadyOwnedByYou":    objectprovider.ErrBucketAlreadyOwned,
	"BucketAlreadyExists":        objectprovider.ErrBucketAlreadyExists,
	"BucketNotEmpty":             objectprovider.ErrBucketNotEmpty,
	"PreconditionFailed":         objectprovider.ErrPreconditionFailed,
	"ConditionalRequestConflict": objectprovider.ErrUnavailable,
	"InvalidArgument":            objectprovider.ErrInvalidArgument,
	"InvalidBucketName":          objectprovider.ErrInvalidArgument,
	"InvalidRequest":             objectprovider.ErrInvalidArgument,
	"KeyTooLongError":            objectprovider.ErrInvalidArgument,
	"EntityTooLarge":             objectprovider.ErrInvalidArgument,
	"EntityTooSmall":             objectprovider.ErrInvalidArgument,
	"InvalidPart":                objectprovider.ErrInvalidArgument,
	"InvalidPartOrder":           objectprovider.ErrInvalidArgument,
	"NoSuchUpload":               objectprovider.ErrNoSuchUpload,
	"AccessDenied":               objectprovider.ErrAccessDenied,
	"InvalidAccessKeyId":         objectprovider.ErrAccessDenied,
	"SignatureDoesNotMatch":      objectprovider.ErrAccessDenied,
	"ExpiredToken":               objectprovider.ErrAccessDenied,
	"NotImplemented":             objectprovider.ErrUnsupportedOperation,
	"SlowDown":                   objectprovider.ErrUnavailable,
	"ServiceUnavailable":         objectprovider.ErrUnavailable,
	"InternalError":              objectprovider.ErrUnavailable,
	"RequestTimeout":             objectprovider.ErrUnavailable,
}

// KnownErrorCode reports whether code is an S3 error code that the store
// maps, so that it is safe to show.
func KnownErrorCode(code string) bool {
	_, ok := codeErrors[code]
	return ok
}

// mapError wraps err with the matching sentinel and keeps err for its text,
// with the request URL cut to scheme and host. An error after the caller
// stopped ctx gets no sentinel. A transport error with no response is ErrUnavailable.
func mapError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		ue.URL = schemeAndHost(ue.URL)
	}
	if ctx.Err() != nil {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w: %w", objectprovider.ErrUnavailable, err)
	}
	if sentinel := sentinelOf(err); sentinel != nil {
		return fmt.Errorf("%w: %w", sentinel, err)
	}
	return err
}

func sentinelOf(err error) error {
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		if sentinel, known := codeErrors[apiErr.ErrorCode()]; known {
			return sentinel
		}
	}
	if _, ok := errors.AsType[smithy.InvalidParamsError](err); ok {
		return objectprovider.ErrInvalidArgument
	}
	respErr, ok := errors.AsType[*awshttp.ResponseError](err)
	if !ok {
		return objectprovider.ErrUnavailable
	}
	switch status := respErr.HTTPStatusCode(); {
	case status == 0: // the request got no response
		return objectprovider.ErrUnavailable
	case status == http.StatusPreconditionFailed:
		return objectprovider.ErrPreconditionFailed
	case status == http.StatusForbidden:
		return objectprovider.ErrAccessDenied
	case status == http.StatusNotImplemented:
		return objectprovider.ErrUnsupportedOperation
	case status >= http.StatusInternalServerError, status == http.StatusTooManyRequests:
		return objectprovider.ErrUnavailable
	}
	return nil
}
