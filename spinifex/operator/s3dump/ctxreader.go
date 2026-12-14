package s3dump

import (
	"context"
	"io"
)

// NewContextReader returns a reader that stops with the context error when ctx
// ends, also while a read of r blocks. That read continues in the background
// and its data is discarded.
func NewContextReader(ctx context.Context, r io.Reader) io.Reader {
	return &ctxReader{ctx: ctx, r: r, buf: make([]byte, 256<<10)}
}

type readResult struct {
	n   int
	err error
}

type ctxReader struct {
	ctx     context.Context
	r       io.Reader
	buf     []byte
	left    []byte
	err     error
	pending chan readResult
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(c.left) == 0 && c.err == nil {
		if c.pending == nil {
			ch := make(chan readResult, 1)
			c.pending = ch
			go func() {
				n, err := c.r.Read(c.buf)
				ch <- readResult{n, err}
			}()
		}
		select {
		case <-c.ctx.Done():
			return 0, c.ctx.Err()
		case res := <-c.pending:
			c.pending = nil
			c.left, c.err = c.buf[:res.n], res.err
		}
	}
	if len(c.left) > 0 {
		n := copy(p, c.left)
		c.left = c.left[n:]
		return n, nil
	}
	return 0, c.err
}
