package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/release/releasebuild"
	hostsystemd "github.com/mulgadc/spinifex/spinifex/operator/host/systemd"
	instancecache "github.com/mulgadc/spinifex/spinifex/runtime/compute/cache"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// beats is a heartbeat table shared by the nodes of one test, on a clock the
// test moves.
type beats struct {
	mu  sync.Mutex
	now time.Time
	hb  map[string]*Heartbeat
}

func newBeats() *beats {
	return &beats{now: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC), hb: map[string]*Heartbeat{}}
}

func (b *beats) clock() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.now
}

func (b *beats) advance(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.now = b.now.Add(d)
}

func (b *beats) put(node, build string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hb[node] = &Heartbeat{Node: node, Build: build, Timestamp: b.now.Format(time.RFC3339)}
}

func (b *beats) read(_ context.Context, node string) (*Heartbeat, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	h, ok := b.hb[node]
	if !ok {
		return nil, jetstream.ErrKeyNotFound
	}
	c := *h
	return &c, nil
}

// clusterConfigKV is the cluster-config bucket the daemon creates.
func clusterConfigKV(t *testing.T) (*releasebuild.Store, jetstream.KeyValue) {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	m, err := NewJetStreamManager(nc)
	require.NoError(t, err)
	require.NoError(t, m.InitClusterConfigBucket())
	store, err := m.ReleaseBuildStore(t.Context())
	require.NoError(t, err)
	kv, err := js.KeyValue(t.Context(), ClusterConfigBucket)
	require.NoError(t, err)
	return store, kv
}

// check is node's start check on build; its waits move the shared clock.
func (b *beats) check(store *releasebuild.Store, node, build string, peers ...string) *buildCheck {
	return &buildCheck{
		own:       build,
		peers:     peers,
		store:     store,
		readPeer:  b.read,
		publish:   func() error { b.put(node, build); return nil },
		now:       b.clock,
		sleep:     func(_ context.Context, d time.Duration) error { b.advance(d); return nil },
		interval:  time.Hour, // the check's own publishes are the test's
	}
}

// start runs the check and, when it passes, hands off to the steady heartbeat.
func (c *buildCheck) start(ctx context.Context) error {
	handoff, err := c.run(ctx)
	if err == nil {
		handoff()
	}
	return err
}

func recorded(t *testing.T, store *releasebuild.Store) string {
	t.Helper()
	build, _, err := store.Read(t.Context())
	require.NoError(t, err)
	return build
}

func legacyLevel(t *testing.T, kv jetstream.KeyValue) int {
	t.Helper()
	e, err := kv.Get(t.Context(), releasebuild.LegacyLevelKey)
	require.NoError(t, err)
	var rec struct {
		Level int `json:"level"`
	}
	require.NoError(t, json.Unmarshal(e.Value(), &rec))
	return rec.Level
}

// The first start records its build and fences the legacy level, so a release
// from before the check refuses at its own start.
func TestBuildCheck_FirstStartRecordsTheBuildAndFencesTheLegacyLevel(t *testing.T) {
	store, kv := clusterConfigKV(t)
	_, err := kv.Put(t.Context(), releasebuild.LegacyLevelKey, []byte(`{"level":1,"hold":{"held":false,"level":0}}`))
	require.NoError(t, err)
	b := newBeats()

	require.NoError(t, b.check(store, "n1", "v1.27.0", "n2").start(t.Context()))
	assert.Equal(t, "v1.27.0", recorded(t, store))
	assert.Equal(t, releasebuild.FenceLevel, legacyLevel(t, kv))
	h, err := b.read(t.Context(), "n1")
	require.NoError(t, err)
	assert.Equal(t, "v1.27.0", h.Build, "the check publishes the node's build before it reads its peers")
	assert.False(t, h.GatewayEndpointsReady)
}

// A newer build raises the record; an older one refuses permanently and names
// both builds.
func TestBuildCheck_RaisesTheRecordAndRefusesBelowIt(t *testing.T) {
	store, _ := clusterConfigKV(t)
	require.NoError(t, store.Write(t.Context(), "v1.27.0", 0))
	b := newBeats()

	require.NoError(t, b.check(store, "n1", "v1.27.0-4-gabc1234", "n2").start(t.Context()))
	assert.Equal(t, "v1.27.0-4-gabc1234", recorded(t, store))

	b2 := newBeats()
	err := b2.check(store, "n2", "v1.27.0", "n1").start(t.Context())
	require.ErrorIs(t, err, errStartupPermanent)
	assert.ErrorContains(t, err, "v1.27.0-4-gabc1234")
	assert.Equal(t, "v1.27.0-4-gabc1234", recorded(t, store), "a refused start writes nothing")
	_, err = b2.read(t.Context(), "n2")
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound, "a build below the record refuses before it looks live, so recovery is not held off")
}

// A node that passed the check keeps its build heartbeat current until the
// steady heartbeat takes over, so a slow boot does not let another build start.
func TestBuildCheck_KeepsBeatingUntilTheHandoff(t *testing.T) {
	store, _ := clusterConfigKV(t)
	var mu sync.Mutex
	published := 0
	b := newBeats()
	c := b.check(store, "n1", "v1.27.0", "n2")
	c.interval = time.Millisecond
	c.publish = func() error {
		mu.Lock()
		defer mu.Unlock()
		published++
		return nil
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return published
	}

	handoff, err := c.run(t.Context())
	require.NoError(t, err)
	after := count()
	require.Eventually(t, func() bool { return count() > after+2 }, 5*time.Second, time.Millisecond,
		"the build heartbeat stops when the check returns")

	handoff()
	stopped := count()
	<-time.After(20 * time.Millisecond)
	assert.Equal(t, stopped, count(), "the build heartbeat goes on after the handoff")
}

// A current peer on another build refuses the start once the wait for it to
// go stale ends, and the record is not raised.
func TestBuildCheck_RefusesAPeerOnAnotherBuild(t *testing.T) {
	store, _ := clusterConfigKV(t)
	require.NoError(t, store.Write(t.Context(), "v1.27.0", 0))
	b := newBeats()
	c := b.check(store, "n1", "v1.28.0", "n2")
	c.readPeer = func(ctx context.Context, node string) (*Heartbeat, error) {
		b.put("n2", "v1.27.0") // a running peer keeps beating
		return b.read(ctx, node)
	}

	err := c.start(t.Context())
	require.ErrorIs(t, err, errStartupPermanent)
	assert.ErrorContains(t, err, "node n2 runs v1.27.0 but this node runs v1.28.0")
	assert.Equal(t, "v1.27.0", recorded(t, store))
}

// A peer stopped for an all-stop upgrade still has a current heartbeat from
// the old build; the start waits until it is stale, then starts.
func TestBuildCheck_WaitsOutAStoppedPeersHeartbeat(t *testing.T) {
	store, _ := clusterConfigKV(t)
	require.NoError(t, store.Write(t.Context(), "v1.27.0", 0))
	b := newBeats()
	b.put("n2", "v1.27.0")
	start := b.clock()

	require.NoError(t, b.check(store, "n1", "v1.28.0", "n2").start(t.Context()))
	assert.Greater(t, b.clock().Sub(start), instancecache.NodeStaleAfter)
	assert.Equal(t, "v1.28.0", recorded(t, store))
}

// Two nodes on different builds that start together against one record: at
// least one refuses, because each publishes before it reads the other and
// both keep publishing while they wait.
func TestBuildCheck_TwoBuildsStartingTogetherDoNotBothStart(t *testing.T) {
	store, _ := clusterConfigKV(t)
	require.NoError(t, store.Write(t.Context(), "v1.27.0", 0))
	b := newBeats()
	c1 := b.check(store, "n1", "v1.27.0", "n2")
	c2 := b.check(store, "n2", "v1.28.0", "n1")
	// Each node's heartbeat stays current while its own check runs.
	running := map[string]bool{}
	var mu sync.Mutex
	for _, c := range []*buildCheck{c1, c2} {
		c.readPeer = func(ctx context.Context, node string) (*Heartbeat, error) {
			mu.Lock()
			if running[node] {
				b.put(node, map[string]string{"n1": "v1.27.0", "n2": "v1.28.0"}[node])
			}
			mu.Unlock()
			return b.read(ctx, node)
		}
	}
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, c := range []*buildCheck{c1, c2} {
		node := []string{"n1", "n2"}[i]
		mu.Lock()
		running[node] = true
		mu.Unlock()
		wg.Go(func() {
			// A node that starts keeps beating; a refused one stops.
			if errs[i] = c.start(t.Context()); errs[i] != nil {
				mu.Lock()
				running[node] = false
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	refused := 0
	for _, err := range errs {
		if err != nil {
			require.ErrorIs(t, err, errStartupPermanent)
			refused++
		}
	}
	assert.GreaterOrEqual(t, refused, 1, "two builds both started")
}

// A formation built from a checkout with no tags starts: every node runs one
// build. It has no version to record, and it still fences older releases.
func TestBuildCheck_AFormationOnOneUnversionedBuildStarts(t *testing.T) {
	for _, build := range []string{"dev", "72f2ee9", "72f2ee9-dirty.fedfd15dd"} {
		t.Run(build, func(t *testing.T) {
			store, kv := clusterConfigKV(t)
			b := newBeats()
			nodes := []string{"n1", "n2", "n3"}
			for i, n := range nodes {
				peers := slices.Delete(slices.Clone(nodes), i, i+1)
				require.NoError(t, b.check(store, n, build, peers...).start(t.Context()))
			}
			assert.Empty(t, recorded(t, store))
			assert.Equal(t, releasebuild.FenceLevel, legacyLevel(t, kv))
		})
	}
}

// A build with no version is still a different build from a versioned peer.
func TestBuildCheck_AnUnversionedBuildRefusesBesideAnotherBuild(t *testing.T) {
	store, _ := clusterConfigKV(t)
	require.NoError(t, store.Write(t.Context(), "v1.28.0", 0))
	b := newBeats()
	c := b.check(store, "n1", "72f2ee9", "n2")
	c.readPeer = func(ctx context.Context, node string) (*Heartbeat, error) {
		b.put("n2", "v1.28.0") // a running peer keeps beating
		return b.read(ctx, node)
	}

	err := c.start(t.Context())
	require.ErrorIs(t, err, errStartupPermanent)
	assert.ErrorContains(t, err, "node n2 runs v1.28.0 but this node runs 72f2ee9")
}

// Nodes of one release installed from the ISO, the tarball and a dev release
// carry different build tags, and start together without a wait.
func TestBuildCheck_BuildTagsDoNotSeparateOneRelease(t *testing.T) {
	store, _ := clusterConfigKV(t)
	b := newBeats()
	start := b.clock()
	require.NoError(t, b.check(store, "n1", "v1.29.0", "n2", "n3").start(t.Context()))
	require.NoError(t, b.check(store, "n2", "v1.29.0-dirty.6ace6eac8", "n1", "n3").start(t.Context()))
	require.NoError(t, b.check(store, "n3", "v1.29.0-dev", "n1", "n2").start(t.Context()))
	assert.Equal(t, start, b.clock(), "a build tag made a node wait for its peer")
	assert.Equal(t, "v1.29.0", recorded(t, store))
}

// A lost swap starts the check again from the read.
func TestBuildCheck_ALostSwapRereadsTheRecord(t *testing.T) {
	store, kv := clusterConfigKV(t)
	b := newBeats()
	c := b.check(store, "n1", "v1.27.0", "n2")
	raced := false
	c.readPeer = func(ctx context.Context, node string) (*Heartbeat, error) {
		if !raced {
			raced = true
			_, err := kv.Create(ctx, releasebuild.Key, []byte(`{"build":"v1.28.0"}`))
			require.NoError(t, err)
		}
		return b.read(ctx, node)
	}
	err := c.start(t.Context())
	require.ErrorIs(t, err, errStartupPermanent, "the reread finds a newer build")
	assert.Equal(t, "v1.28.0", recorded(t, store))
}

// The daemon unit does not restart a release build refusal, so a node on the
// wrong build stops, its heartbeat goes stale, and its peers can start.
func TestReleaseRefusal_IsNotRestartedByTheDaemonUnit(t *testing.T) {
	unit := hostsystemd.Units["spinifex-daemon.service"]
	assert.Contains(t, unit, fmt.Sprintf("\nRestartPreventExitStatus=%d\n", exitReleaseRefused))
}
