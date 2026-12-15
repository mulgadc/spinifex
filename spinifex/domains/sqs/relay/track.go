package relay

import (
	"context"
	"sync"
)

// Tracker follows the receive and delete work the relay admits for calls
// made under one context. Work settles only when it is removed before a
// worker took it or when its taker posts a result after running it.
type Tracker struct {
	mu      sync.Mutex
	open    int
	lost    bool
	changed chan struct{}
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
