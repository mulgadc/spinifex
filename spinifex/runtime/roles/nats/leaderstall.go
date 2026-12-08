package nats

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"sync"
	"sync/atomic"
	"time"
	_ "unsafe" // for go:linkname

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// LeaderStallBucket is the KV bucket whose stream leader steps down when its
// own writes stall. A volume lease that cannot renew fences its guest, so a
// leader that keeps its leadership with a stalled store fences guests on every host.
const LeaderStallBucket = "VIPERBLOCK_VOLUME_LEASES"

// leaderStallBuckets are the buckets whose stream leaders step down when their
// own writes stall: the volume leases, and the cluster state that holds each
// node's heartbeat, without which a node fences its own guests.
var leaderStallBuckets = []string{LeaderStallBucket, clusterv1.ClusterStateBucket}

// lookupRaftNode is nats-server's lookup of a raft group by name. It takes only
// the server's raft-node lock, so it answers while a stalled store holds the
// stream lock that the exported step-down waits for.
//
//go:linkname lookupRaftNode github.com/nats-io/nats-server/v2/server.(*Server).lookupRaftNode
func lookupRaftNode(s *server.Server, group string) server.RaftNode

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
	server   string
	stream   string
	bound    time.Duration
	cooldown time.Duration

	clustered func() bool
	isLeader  func() bool
	probe     func(ctx context.Context) error
	group     *raftGroup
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
	if !w.clustered() {
		return false
	}
	// Every replica learns what it needs to step down before it leads, as
	// its first turn as leader can begin with a stalled store.
	if w.group != nil {
		w.group.learn()
	}
	if !w.isLeader() || w.busy() {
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
		"server", w.server, "stream", w.stream, "bound_ms", otelsetup.Millis(w.bound), "err", err)
	// The step-down can wait on the stalled store, so it runs alone and the
	// watch keeps its schedule.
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

// kvProbe publishes one KV key through an in-process connection, binding
// nothing first. Each write expects the last one's sequence, as a renewal's
// conditional update does, because that check is where a stalled store waits.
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

// newLeaderStallWatch guards the stream of bucket on ns. Spinifex clients
// authenticate with the node token, so the bucket is in the global account.
func newLeaderStallWatch(ns *server.Server, opts *server.Options, bucket string) (*leaderStallWatch, *kvProbe) {
	stream := "KV_" + bucket
	account := server.DEFAULT_GLOBAL_ACCOUNT
	probe := &kvProbe{
		subject: "$KV." + bucket + "." + probeKey(ns.Name()),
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
	group := &raftGroup{ns: ns, account: account, stream: stream}
	w := &leaderStallWatch{
		server:    ns.Name(),
		stream:    stream,
		bound:     leaderStallBound,
		cooldown:  leaderStallCooldown,
		clustered: ns.JetStreamIsClustered,
		isLeader:  func() bool { return ns.JetStreamIsStreamLeader(account, stream) },
		probe:     probe.write,
		group:     group,
		stepDown:  group.stepDown,
		now:       time.Now,
	}
	return w, probe
}

// raftGroup steps a server down from one stream through the stream's raft
// node. The exported step-down reads that node under the stream lock, which a
// stalled store holds until it resumes; the raft node lookup does not.
type raftGroup struct {
	ns      *server.Server
	account string
	stream  string

	name     atomic.Pointer[string]
	learning atomic.Bool
	tried    atomic.Int64 // unix ns of the last lookup, so a missing stream is asked about rarely
}

// raftGroupRetry is the least time between two lookups of the group name.
const raftGroupRetry = 10 * time.Second

// learn records the stream's raft group name in the background, unless it is
// known or being learned. The lookup reads the stream, so it can wait on a
// stalled store; it then holds only its own goroutine.
func (g *raftGroup) learn() {
	now := time.Now().UnixNano()
	if g.known() != "" || now-g.tried.Load() < int64(raftGroupRetry) || !g.learning.CompareAndSwap(false, true) {
		return
	}
	g.tried.Store(now)
	go func() {
		defer g.learning.Store(false)
		if name := raftGroupOf(g.ns, g.account, g.stream); name != "" {
			g.name.Store(&name)
		}
	}()
}

func (g *raftGroup) known() string {
	if p := g.name.Load(); p != nil {
		return *p
	}
	return ""
}

// stepDown steps down through the raft node of the learned group. With none
// known, as when the store stalled before it was learned, it steps down from
// each group in the account whose apply has stopped, found without the stream
// lock; only if there is none does it use the exported step-down.
func (g *raftGroup) stepDown() error {
	if name := g.known(); name != "" {
		if n := lookupRaftNode(g.ns, name); n != nil {
			return n.StepDown()
		}
		// The stream was made again under another group.
		g.name.Store(nil)
	}
	stalled := stalledLeaderGroups(g.ns, g.account, applyStallSample)
	var errs []error
	for _, name := range stalled {
		if n := lookupRaftNode(g.ns, name); n != nil {
			errs = append(errs, n.StepDown())
		}
	}
	if len(stalled) > 0 {
		return errors.Join(errs...)
	}
	return g.ns.JetStreamStepdownStream(g.account, g.stream)
}

// applyStallSample is how long a group's applied index must stand still, with
// committed entries waiting, for its apply to count as stopped.
const applyStallSample = 500 * time.Millisecond

// stalledLeaderGroups names the raft groups in account that ns leads and whose
// applied index did not move over sample while committed entries waited. It
// reads only raft state, never a stream, so it answers during a store stall.
func stalledLeaderGroups(ns *server.Server, account string, sample time.Duration) []string {
	read := func() map[string]server.RaftzGroup {
		st := ns.Raftz(&server.RaftzOptions{AccountFilter: account})
		if st == nil {
			return nil
		}
		return (*st)[account]
	}
	before := read()
	<-time.After(sample)
	var stalled []string
	for name, now := range read() {
		was, ok := before[name]
		if ok && now.State == server.Leader.String() && was.State == server.Leader.String() && now.Applied == was.Applied && now.Committed > now.Applied {
			stalled = append(stalled, name)
		}
	}
	return stalled
}

// raftGroupOf names the raft group of stream in account on ns, or "" when ns
// does not report it.
func raftGroupOf(ns *server.Server, account, stream string) string {
	d, err := ns.JszAccount(&server.JSzOptions{Account: account, Streams: true, RaftGroups: true})
	if err != nil || d == nil {
		return ""
	}
	for _, sd := range d.Streams {
		if sd.Name == stream {
			return sd.RaftGroup
		}
	}
	return ""
}

// WatchLeaderStall runs a stall watch for each guarded bucket on ns until ctx ends.
func WatchLeaderStall(ctx context.Context, ns *server.Server, opts *server.Options) {
	var wg sync.WaitGroup
	for _, bucket := range leaderStallBuckets {
		w, probe := newLeaderStallWatch(ns, opts, bucket)
		wg.Go(func() {
			defer probe.close()
			w.run(ctx, leaderStallEvery)
		})
	}
	wg.Wait()
}
