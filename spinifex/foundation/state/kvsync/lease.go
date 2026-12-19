package kvsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// releaseTimeout bounds Unlock's delete, which runs on a detached context so
// that a cancelled caller still frees the key for the next holder.
const releaseTimeout = 5 * time.Second

// Lease is ownership of a key that lapses unless its holder renews it. Within
// a process it excludes like a sync.Mutex: while held, TryLock from any call
// site returns *HeldError. A Lease is reusable after Unlock or after Lost closes.
//
// Expiry is never read from the store. A key another holder has is taken over
// only once this Lease has seen the same revision for a full TTL on its own
// monotonic clock, so skew between nodes cannot shorten a lease.
type Lease struct {
	store  KVStore
	key    string
	holder string
	ttl    time.Duration

	// mu guards every field below.
	mu sync.Mutex
	// acquiring is set while a TryLock is between its read and its write.
	acquiring bool
	cur       *acquisition
	// lost is the current or most recent acquisition's channel.
	lost chan struct{}
	// obsRev is another holder's revision as first seen at obsAt.
	obsRev uint64
	obsAt  time.Time
}

// acquisition is one holding of a Lease, from TryLock to Unlock or loss.
type acquisition struct {
	gen  uint64
	lost chan struct{}
	done chan struct{}
	// rev and landed, guarded by Lease.mu, are the last write that landed and
	// when it was sent.
	rev    uint64
	landed time.Time
}

// NewLease returns the lease on key for holder. It panics if key is invalid or
// already constructed against store, if holder is empty, or if ttl is not positive.
func NewLease(store KVStore, key, holder string, ttl time.Duration) *Lease {
	mustWire(errors.Join(validHolder(holder), validTTL(ttl), registerKey(store, key)))
	return newLease(store, key, holder, ttl)
}

// newLease builds a Lease whose holder and ttl the caller has checked.
func newLease(store KVStore, key, holder string, ttl time.Duration) *Lease {
	closed := make(chan struct{})
	close(closed)
	return &Lease{store: store, key: key, holder: holder, ttl: ttl, lost: closed}
}

// Key returns the store key the lease is held on.
func (l *Lease) Key() string { return l.key }

// TTL returns the lease's time to live, which a contender retries a third of.
func (l *Lease) TTL() time.Duration { return l.ttl }

// TryLock makes one attempt to acquire the key, returning the token of its own
// write. Absent, the key is created; naming this holder, it is adopted by CAS;
// naming another, it is taken over once its revision has been seen for a TTL.
func (l *Lease) TryLock(ctx context.Context) (Token, error) {
	l.mu.Lock()
	if l.cur != nil || l.acquiring {
		cur := Token{Holder: l.holder}
		if l.cur != nil {
			cur.Generation = l.cur.gen
		}
		l.mu.Unlock()
		return Token{}, &HeldError{Current: cur}
	}
	l.acquiring = true
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.acquiring = false
		l.mu.Unlock()
	}()

	rev, sent, err := l.acquire(ctx)
	if err != nil {
		return Token{}, err
	}
	return l.install(ctx, rev, sent), nil
}

// acquire returns the revision of its write and when the write was sent. A
// peer's TTL starts no earlier than the send, so validity is counted from it,
// and a grant whose response took 2*ttl/3 is refused rather than installed.
func (l *Lease) acquire(ctx context.Context) (uint64, time.Time, error) {
	cur, rev, ok, err := read(ctx, l.store, l.key)
	if err != nil {
		return 0, time.Time{}, err
	}
	if ok && cur.Holder != l.holder && !l.observedFor(rev) {
		return 0, time.Time{}, &HeldError{Current: cur}
	}
	validity := 2 * l.ttl / 3
	sent := time.Now()
	casCtx, cancel := context.WithTimeout(ctx, validity)
	next, err := l.store.CompareAndSwap(casCtx, l.key, encode(l.holder, 0), rev)
	cancel()
	if errors.Is(err, ErrRevisionMismatch) {
		return 0, time.Time{}, heldAfterConflict(ctx, l.store, l.key)
	}
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("kvsync: lock %s: %w", l.key, err)
	}
	if time.Since(sent) >= validity {
		return 0, time.Time{}, fmt.Errorf("kvsync: lock %s: grant arrived after its validity: %w", l.key, ErrUnavailable)
	}
	return next, sent, nil
}

// observedFor records rev as seen now if it is new, and reports whether it has
// been seen for a full TTL.
func (l *Lease) observedFor(rev uint64) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.obsRev != rev {
		l.obsRev, l.obsAt = rev, now
		return false
	}
	return now.Sub(l.obsAt) >= l.ttl
}

// install records an acquisition at rev, valid from sent, and starts its
// renewal, which ignores the caller's cancellation and stops when Lost closes.
func (l *Lease) install(ctx context.Context, rev uint64, sent time.Time) Token {
	a := &acquisition{
		gen:    rev,
		rev:    rev,
		landed: sent,
		lost:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	l.mu.Lock()
	l.cur, l.lost, l.obsRev = a, a.lost, 0
	l.mu.Unlock()
	go l.renew(context.WithoutCancel(ctx), a)
	return Token{Holder: l.holder, Generation: rev}
}

// renew rewrites the key by CAS ttl/3 after each write that landed was sent,
// until Lost closes. A mismatch loses the lease at once. An unreachable store is
// retried, and the lease is lost at 2*ttl/3 after that send, however long a CAS has been stuck.
func (l *Lease) renew(ctx context.Context, a *acquisition) {
	defer close(a.done)
	interval := l.ttl / 3
	validity := 2 * l.ttl / 3
	retry := max(l.ttl/12, time.Millisecond)
	var lastErr error
	for {
		l.mu.Lock()
		rev, landed := a.rev, a.landed
		l.mu.Unlock()
		deadline := landed.Add(validity)
		wait := max(0, time.Until(landed.Add(interval)))
		if lastErr != nil {
			wait = min(retry, time.Until(deadline))
		}
		select {
		case <-a.lost:
			return
		case <-time.After(wait):
		}
		budget := time.Until(deadline)
		if budget <= 0 {
			l.lose(ctx, a, "renewal unavailable for two thirds of the ttl", lastErr)
			return
		}
		sent := time.Now()
		next, err := l.swapWithin(ctx, a, rev, budget, min(budget, interval))
		switch {
		case errors.Is(err, errRenewalStopped):
			return
		case errors.Is(err, errRenewalLate):
			l.lose(ctx, a, "renewal did not answer within two thirds of the ttl", nil)
			return
		case err == nil:
			l.mu.Lock()
			// Stamped at the send: a peer may have seen the revision that early.
			a.rev, a.landed = next, sent
			l.mu.Unlock()
			lastErr = nil
		case errors.Is(err, ErrRevisionMismatch):
			l.lose(ctx, a, "renewal lost the key", err)
			return
		default:
			lastErr = err
		}
	}
}

var (
	// errRenewalStopped reports a renewal CAS abandoned because Unlock stopped it.
	errRenewalStopped = errors.New("kvsync: renewal stopped")
	// errRenewalLate reports a renewal CAS that did not answer within its budget.
	errRenewalLate = errors.New("kvsync: renewal late")
)

// swapWithin runs one renewal CAS, giving up on it at Unlock or once budget has
// passed, since a CAS can block past its own context. A
// late result is dropped; it cannot land after Unlock's delete at a.rev.
func (l *Lease) swapWithin(ctx context.Context, a *acquisition, rev uint64, budget, timeout time.Duration) (uint64, error) {
	type result struct {
		next uint64
		err  error
	}
	done := make(chan result, 1)
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	go func() {
		next, err := l.store.CompareAndSwap(attemptCtx, l.key, encode(l.holder, a.gen), rev)
		done <- result{next, err}
	}()
	expired := time.NewTimer(budget)
	defer expired.Stop()
	select {
	case r := <-done:
		return r.next, r.err
	case <-expired.C:
		return 0, errRenewalLate
	case <-a.lost:
		return 0, errRenewalStopped
	}
}

// lose ends a if it is still the current acquisition.
func (l *Lease) lose(ctx context.Context, a *acquisition, why string, err error) {
	l.mu.Lock()
	current := l.cur == a
	if current {
		l.cur = nil
		close(a.lost)
	}
	l.mu.Unlock()
	if current {
		slog.WarnContext(ctx, "kvsync: lease lost", "key", l.key, "holder", l.holder,
			"generation", a.gen, "reason", why, "err", err)
	}
}

// Unlock releases the acquisition held is the token of, and does nothing
// unless this Lease is still held at that generation, so a stale release never
// frees a later acquisition. It deletes at the last revision that landed.
func (l *Lease) Unlock(ctx context.Context, held Token) {
	l.mu.Lock()
	a := l.cur
	if a == nil || held.Holder != l.holder || held.Generation != a.gen {
		l.mu.Unlock()
		return
	}
	l.cur = nil
	close(a.lost)
	l.mu.Unlock()

	// Waited for so that no renewal lands after the revision is read; a renewal
	// in flight is abandoned rather than waited out.
	<-a.done
	l.mu.Lock()
	rev := a.rev
	l.mu.Unlock()

	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if err := l.store.CompareAndDelete(releaseCtx, l.key, rev); err != nil {
		slog.WarnContext(releaseCtx, "kvsync: lease release did not delete the key",
			"key", l.key, "holder", l.holder, "generation", a.gen, "err", err)
	}
}

// Lost returns a channel closed when the current acquisition ends, by loss or
// Unlock. Each acquisition has its own; before the first it is already closed.
func (l *Lease) Lost() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lost
}

// Held reports whether this Lease is currently held in this process.
func (l *Lease) Held() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cur != nil
}

// Current returns the token of the acquisition this Lease holds, and false when
// it holds none. A caller that did not take the lease itself uses it to confirm.
func (l *Lease) Current() (Token, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cur == nil {
		return Token{}, false
	}
	return Token{Holder: l.holder, Generation: l.cur.gen}, true
}

// LeaseGroup hands out per-resource leases under one registered prefix, one
// Lease per name for as long as the owner keeps it.
type LeaseGroup struct {
	store  KVStore
	prefix string
	holder string
	ttl    time.Duration

	// mu guards leases.
	mu     sync.Mutex
	leases map[string]*Lease
}

// NewLeaseGroup registers prefix, which ends in ".", against store. It panics
// on an invalid or overlapping prefix, an empty holder or a non-positive ttl.
func NewLeaseGroup(store KVStore, prefix, holder string, ttl time.Duration) *LeaseGroup {
	mustWire(errors.Join(validHolder(holder), validTTL(ttl), registerPrefix(store, prefix)))
	return &LeaseGroup{store: store, prefix: prefix, holder: holder, ttl: ttl, leases: map[string]*Lease{}}
}

// Get returns the Lease for prefix+name, the same one until Forget.
func (g *LeaseGroup) Get(name string) *Lease {
	mustWire(validName("name", name))
	g.mu.Lock()
	defer g.mu.Unlock()
	if l, ok := g.leases[name]; ok {
		return l
	}
	l := newLease(g.store, g.prefix+name, g.holder, g.ttl)
	g.leases[name] = l
	return l
}

// Forget unlocks the name's current acquisition, if any, and drops the name,
// so a resource recreated under it starts from a fresh Lease.
func (g *LeaseGroup) Forget(name string) {
	g.mu.Lock()
	l := g.leases[name]
	delete(g.leases, name)
	g.mu.Unlock()
	if l == nil {
		return
	}
	l.mu.Lock()
	a := l.cur
	l.mu.Unlock()
	if a != nil {
		l.Unlock(context.Background(), Token{Holder: l.holder, Generation: a.gen})
	}
}

// SequenceReader is a store whose stream leader reports the newest sequence on
// a literal key, including a delete marker, or zero when none exists.
type SequenceReader interface {
	LastSequence(ctx context.Context, key string) (uint64, error)
}

// StreamReader is a store that reports, from a fresh STREAM.INFO read, when the
// stream that holds its keys was created.
type StreamReader interface {
	StreamCreated(ctx context.Context) (StreamStamp, error)
}

// StreamStamp names a stream and the creation time a fresh STREAM.INFO read
// reported. Two stamps match on the name and the same instant; a match proves
// no identity.
type StreamStamp struct {
	Stream  string
	Created time.Time
}

// Matches reports whether s is a sampled stamp that equals o.
func (s StreamStamp) Matches(o StreamStamp) bool {
	return s.Stream != "" && !s.Created.IsZero() && s.Stream == o.Stream && s.Created.Equal(o.Created)
}

// StreamStamp takes a fresh sample of the store's stream. A store that cannot
// answer, a stream it does not find, or a sample with no name or creation time
// is ErrUnavailable.
func (l *Lease) StreamStamp(ctx context.Context) (StreamStamp, error) {
	reader, ok := l.store.(StreamReader)
	if !ok {
		return StreamStamp{}, fmt.Errorf("kvsync: stream of %s: no stream reader: %w", l.key, ErrUnavailable)
	}
	stamp, err := reader.StreamCreated(ctx)
	if err != nil {
		return StreamStamp{}, fmt.Errorf("kvsync: stream of %s: %w: %w", l.key, ErrUnavailable, err)
	}
	if stamp.Stream == "" || stamp.Created.IsZero() {
		return StreamStamp{}, fmt.Errorf("kvsync: stream of %s: no stream name or creation time: %w", l.key, ErrUnavailable)
	}
	return stamp, nil
}

// ConfirmHeld reports nil only while tok is this Lease's current acquisition,
// locally valid, and the leader's newest write on the key is that acquisition's
// last landed one. A store that cannot answer from its leader is ErrUnavailable.
func (l *Lease) ConfirmHeld(ctx context.Context, tok Token) error {
	return l.confirm(ctx, tok, nil)
}

// ConfirmHeldOn is ConfirmHeld with the leader sequence read between two fresh
// samples of the stream that must match stamp, so a stream recreated since the
// grant, with a changed creation time, is ErrLost.
func (l *Lease) ConfirmHeldOn(ctx context.Context, tok Token, stamp StreamStamp) error {
	if stamp.Stream == "" || stamp.Created.IsZero() {
		return fmt.Errorf("kvsync: confirm %s: no stream stamp: %w", l.key, ErrUnavailable)
	}
	return l.confirm(ctx, tok, func() error {
		now, err := l.StreamStamp(ctx)
		if err != nil {
			return err
		}
		if !stamp.Matches(now) {
			return fmt.Errorf("kvsync: confirm %s: stream %s replaced since the grant: %w", l.key, stamp.Stream, ErrLost)
		}
		return nil
	})
}

// confirm checks the acquisition locally, then at the leader, then locally
// again after the last response. sample, when set, runs on each side of the
// sequence read.
func (l *Lease) confirm(ctx context.Context, tok Token, sample func() error) error {
	a, rev, err := l.validAcquisition(tok)
	if err != nil {
		return err
	}
	reader, ok := l.store.(SequenceReader)
	if !ok {
		return fmt.Errorf("kvsync: confirm %s: no leader sequence: %w", l.key, ErrUnavailable)
	}
	if sample != nil {
		if err := sample(); err != nil {
			return err
		}
	}
	seq, err := reader.LastSequence(ctx, l.key)
	if err != nil {
		return fmt.Errorf("kvsync: confirm %s: %w: %w", l.key, ErrUnavailable, err)
	}
	if seq != rev {
		return fmt.Errorf("kvsync: confirm %s: leader is at %d, not %d: %w", l.key, seq, rev, ErrLost)
	}
	if sample != nil {
		if err := sample(); err != nil {
			return err
		}
	}
	again, againRev, err := l.validAcquisition(tok)
	if err != nil {
		return err
	}
	if again != a || againRev != rev {
		return fmt.Errorf("kvsync: confirm %s: acquisition moved during the check: %w", l.key, ErrLost)
	}
	return nil
}

// validAcquisition returns tok's acquisition and its last landed revision while
// it is current and within two thirds of the ttl of that write's send.
func (l *Lease) validAcquisition(tok Token) (*acquisition, uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.cur
	if a == nil || tok.Holder != l.holder || tok.Generation != a.gen {
		return nil, 0, fmt.Errorf("kvsync: confirm %s: not the current acquisition: %w", l.key, ErrLost)
	}
	if time.Since(a.landed) >= 2*l.ttl/3 {
		return nil, 0, fmt.Errorf("kvsync: confirm %s: acquisition is past its validity: %w", l.key, ErrLost)
	}
	return a, a.rev, nil
}
