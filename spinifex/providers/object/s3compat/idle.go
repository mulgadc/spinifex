package s3compat

import (
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	objectprovider "github.com/mulgadc/spinifex/spinifex/providers/object"
)

// idleReader cancels the request when one read waits longer than the idle
// timeout. The timer runs only while a read is pending, so neither a slow body
// that makes progress nor a slow consumer fails.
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
	r.timer.Stop()
	return r
}

func (r *idleReader) Read(p []byte) (int, error) {
	if !r.expired.Load() {
		r.timer.Reset(r.timeout)
	}
	n, err := r.body.Read(p)
	r.timer.Stop()
	if err != nil && err != io.EOF && r.expired.Load() {
		return n, fmt.Errorf("%w: no object data for %s: %w", objectprovider.ErrUnavailable, r.timeout, err)
	}
	return n, err
}

func (r *idleReader) Close() error {
	r.timer.Stop()
	r.cancel()
	return r.body.Close()
}
