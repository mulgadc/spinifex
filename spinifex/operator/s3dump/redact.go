package s3dump

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"

	"github.com/mulgadc/spinifex/spinifex/providers/object/s3compat"
)

// RedactError hides the parts of an error that can hold an endpoint token.
// The text of an S3 or transport error is rebuilt from the operation, the
// HTTP status, a known error code and the endpoint host; none of the reply is kept.
func RedactError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if oe, ok := errors.AsType[*smithy.OperationError](err); ok {
		msg = strings.ReplaceAll(msg, oe.Error(), renderOperation(oe))
	} else if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		msg = strings.ReplaceAll(msg, apiErr.Error(), renderAPIError(apiErr))
	} else if ue, ok := errors.AsType[*url.Error](err); ok {
		msg = strings.ReplaceAll(msg, ue.Error(), renderURLError(ue))
	}
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, err: err}
}

func renderOperation(oe *smithy.OperationError) string {
	out := "operation error " + oe.Service() + ": " + oe.Operation()
	if re, ok := errors.AsType[*awshttp.ResponseError](oe); ok && re.HTTPStatusCode() != 0 {
		out += ", HTTP " + strconv.Itoa(re.HTTPStatusCode())
	}
	if apiErr, ok := errors.AsType[smithy.APIError](oe); ok {
		return out + ", " + renderAPIError(apiErr)
	}
	if ue, ok := errors.AsType[*url.Error](oe); ok {
		return out + ", " + renderURLError(ue)
	}
	return out + ", (detail hidden)"
}

func renderAPIError(apiErr smithy.APIError) string {
	if code := apiErr.ErrorCode(); s3compat.KnownErrorCode(code) {
		return "api error " + code
	}
	return "api error (error code hidden)"
}

func renderURLError(ue *url.Error) string {
	cause := "(transport detail hidden)"
	if ue.Err != nil && safeTransportCause(ue.Err) {
		cause = ue.Err.Error()
	}
	return ue.Op + " " + strconv.Quote(redactURL(ue.URL)) + ": " + cause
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
