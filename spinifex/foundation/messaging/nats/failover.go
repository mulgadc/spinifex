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

	mu sync.Mutex
	// last is when a timeout, and when a no-responders answer, last moved it.
	last [2]time.Time
}

// noRespondersFloor is the least time between two moves on a no-responders
// answer, so a cluster where every server answers that does not spin.
const noRespondersFloor = time.Second

// NewNoAnswerFailover moves nc at most once in every after a timeout.
func NewNoAnswerFailover(nc *nats.Conn, every time.Duration) *NoAnswerFailover {
	return &NoAnswerFailover{nc: nc, every: every}
}

// timedOut is a request the connected server did not get answered in time, or
// a write the server stopped reading.
func timedOut(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout) ||
		errors.Is(err, os.ErrDeadlineExceeded)
}

// noResponders is an answer from a server that knew nobody to send the request
// to: it cannot reach the cluster, and asking it again will not change that.
func noResponders(err error) bool {
	return errors.Is(err, nats.ErrNoResponders) || errors.Is(err, jetstream.ErrNoStreamResponse)
}

// NoAnswer is told the error of a request on the connection, and reports
// whether it moved it. A timeout moves it at most once in every, a no-responders
// answer at once; only a connection that is up and knows another server moves.
func (f *NoAnswerFailover) NoAnswer(err error) bool {
	if f == nil {
		return false
	}
	var bound time.Duration
	var cause int
	switch {
	case timedOut(err):
		bound = f.every
	case noResponders(err):
		bound, cause = noRespondersFloor, 1
	default:
		return false
	}
	if !f.nc.IsConnected() || len(f.nc.Servers()) < 2 {
		return false
	}
	f.mu.Lock()
	now := time.Now()
	if last := f.last[cause]; !last.IsZero() && now.Sub(last) < bound {
		f.mu.Unlock()
		return false
	}
	f.last[cause] = now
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
