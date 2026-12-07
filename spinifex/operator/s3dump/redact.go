package s3dump

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"

	"github.com/aws/smithy-go"

	"github.com/mulgadc/spinifex/spinifex/providers/object/s3compat"
)

// RedactError hides the parts of an error that can hold an endpoint token:
// the path, query and user information of a request URL, and the message,
// an unknown code and the request IDs of an S3 error reply.
func RedactError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if ue, ok := errors.AsType[*url.Error](err); ok {
		if cause := ue.Err; cause != nil && cause.Error() != "" && !safeTransportCause(cause) {
			msg = strings.ReplaceAll(msg, cause.Error(), "(transport detail hidden)")
		}
		msg = strings.ReplaceAll(msg, ue.URL, redactURL(ue.URL))
	}
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		if m := apiErr.ErrorMessage(); m != "" {
			msg = strings.ReplaceAll(msg, m, "(message from the store hidden)")
		}
		if c := apiErr.ErrorCode(); c != "" && !s3compat.KnownErrorCode(c) {
			msg = strings.ReplaceAll(msg, c, "(error code hidden)")
		}
	}
	if id, ok := errors.AsType[requestIDError](err); ok && id.ServiceRequestID() != "" {
		msg = strings.ReplaceAll(msg, id.ServiceRequestID(), "(hidden)")
	}
	if id, ok := errors.AsType[hostIDError](err); ok && id.ServiceHostID() != "" {
		msg = strings.ReplaceAll(msg, id.ServiceHostID(), "(hidden)")
	}
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, err: err}
}

// requestIDError and hostIDError are the S3 response errors that carry the
// request IDs a store sends back.
type requestIDError interface {
	error
	ServiceRequestID() string
}

type hostIDError interface {
	error
	ServiceHostID() string
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// safeTransportCause reports whether a transport error names only addresses,
// hosts or certificates. Any other cause, such as a bad redirect Location,
// can quote a URL and is hidden.
func safeTransportCause(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	return false
}

// redactURL keeps only the scheme and host of a URL.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(endpoint URL hidden)"
	}
	return u.Scheme + "://" + u.Host
}
