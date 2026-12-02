package s3compat

import (
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
)

// idleReader cancels the request when no read returns data for the idle
// timeout. Each read that returns data restarts the timer, so a slow body that
// makes progress is read to its end.
type idleReader struct {
	body    io.ReadCloser
	timeout time.Duration
	timer   *time.Timer
	cancel  context.CancelFunc
	expired atomic.Bool
}

func newIdleReader(body io.ReadCloser, timeout time.Duration, cancel context.CancelFunc) *idleReader {
	r := &idleReader{body: body, timeout: timeout, cancel: cancel}
	r.timer = time.AfterFunc(timeout, func() {
		r.expired.Store(true)
		cancel()
	})
	return r
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if n > 0 && !r.expired.Load() {
		r.timer.Reset(r.timeout)
	}
	if err != nil && err != io.EOF && r.expired.Load() { //nolint:errorlint // io.EOF is returned unwrapped by contract
		return n, fmt.Errorf("%w: no object data for %s: %w", objectprovider.ErrUnavailable, r.timeout, err)
	}
	return n, err
}

func (r *idleReader) Close() error {
	r.timer.Stop()
	r.cancel()
	return r.body.Close()
}
