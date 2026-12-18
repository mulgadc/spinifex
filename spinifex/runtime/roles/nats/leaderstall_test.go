package nats

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"time"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs/viperblock/dirty"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeWatch is a stall watch over a fake stream: a leader flag, a probe that
// waits for its context, and a step-down that records each call.
type fakeWatch struct {
	*leaderStallWatch

	mu       sync.Mutex
	leader   bool
	probes   int
	steps    chan struct{}
	release  chan struct{}
	clock    time.Time
	answered bool
	probeErr error
}

func newFakeWatch() *fakeWatch {
	f := &fakeWatch{leader: true, steps: make(chan struct{}, 4), release: make(chan struct{}), clock: time.Unix(1_000_000, 0)}
	f.leaderStallWatch = &leaderStallWatch{
		stream:    "KV_TEST",
		bound:     20 * time.Millisecond,
		cooldown:  time.Minute,
		clustered: func() bool { return true },
		isLeader: func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.leader
		},
		probe: func(ctx context.Context) error {
			f.mu.Lock()
			f.probes++
			answered, err := f.answered, f.probeErr
			f.mu.Unlock()
			if answered {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		},
		stepDown: func() error {
			f.steps <- struct{}{}
			<-f.release
			return nil
		},
		now: func() time.Time {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.clock
		},
	}
	return f
}

func (f *fakeWatch) set(fn func(*fakeWatch)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

// waitIdle waits for the step-down goroutine to record its return.
func (f *fakeWatch) waitIdle(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return !f.busyNow() }, 5*time.Second, time.Millisecond)
}

func (f *fakeWatch) busyNow() bool {
	f.leaderStallWatch.mu.Lock()
	defer f.leaderStallWatch.mu.Unlock()
	return f.stepping
}

func TestLeaderStall_AnUnansweredProbeStepsDown(t *testing.T) {
	f := newFakeWatch()

	require.True(t, f.check(t.Context()), "the first probe got no answer and the leader did not step down")
	select {
	case <-f.steps:
	case <-time.After(5 * time.Second):
		t.Fatal("no step-down reached the server")
	}
	assert.False(t, f.check(t.Context()), "a second step-down started while the first was still blocked")
	close(f.release)
	f.waitIdle(t)
}

func TestLeaderStall_AFollowerDoesNothing(t *testing.T) {
	f := newFakeWatch()
	f.set(func(f *fakeWatch) { f.leader = false })

	assert.False(t, f.check(t.Context()))
	assert.Zero(t, f.probes, "a follower probed a stream it does not lead")
}

func TestLeaderStall_AnAnsweredProbeKeepsTheLeadership(t *testing.T) {
	for name, err := range map[string]error{
		"acknowledged":             nil,
		"refused for its sequence": errors.New("wrong last sequence"),
		"no stream":                jetstream.ErrNoStreamResponse,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeWatch()
			f.set(func(f *fakeWatch) { f.answered, f.probeErr = true, err })
			assert.False(t, f.check(t.Context()), "an answered probe moved the leadership")
		})
	}
}

func TestLeaderStall_NoSecondStepDownInsideTheCooldown(t *testing.T) {
	f := newFakeWatch()
	close(f.release)

	require.True(t, f.check(t.Context()))
	<-f.steps
	f.waitIdle(t)

	f.set(func(f *fakeWatch) { f.clock = f.clock.Add(f.cooldown - time.Second) })
	assert.False(t, f.check(t.Context()), "stepped down again inside the cooldown")

	f.set(func(f *fakeWatch) { f.clock = f.clock.Add(2 * time.Second) })
	assert.True(t, f.check(t.Context()), "a stall after the cooldown did not step down")
	<-f.steps
	f.waitIdle(t)
}

func TestLeaderStall_LeadershipLostDuringTheProbeIsNotSteppedDown(t *testing.T) {
	f := newFakeWatch()
	f.probe = func(ctx context.Context) error {
		f.set(func(f *fakeWatch) { f.leader = false })
		<-ctx.Done()
		return ctx.Err()
	}
	assert.False(t, f.check(t.Context()))
}

// TestLeaderStall_ProbeKeyIsNoVolume: a probe key a volume could own would
// replace that volume's lease.
func TestLeaderStall_ProbeKeyIsNoVolume(t *testing.T) {
	for _, name := range []string{"spinifex-nats-node4", "stall-n1", "odd name/with:chars"} {
		key := probeKey(name)
		assert.False(t, dirty.VolumeKeyPattern.MatchString(key), "probe key %q matches the volume key pattern", key)
	}
}

// startLeaderStallCluster is three in-process JetStream servers with the
// lease bucket at R3, and a stall watch for each.
func startLeaderStallCluster(t *testing.T, bucket string) ([]*server.Server, []*leaderStallWatch, []*kvProbe, jetstream.KeyValue) {
	t.Helper()
	seed := []*url.URL{{Scheme: "nats", Host: "127.0.0.1:1"}}
	var servers []*server.Server
	for i := range 3 {
		opts := &server.Options{
			ServerName: fmt.Sprintf("stall-%d", i), Host: "127.0.0.1", Port: server.RANDOM_PORT,
			JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
			Cluster: server.ClusterOpts{Name: "leader-stall", Host: "127.0.0.1", Port: server.RANDOM_PORT},
			Routes:  seed,
		}
		ns, err := server.NewServer(opts)
		require.NoError(t, err)
		ns.Start()
		require.True(t, ns.ReadyForConnections(10*time.Second))
		t.Cleanup(ns.Shutdown)
		if i == 0 {
			seed = []*url.URL{{Scheme: "nats", Host: ns.ClusterAddr().String()}}
		}
		servers = append(servers, ns)
	}
	nc, err := nats.Connect(servers[0].ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	var kv jetstream.KeyValue
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		var err error
		kv, err = js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: bucket, TTL: 45 * time.Second, History: 1, Replicas: 3})
		return err == nil
	}, 60*time.Second, 200*time.Millisecond, "the lease bucket was never created")

	watches := make([]*leaderStallWatch, len(servers))
	probes := make([]*kvProbe, len(servers))
	for i, ns := range servers {
		w, probe := newLeaderStallWatch(ns, &server.Options{}, bucket)
		t.Cleanup(probe.close)
		watches[i], probes[i] = w, probe
	}
	require.Eventually(t, func() bool { return leaderOf(watches) >= 0 }, 30*time.Second, 100*time.Millisecond, "no lease stream leader")
	return servers, watches, probes, kv
}

func leaderOf(watches []*leaderStallWatch) int {
	for i, w := range watches {
		if w.isLeader() {
			return i
		}
	}
	return -1
}

// TestLeaderStall_AHealthyLeaderKeepsItsLeadership: the real probe against a
// healthy cluster must never read as a stall.
func TestLeaderStall_AHealthyLeaderKeepsItsLeadership(t *testing.T) {
	t.Parallel()
	for _, bucket := range leaderStallBuckets {
		t.Run(bucket, func(t *testing.T) {
			t.Parallel()
			servers, watches, probes, kv := startLeaderStallCluster(t, bucket)
			leader := leaderOf(watches)
			var last uint64
			for i := range 30 {
				for _, w := range watches {
					require.False(t, w.check(t.Context()), "probe %d on a healthy cluster stepped a leader down", i)
				}
				require.Greater(t, probes[leader].seq, last, "probe %d was not stored", i)
				last = probes[leader].seq
			}
			assert.Equal(t, leader, leaderOf(watches))
			entry, err := kv.Get(t.Context(), probeKey(servers[leader].Name()))
			require.NoError(t, err, "the probe key is not in the bucket")
			assert.Equal(t, last, entry.Revision())
			for i, p := range probes {
				if i != leader {
					assert.Zero(t, p.seq, "a follower wrote a probe")
				}
			}
		})
	}
}

// TestLeaderStall_ARefusedProbeIsFollowedByAnUnconditionalOne: a probe whose
// key expired or moved on must not stay refused for its sequence.
func TestLeaderStall_ARefusedProbeIsFollowedByAnUnconditionalOne(t *testing.T) {
	t.Parallel()
	_, watches, probes, _ := startLeaderStallCluster(t, LeaderStallBucket)
	p := probes[leaderOf(watches)]
	require.NoError(t, p.write(t.Context()))
	p.seq += 1000

	err := p.write(t.Context())
	require.Error(t, err, "a write expecting the wrong sequence was stored")
	assert.False(t, stalled(err), "a refusal read as a stall: %v", err)
	require.NoError(t, p.write(t.Context()), "the probe after a refusal still expected the old sequence")
}

// TestLeaderStall_AStalledProbeMovesTheLeadership: the real step-down, driven
// by a probe that waits past the bound, puts another server in the lead.
func TestLeaderStall_AStalledProbeMovesTheLeadership(t *testing.T) {
	t.Parallel()
	// Every guarded bucket: the cluster state holds the heartbeats a node
	// fences its own guests without.
	for _, bucket := range leaderStallBuckets {
		t.Run(bucket, func(t *testing.T) {
			t.Parallel()
			_, watches, _, _ := startLeaderStallCluster(t, bucket)
			leader := leaderOf(watches)
			w := watches[leader]
			w.bound = 50 * time.Millisecond
			w.probe = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }

			require.True(t, w.check(t.Context()))
			require.Eventually(t, func() bool {
				l := leaderOf(watches)
				return l >= 0 && l != leader
			}, 30*time.Second, 100*time.Millisecond, "the leadership did not move after the step-down")
		})
	}
}

// TestLeaderStall_StepDownThroughTheRaftGroup: every replica learns the raft
// group, a step-down through it moves the leadership, and a group that is gone
// falls back to the exported step-down, which also moves it.
func TestLeaderStall_StepDownThroughTheRaftGroup(t *testing.T) {
	t.Parallel()
	servers, watches, _, _ := startLeaderStallCluster(t, clusterv1.ClusterStateBucket)
	stream := "KV_" + clusterv1.ClusterStateBucket
	moves := func(stepDown func() error) {
		t.Helper()
		leader := leaderOf(watches)
		require.NoError(t, stepDown())
		require.Eventually(t, func() bool {
			l := leaderOf(watches)
			return l >= 0 && l != leader
		}, 30*time.Second, 100*time.Millisecond, "the leadership did not move after the step-down")
	}

	// Every replica learns the group from its checks, followers included, so
	// a server that is elected later can step down at once.
	for _, w := range watches {
		w.check(t.Context())
	}
	for i, w := range watches {
		require.Eventually(t, func() bool { return w.group.known() != "" }, 10*time.Second, 50*time.Millisecond, "server %d never learned the raft group", i)
		require.NotNil(t, lookupRaftNode(servers[i], w.group.known()))
	}
	moves(watches[leaderOf(watches)].group.stepDown)
	moves(watches[leaderOf(watches)].group.stepDown)

	gone := "no-such-group"
	g := &raftGroup{ns: servers[leaderOf(watches)], account: server.DEFAULT_GLOBAL_ACCOUNT, stream: stream}
	g.name.Store(&gone)
	moves(g.stepDown)
	require.Empty(t, g.known(), "a group that is gone was kept")
}
