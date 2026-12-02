package s3dump

import (
	"errors"
	"net/url"
	"strings"

	"github.com/aws/smithy-go"
)

// RedactError hides the parts of an error that can hold an endpoint token:
// the path, query and user information of a request URL, and the message
// text of an S3 error reply. errors.Is and errors.As still see err.
func RedactError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if ue, ok := errors.AsType[*url.Error](err); ok {
		msg = strings.ReplaceAll(msg, ue.URL, redactURL(ue.URL))
	}
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok && apiErr.ErrorMessage() != "" {
		msg = strings.ReplaceAll(msg, apiErr.ErrorMessage(), "(message from the store hidden)")
	}
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, err: err}
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// redactURL keeps only the scheme and host of a URL.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(endpoint URL hidden)"
	}
	return u.Scheme + "://" + u.Host
}
