package objectprovider

import "errors"

// Each implementation maps its native errors to these sentinels and wraps the
// native error as well, so errors.Is matches the sentinel and the message keeps
// the provider's own text.
var (
	ErrNoSuchKey    = errors.New("object does not exist")
	ErrNoSuchBucket = errors.New("bucket does not exist")

	// ErrBucketAlreadyOwned is a create of a bucket the caller already owns.
	// It is distinct from ErrBucketAlreadyExists, which is a name that another
	// account holds: a caller can use the first and must stop on the second.
	ErrBucketAlreadyOwned  = errors.New("bucket already exists and the caller owns it")
	ErrBucketAlreadyExists = errors.New("bucket name is held by another account")
	ErrBucketNotEmpty      = errors.New("bucket is not empty")

	// ErrPreconditionFailed is a conditional write that the store refused. It
	// is a definite answer: the store wrote nothing.
	ErrPreconditionFailed = errors.New("conditional write precondition failed")

	// ErrNoSuchUpload is a multipart request for an upload that the store
	// does not have, because it was never started, or was completed or aborted.
	ErrNoSuchUpload = errors.New("multipart upload does not exist")

	ErrInvalidArgument = errors.New("invalid argument")

	// ErrUnsafeKey is an object key with a "." or ".." segment. An HTTP client
	// resolves those segments before it sends the request, so the request
	// would address a different object, possibly in another bucket.
	ErrUnsafeKey = errors.New("object key has a . or .. segment")

	ErrAccessDenied = errors.New("access denied")

	// ErrUnsupportedOperation is a well-formed request that this store cannot
	// do safely or does not do at all.
	ErrUnsupportedOperation = errors.New("store does not support the operation")

	// ErrUnavailable is the only retryable error: the store did not answer, or
	// answered that it cannot serve the request now. The same request can
	// succeed later. Every other sentinel is a definite answer.
	ErrUnavailable = errors.New("object store is temporarily unavailable")
)
