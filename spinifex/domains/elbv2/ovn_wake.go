package elbv2

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// nlbWatchSource is one KV watch that can wake the intent pass. wakes reports
// whether an update can change the intent or the state of an OVN NLB.
type nlbWatchSource struct {
	name  string
	open  func(ctx context.Context) (jetstream.KeyWatcher, error)
	wakes func(e jetstream.KeyValueEntry) bool
}

// nlbWatcher holds the KV watches of the intent pass while this node holds the
// lease. Each matching update puts one pending wake on wake.
type nlbWatcher struct {
	held    func() bool
	sources []nlbWatchSource
	wake    chan struct{}

	mu      sync.Mutex
	watches map[string]jetstream.KeyWatcher
}

// newNLBWatcher watches the applied and health records of vpcd, the OVN network
// load balancer records and the NLB listener records. Target group and security
// group changes are left to the ticker.
func newNLBWatcher(st *Store, held func() bool) *nlbWatcher {
	w := &nlbWatcher{held: held, wake: make(chan struct{}, 1), watches: map[string]jetstream.KeyWatcher{}}
	if st == nil {
		return w
	}
	if st.appliedKV != nil {
		w.sources = append(w.sources, nlbWatchSource{name: "applied", open: watchAll(st.appliedKV, ">"), wakes: isPut})
	}
	if st.healthKV != nil {
		w.sources = append(w.sources, nlbWatchSource{name: "health", open: watchAll(st.healthKV, ">"), wakes: isPut})
	}
	if st.kv != nil {
		w.sources = append(w.sources,
			nlbWatchSource{name: "lb", open: watchAll(st.kv, KeyPrefixLB+">"), wakes: ovnLBRecordChanged},
			nlbWatchSource{name: "listener", open: watchAll(st.kv, KeyPrefixListener+">"), wakes: nlbListenerChanged},
		)
	}
	return w
}

func watchAll(kv jetstream.KeyValue, keys string) func(ctx context.Context) (jetstream.KeyWatcher, error) {
	return func(ctx context.Context) (jetstream.KeyWatcher, error) {
		return kv.Watch(ctx, keys, jetstream.UpdatesOnly())
	}
}

func isPut(e jetstream.KeyValueEntry) bool {
	return e.Operation() == jetstream.KeyValuePut
}

// ovnLBRecordChanged wakes on a put of an OVN network load balancer and on a
// removed record. The legacy heartbeat writes only legacy records, so it never wakes.
func ovnLBRecordChanged(e jetstream.KeyValueEntry) bool {
	if !isPut(e) {
		return true
	}
	var lb LoadBalancerRecord
	if err := json.Unmarshal(e.Value(), &lb); err != nil {
		return false
	}
	return lb.Realization == RealizationOVN && lb.Type == LoadBalancerTypeNetwork
}

// nlbListenerChanged wakes on a put of a listener the intent serves and on a
// removed listener, whose protocol is no longer known.
func nlbListenerChanged(e jetstream.KeyValueEntry) bool {
	if !isPut(e) {
		return true
	}
	var l ListenerRecord
	if err := json.Unmarshal(e.Value(), &l); err != nil {
		return false
	}
	return len(nlbProtocols(l.Protocol)) > 0
}

// sync opens each missing watch while the lease is held and closes all of them
// when it is not. A watch that failed to open is tried again at the next sync.
func (w *nlbWatcher) sync(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.held() {
		w.stopLocked()
		return
	}
	for _, src := range w.sources {
		if w.watches[src.name] != nil {
			continue
		}
		kw, err := src.open(ctx)
		if err != nil {
			slog.DebugContext(ctx, "ELBv2 NLB: watch not open, relying on timed passes", "watch", src.name, "err", err)
			continue
		}
		w.watches[src.name] = kw
		go w.forward(ctx, src, kw)
	}
}

// forward turns each matching update into one pending wake. A closed watch is
// cleared so the next sync opens it again.
func (w *nlbWatcher) forward(ctx context.Context, src nlbWatchSource, kw jetstream.KeyWatcher) {
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-kw.Updates():
			if !ok {
				w.mu.Lock()
				if w.watches[src.name] == kw {
					delete(w.watches, src.name)
				}
				w.mu.Unlock()
				return
			}
			if e == nil || !src.wakes(e) {
				continue
			}
			select {
			case w.wake <- struct{}{}:
			default:
			}
		}
	}
}

func (w *nlbWatcher) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopLocked()
}

func (w *nlbWatcher) stopLocked() {
	for name, kw := range w.watches {
		_ = kw.Stop()
		delete(w.watches, name)
	}
}

// open returns the number of open watches.
func (w *nlbWatcher) open() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.watches)
}

// runNLBIntentLoop runs pass at each tick and each wake until ctx ends. Each
// pass first brings the watches in line with the lease.
func runNLBIntentLoop(ctx context.Context, ticks <-chan time.Time, w *nlbWatcher, pass func(context.Context)) {
	defer w.stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		case <-w.wake:
		}
		w.sync(ctx)
		pass(ctx)
	}
}
