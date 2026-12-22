package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/release/releasebuild"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	instancecache "github.com/mulgadc/spinifex/spinifex/runtime/compute/cache"
	"github.com/nats-io/nats.go/jetstream"
)

// ReleaseBuildStore returns the formation's release record over the
// cluster-config bucket, which has no TTL. Reads go to the stream leader.
func (m *JetStreamManager) ReleaseBuildStore(ctx context.Context) (*releasebuild.Store, error) {
	if m.clusterConfig == nil {
		return nil, errors.New("cluster config KV not initialized")
	}
	kv, err := m.clusterConfig.KV(ctx)
	if err != nil {
		return nil, err
	}
	return releasebuild.NewStore(kvstore.LeaderKV(m.js, kv)), nil
}

// AttachReleaseBuild opens the buckets an operator command reads that a daemon
// already created, without creating either. A missing cluster-state bucket is
// reported as unavailable heartbeats rather than created.
func (m *JetStreamManager) AttachReleaseBuild(ctx context.Context) (*releasebuild.Store, error) {
	kv, err := m.js.KeyValue(ctx, ClusterConfigBucket)
	if err != nil {
		return nil, fmt.Errorf("cluster config bucket %s is unavailable: %w", ClusterConfigBucket, err)
	}
	if state, serr := m.js.KeyValue(ctx, ClusterStateBucket); serr == nil {
		m.clusterKV = state
	}
	return releasebuild.NewStore(kvstore.LeaderKV(m.js, kv)), nil
}

// exitReleaseRefused is the exit code of a release build refusal. The daemon
// unit lists it in RestartPreventExitStatus.
const exitReleaseRefused = 78

// buildCheck is the start check: this node's build must be the same as every
// current peer's and must not be below the record.
type buildCheck struct {
	own      string
	peers    []string
	store    *releasebuild.Store
	readPeer func(ctx context.Context, node string) (*Heartbeat, error)
	// publish writes this node's heartbeat with its build, not yet ready.
	publish  func() error
	now      func() time.Time
	sleep    func(ctx context.Context, d time.Duration) error
	interval time.Duration
}

// heartbeatCurrent reports whether h was written within NodeStaleAfter of now.
func heartbeatCurrent(h *Heartbeat, now time.Time) bool {
	written, err := time.Parse(time.RFC3339, h.Timestamp)
	return err == nil && now.UTC().Sub(written.UTC()) <= instancecache.NodeStaleAfter
}

// run publishes this node's heartbeat and keeps it current, so a peer
// starting on another build at the same time sees it. A build below the
// record refuses before it publishes, so a node that restarts on it does not
// look live. On success the returned handoff stops the publishing; until it is
// called the heartbeat stays current. A refusal wraps errStartupPermanent; any
// other failure is retried.
func (c *buildCheck) run(ctx context.Context) (handoff func(), err error) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	publishing := false
	handoff = func() {
		cancel()
		if publishing {
			<-done
		}
	}
	err = retryStartCheck(ctx, c.sleep, func() error {
		if !publishing {
			if err := c.admit(ctx); err != nil {
				return err
			}
		}
		if err := c.publish(); err != nil {
			return fmt.Errorf("publish heartbeat: %w", err)
		}
		if !publishing {
			publishing = true
			go c.keepPublishing(ctx, done)
		}
		return permanent(c.once(ctx))
	})
	if err != nil {
		handoff()
		return nil, err
	}
	return handoff, nil
}

// admit checks this build against the record only.
func (c *buildCheck) admit(ctx context.Context) error {
	recorded, _, err := c.store.Read(ctx)
	if err != nil {
		return err
	}
	_, err = releasebuild.Admit(c.own, recorded)
	return permanent(err)
}

func permanent(err error) error {
	if errors.Is(err, releasebuild.ErrRefused) {
		return fmt.Errorf("%w: %w", errStartupPermanent, err)
	}
	return err
}

func (c *buildCheck) keepPublishing(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	t := time.NewTicker(c.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.publish(); err != nil {
				slog.Warn("Start check: heartbeat not published", "error", err)
			}
		}
	}
}

// once reads the record, waits out peers on another build, and records this
// build when it is newer. A lost swap starts again from the read.
func (c *buildCheck) once(ctx context.Context) error {
	for {
		recorded, rev, err := c.store.Read(ctx)
		if err != nil {
			return err
		}
		raise, err := releasebuild.Admit(c.own, recorded)
		if err != nil {
			return err
		}
		if err := c.waitPeers(ctx); err != nil {
			return err
		}
		if !raise && recorded != "" {
			return nil
		}
		// The legacy fence first, so a start that stops between the two writes, or
		// a build with no version to record, still keeps an older release out.
		if err := c.store.Fence(ctx); err != nil {
			return err
		}
		if !raise {
			return nil
		}
		err = c.store.Write(ctx, c.own, rev)
		if !kvstore.IsRevisionConflict(err) {
			if err == nil {
				slog.Info("Formation release recorded", "build", c.own, "previous", recorded)
			}
			return err
		}
	}
}

// waitPeers waits until no peer has a current heartbeat on another build,
// for at most one stale period and one beat, which covers an all-stop upgrade.
func (c *buildCheck) waitPeers(ctx context.Context) error {
	deadline := c.now().Add(instancecache.NodeStaleAfter + c.interval)
	for {
		node, build, err := c.differentPeer(ctx)
		if err != nil || node == "" {
			return err
		}
		if !c.now().Before(deadline) {
			if build == "" {
				build = "a release from before this check"
			}
			return fmt.Errorf("%w: node %s runs %s but this node runs %s; run one build on every node", releasebuild.ErrRefused, node, build, c.own)
		}
		slog.Info("Start check: waiting for a peer on another build to stop", "peer", node, "peer_build", build, "build", c.own)
		if err := c.sleep(ctx, min(c.interval/2, deadline.Sub(c.now()))); err != nil {
			return err
		}
	}
}

// differentPeer returns the first peer with a current heartbeat on another
// build, or "" when there is none.
func (c *buildCheck) differentPeer(ctx context.Context) (node, build string, err error) {
	for _, p := range c.peers {
		h, err := c.readPeer(ctx, p)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return "", "", fmt.Errorf("read heartbeat of %s: %w", p, err)
		}
		if heartbeatCurrent(h, c.now()) && !releasebuild.Same(h.Build, c.own) {
			return p, h.Build, nil
		}
	}
	return "", "", nil
}

// startCheckSleep waits d or until ctx ends.
func startCheckSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// retryStartCheck runs fn with the startup backoff (500ms to 10s) until it
// succeeds, fails permanently, or ctx is cancelled, so a cluster outage of
// any length leaves the daemon retrying rather than abandoning bootstrap.
func retryStartCheck(ctx context.Context, sleep func(context.Context, time.Duration) error, fn func() error) error {
	delay := 500 * time.Millisecond
	start := time.Now()
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil || errors.Is(err, errStartupPermanent) {
			return err
		}
		if ctx.Err() != nil {
			return fmt.Errorf("start check cancelled after %d attempts: %w", attempt, err)
		}
		slog.Warn("Start check failed; retrying", "error", err, "attempt", attempt, "elapsed_ms", otelsetup.Millis(time.Since(start)))
		if serr := sleep(ctx, delay); serr != nil {
			return fmt.Errorf("start check cancelled after %d attempts: %w", attempt, err)
		}
		delay = min(delay*2, 10*time.Second)
	}
}

// checkReleaseBuild runs the start check against the record and the peers.
// Its heartbeat stays current until the steady heartbeat starts.
func (d *Daemon) checkReleaseBuild() error {
	store, err := d.jsManager.ReleaseBuildStore(d.ctx)
	if err != nil {
		return err
	}
	nodes := slices.Sorted(maps.Keys(d.clusterConfig.Nodes))
	c := &buildCheck{
		own:       buildVersion,
		peers:     slices.DeleteFunc(nodes, func(n string) bool { return n == d.node }),
		store:     store,
		readPeer:  d.jsManager.ReadHeartbeatLeader,
		publish:   func() error { return d.jsManager.WriteHeartbeat(d.baseHeartbeat()) },
		now:       time.Now,
		sleep:     startCheckSleep,
		interval:  heartbeatInterval,
	}
	handoff, err := c.run(d.ctx)
	if err != nil {
		return err
	}
	d.startBeatHandoff = handoff
	return nil
}
