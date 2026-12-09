package natsmsg

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// NoAnswerFailover moves a connection to another server of the cluster when a
// request on it gets no answer. A server whose store stalls can keep its
// connections open and answer nothing, and nats.go moves only on a close.
type NoAnswerFailover struct {
	nc    *nats.Conn
	every time.Duration

	mu   sync.Mutex
	last time.Time
}

// NewNoAnswerFailover moves nc at most once in every.
func NewNoAnswerFailover(nc *nats.Conn, every time.Duration) *NoAnswerFailover {
	return &NoAnswerFailover{nc: nc, every: every}
}

// noAnswer is a request the connected server did not get answered: it timed
// out, the server knew nobody to send it to, or the server stopped reading.
func noAnswer(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout) ||
		errors.Is(err, nats.ErrNoResponders) || errors.Is(err, jetstream.ErrNoStreamResponse) ||
		errors.Is(err, os.ErrDeadlineExceeded)
}

// NoAnswer is told the error of a request on the connection, and reports
// whether it moved the connection. Only a request with no answer moves it, and
// only when the connection is up and knows another server.
func (f *NoAnswerFailover) NoAnswer(err error) bool {
	if f == nil || !noAnswer(err) {
		return false
	}
	if !f.nc.IsConnected() || len(f.nc.Servers()) < 2 {
		return false
	}
	f.mu.Lock()
	now := time.Now()
	if !f.last.IsZero() && now.Sub(f.last) < f.every {
		f.mu.Unlock()
		return false
	}
	f.last = now
	f.mu.Unlock()

	left := f.nc.ConnectedServerName()
	if ferr := f.nc.ForceReconnect(); ferr != nil {
		slog.Warn("NATS: a request got no answer and the connection could not move to another server",
			"server", left, "err", ferr)
		return false
	}
	slog.Warn("NATS: a request got no answer, so the connection moves to another server",
		"server", left, "cause", err)
	return true
}
