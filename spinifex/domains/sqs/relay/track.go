package relay

import (
	"context"
	"errors"
	"sync"

	"github.com/mulgadc/spinifex/spinifex/domains/sqs/message"
	"github.com/mulgadc/spinifex/spinifex/domains/sqs/queue"
)

// Tracker follows the receive and delete work the relay admits for calls
// made under one context. Work settles only when it is removed before a
// worker took it or when its taker posts a result after running it.
type Tracker struct {
	mu   sync.Mutex
	open int
	lost bool
	// uncertain is set when a taker's delete result leaves the receipt's
	// state unknown, such as an owner store error.
	uncertain bool
	changed   chan struct{}
}

// NewTracker returns a Tracker with no admitted work.
func NewTracker() *Tracker {
	return &Tracker{changed: make(chan struct{})}
}

type trackerKey struct{}

// WithTracker returns ctx carrying t. Only in-process callers can attach a
// Tracker; no request header or field maps to it.
func WithTracker(ctx context.Context, t *Tracker) context.Context {
	return context.WithValue(ctx, trackerKey{}, t)
}

func trackerFor(ctx context.Context, op string) *Tracker {
	if op != OpReceiveMessage && op != OpDeleteMessage {
		return nil
	}
	t, _ := ctx.Value(trackerKey{}).(*Tracker)
	return t
}

// Settled reports whether all admitted work has settled. Work that the relay
// forgot without a result from its taker leaves the Tracker unsettled.
func (t *Tracker) Settled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.open == 0 && !t.lost
}

// Uncertain reports whether a settled delete had a result from its taker
// that leaves the receipt's state unknown.
func (t *Tracker) Uncertain() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.uncertain
}

// Changed returns a channel that closes at the next admission or settlement.
func (t *Tracker) Changed() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.changed
}

// update applies f and wakes waiters. Callers may hold the relay lock.
func (t *Tracker) update(f func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	f()
	close(t.changed)
	t.changed = make(chan struct{})
}

func (t *Tracker) admit() { t.update(func() { t.open++ }) }

func (t *Tracker) settle() { t.update(func() { t.open-- }) }

func (t *Tracker) lose() { t.update(func() { t.open--; t.lost = true }) }

func (t *Tracker) settleUncertain() { t.update(func() { t.open--; t.uncertain = true }) }

// release ends the item's tracking once, with proof or without. Callers hold
// the relay lock.
func (it *item) release(proven bool) {
	if it.track == nil {
		return
	}
	if proven {
		it.track.settle()
	} else {
		it.track.lose()
	}
	it.track = nil
}

// finish settles the item with its taker's result, and records a delete
// result that does not prove the receipt's state. Callers hold the relay lock.
func (it *item) finish(res Result) {
	if it.track == nil {
		return
	}
	if it.work.Op == OpDeleteMessage && !definitive(res) {
		it.track.settleUncertain()
	} else {
		it.track.settle()
	}
	it.track = nil
}

// definitive reports whether res is a settled acknowledgement or an owner
// refusal. An unavailable owner or a worker fault can still change state.
func definitive(res Result) bool {
	if res.Error == nil {
		return string(res.Output) == "{}"
	}
	err := decodeError(res.Error)
	return !errors.Is(err, errWorkerFault) && !errors.Is(err, message.ErrUnavailable) && !errors.Is(err, queue.ErrUnavailable)
}
