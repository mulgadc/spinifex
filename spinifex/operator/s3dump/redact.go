package s3dump

import (
	"errors"
	"net/url"
	"strings"
)

// RedactError hides the path, query and user information of the URL in a
// transport error, because an endpoint path can hold a token. errors.Is and
// errors.As still see the original error.
func RedactError(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	safe := redactURL(ue.URL)
	if safe == ue.URL {
		return err
	}
	return &redactedError{msg: strings.ReplaceAll(err.Error(), ue.URL, safe), err: err}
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
