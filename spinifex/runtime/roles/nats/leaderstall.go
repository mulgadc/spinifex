package nats

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"sync"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// LeaderStallBucket is the KV bucket whose stream leader steps down when its
// own writes stall. A volume lease that cannot renew fences its guest, so a
// leader that keeps its leadership with a stalled store fences guests on every host.
const LeaderStallBucket = "VIPERBLOCK_VOLUME_LEASES"

// leaderStallEvery is how often the leader probes its own writes.
const leaderStallEvery = time.Second

// leaderStallBound is how long a probe write may go unanswered before this
// server counts its store as stalled. A healthy R3 write takes milliseconds.
const leaderStallBound = 3 * time.Second

// leaderStallCooldown is the least time between two step-downs from this
// server. It bounds a leader that cannot commit for another reason, which a
// step-down does not help, to one election in this interval.
const leaderStallCooldown = 30 * time.Second

// leaderStallWatch steps this server down from the leadership of one stream
// when a write to that stream gets no answer within the bound. Raft keeps a
// leader whose store has stalled, because its heartbeats do not touch the store.
type leaderStallWatch struct {
	stream   string
	bound    time.Duration
	cooldown time.Duration

	clustered func() bool
	isLeader  func() bool
	probe     func(ctx context.Context) error
	stepDown  func() error
	now       func() time.Time

	mu       sync.Mutex
	stepping bool
	lastStep time.Time
}

// stalled reports whether a probe error means the write got no answer.
func stalled(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout)
}

// busy reports whether a step-down is in progress or one returned inside the cooldown.
func (w *leaderStallWatch) busy() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stepping || (!w.lastStep.IsZero() && w.now().Sub(w.lastStep) < w.cooldown)
}

// check probes the stream once if this server leads it, and starts a
// step-down when the probe gets no answer. It reports whether it started one.
func (w *leaderStallWatch) check(ctx context.Context) bool {
	if !w.clustered() || !w.isLeader() || w.busy() {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, w.bound)
	err := w.probe(probeCtx)
	cancel()
	if ctx.Err() != nil || !stalled(err) || !w.isLeader() {
		return false
	}

	w.mu.Lock()
	if w.stepping {
		w.mu.Unlock()
		return false
	}
	w.stepping = true
	w.mu.Unlock()

	slog.Warn("nats: a write to a stream this server leads got no answer, so this server steps down from its leadership",
		"stream", w.stream, "bound_ms", otelsetup.Millis(w.bound), "err", err)
	// The step-down writes to the raft log on the same store, so it can block
	// until the store answers. It runs alone so the watch keeps its schedule.
	go func() {
		serr := w.stepDown()
		w.mu.Lock()
		w.stepping = false
		w.lastStep = w.now()
		w.mu.Unlock()
		if serr != nil {
			slog.Warn("nats: the step-down from a stalled stream returned an error", "stream", w.stream, "err", serr)
		}
	}()
	return true
}

// run checks every interval until ctx ends.
func (w *leaderStallWatch) run(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.check(ctx)
		}
	}
}

// kvProbe writes one key of a KV bucket through an in-process connection.
// Each write expects the sequence of the last one, as a lease renewal's
// conditional update does: the check that such a write needs is where a
// stall waits. It publishes to the key's subject, so it binds nothing first.
type kvProbe struct {
	connect func() (*nats.Conn, error)
	subject string

	nc  *nats.Conn
	js  jetstream.JetStream
	seq uint64
}

func (p *kvProbe) write(ctx context.Context) error {
	if p.js == nil {
		nc, err := p.connect()
		if err != nil {
			return err
		}
		js, err := jetstream.New(nc)
		if err != nil {
			nc.Close()
			return err
		}
		p.nc, p.js = nc, js
	}
	var opts []jetstream.PublishOpt
	if p.seq != 0 {
		opts = append(opts, jetstream.WithExpectLastSequencePerSubject(p.seq))
	}
	ack, err := p.js.Publish(ctx, p.subject, []byte(time.Now().UTC().Format(time.RFC3339Nano)), opts...)
	if err != nil {
		// A refused or unanswered write leaves the stored sequence unknown.
		p.seq = 0
		return err
	}
	p.seq = ack.Sequence
	return nil
}

func (p *kvProbe) close() {
	if p.nc != nil {
		p.nc.Close()
	}
}

var probeKeyUnsafe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// probeKey is the server's probe key. Its dots keep it outside the volume key
// pattern, so no volume can own it.
func probeKey(serverName string) string {
	return "stall.probe." + probeKeyUnsafe.ReplaceAllString(serverName, "-")
}

// newLeaderStallWatch guards the stream of LeaderStallBucket on ns. Spinifex
// clients authenticate with the node token, so the bucket is in the global account.
func newLeaderStallWatch(ns *server.Server, opts *server.Options) (*leaderStallWatch, *kvProbe) {
	stream := "KV_" + LeaderStallBucket
	account := server.DEFAULT_GLOBAL_ACCOUNT
	probe := &kvProbe{
		subject: "$KV." + LeaderStallBucket + "." + probeKey(ns.Name()),
		connect: func() (*nats.Conn, error) {
			connOpts := []nats.Option{nats.InProcessServer(ns), nats.Name("spinifex-nats-leader-stall"), nats.MaxReconnects(-1)}
			if opts.Authorization != "" {
				connOpts = append(connOpts, nats.Token(opts.Authorization))
			}
			if opts.Username != "" {
				connOpts = append(connOpts, nats.UserInfo(opts.Username, opts.Password))
			}
			return nats.Connect("", connOpts...)
		},
	}
	w := &leaderStallWatch{
		stream:    stream,
		bound:     leaderStallBound,
		cooldown:  leaderStallCooldown,
		clustered: ns.JetStreamIsClustered,
		isLeader:  func() bool { return ns.JetStreamIsStreamLeader(account, stream) },
		probe:     probe.write,
		stepDown:  func() error { return ns.JetStreamStepdownStream(account, stream) },
		now:       time.Now,
	}
	return w, probe
}

// WatchLeaderStall runs the stall watch on ns until ctx ends.
func WatchLeaderStall(ctx context.Context, ns *server.Server, opts *server.Options) {
	w, probe := newLeaderStallWatch(ns, opts)
	defer probe.close()
	w.run(ctx, leaderStallEvery)
}
