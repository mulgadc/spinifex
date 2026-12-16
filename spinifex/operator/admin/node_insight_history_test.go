package admin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mulgadc/bluebottle/pkg/iampolicy"
	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storeReads counts the JetStream API requests made against the network-test
// bucket: a key listing opens a consumer, and a record read is a message get.
type storeReads struct {
	pub     *nats.Conn
	barrier chan struct{}

	mu       sync.Mutex
	listings int
	gets     int
}

// storeReadsBarrier follows the counted requests on the client connection, so
// the handler has seen every earlier request once it sees the barrier.
const storeReadsBarrier = "$JS.API.TEST.BARRIER"

func countStoreReads(t *testing.T, ns *server.Server, pub *nats.Conn) *storeReads {
	t.Helper()
	nc, err := nats.Connect(ns.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	r := &storeReads{pub: pub, barrier: make(chan struct{}, 1)}
	stream := "KV_" + networkTestBucket
	_, err = nc.Subscribe("$JS.API.>", func(m *nats.Msg) {
		if m.Subject == storeReadsBarrier {
			r.barrier <- struct{}{}
			return
		}
		if !strings.Contains(m.Subject, stream) {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		switch {
		case strings.Contains(m.Subject, ".CONSUMER.CREATE."):
			r.listings++
		case strings.Contains(m.Subject, ".DIRECT.GET."), strings.Contains(m.Subject, ".MSG.GET."):
			r.gets++
		}
	})
	require.NoError(t, err)
	require.NoError(t, nc.Flush())
	return r
}

func (r *storeReads) settle(t *testing.T) {
	t.Helper()
	require.NoError(t, r.pub.Publish(storeReadsBarrier, nil))
	require.NoError(t, r.pub.Flush())
	select {
	case <-r.barrier:
	case <-time.After(5 * time.Second):
		t.Fatal("the request counter did not see the barrier")
	}
}

// during reports the listings and gets that fn caused.
func (r *storeReads) during(t *testing.T, fn func()) (listings, gets int) {
	t.Helper()
	r.settle(t)
	r.mu.Lock()
	l0, g0 := r.listings, r.gets
	r.mu.Unlock()
	fn()
	r.settle(t)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listings - l0, r.gets - g0
}

// putRetained writes n finished tests, one minute apart, and returns their IDs
// newest first.
func putRetained(t *testing.T, store *KVNetworkTests, n int) []string {
	t.Helper()
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Duration(n) * time.Minute)
	ids := make([]string, n)
	for i := range n {
		started := base.Add(time.Duration(i) * time.Minute)
		done := started.Add(10 * time.Second)
		test := &NetworkTest{
			TestID: fmt.Sprintf("nt-%04d", i), Plane: "lan", Status: NetworkTestComplete,
			StartedAt: started, CompletedAt: &done,
		}
		require.NoError(t, store.Put(ctx, test))
		ids[n-1-i] = test.TestID
	}
	return ids
}

func testIDs(tests []NetworkTest) []string {
	ids := make([]string, len(tests))
	for i, test := range tests {
		ids[i] = test.TestID
	}
	return ids
}

// describe runs one history read and reports its result and store reads.
func describe(t *testing.T, d Deps, reads *storeReads) (tests []NetworkTest, listings, gets int) {
	t.Helper()
	listings, gets = reads.during(t, func() {
		out, err := d.DescribeNetworkTests(context.Background(), nil)
		require.NoError(t, err)
		tests = out.Tests
	})
	t.Logf("history read: %d tests, %d key listings, %d record gets", len(tests), listings, gets)
	return tests, listings, gets
}

// Index, claim, newest record and holder: the reads besides the listed tests.
const historyReadOverhead = 4

// seededBounded is a bounded store over retained tests written by a gateway
// without the index, seeded as a gateway start would.
func seededBounded(t *testing.T, js jetstream.JetStream, retained int) (*KVNetworkTests, []string) {
	t.Helper()
	ids := putRetained(t, NewKVNetworkTests(js), retained)
	store := NewKVNetworkTests(js).WithBoundedHistory()
	require.NoError(t, store.SeedIndex(context.Background()))
	return store, ids
}

func indexIDs(t *testing.T, store *KVNetworkTests) []string {
	t.Helper()
	idx, _, err := store.index.Get(context.Background(), networkTestIndexKey)
	require.NoError(t, err)
	ids := make([]string, len(idx.Tests))
	for i, e := range idx.Tests {
		ids[i] = e.TestID
	}
	return ids
}

func TestDescribeNetworkTestsHistoryReadIsBounded(t *testing.T) {
	t.Parallel()
	ns, nc, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	const retained = 3 * maxNetworkTestListed
	ids := putRetained(t, NewKVNetworkTests(js), retained)
	store := NewKVNetworkTests(js).WithBoundedHistory()
	d := Deps{NetworkTests: store}
	reads := countStoreReads(t, ns, nc)

	listings, gets := reads.during(t, func() {
		_, err := d.DescribeNetworkTests(ctx, nil)
		code, _ := awserrors.ResolveErrorCode(err)
		assert.Equal(t, awserrors.ErrorServiceUnavailable, code, "the history is unavailable until the seed lands")
	})
	assert.Zero(t, listings)
	assert.Zero(t, gets)

	require.NoError(t, store.SeedIndex(ctx))
	for _, read := range []string{"first", "warm"} {
		tests, listings, gets := describe(t, d, reads)
		assert.Equal(t, ids[:maxNetworkTestListed], testIDs(tests), "%s read: the newest tests, newest first", read)
		assert.Zero(t, listings, "%s read lists no keys", read)
		assert.LessOrEqual(t, gets, maxNetworkTestListed+historyReadOverhead, "%s read gets the listed tests, not the %d retained", read, retained)
	}

	kv, err := js.KeyValue(ctx, networkTestBucket)
	require.NoError(t, err)
	status, err := kv.Status(ctx)
	require.NoError(t, err)
	assert.Equal(t, networkTestTTL, status.TTL(), "records and the index keep the bucket expiry")
	got, err := store.Get(ctx, ids[len(ids)-1])
	require.NoError(t, err, "a test outside the index is still found by ID")
	assert.Equal(t, NetworkTestComplete, got.Status)
}

func TestDescribeNetworkTestsSeededEmptyHistory(t *testing.T) {
	t.Parallel()
	ns, nc, js := testutil.StartTestJetStream(t)
	store, _ := seededBounded(t, js, 0)
	tests, listings, _ := describe(t, Deps{NetworkTests: store}, countStoreReads(t, ns, nc))
	assert.Empty(t, tests)
	assert.NotNil(t, tests)
	assert.Zero(t, listings)
}

// failingPut refuses every record write.
type failingPut struct {
	*KVNetworkTests
}

func (failingPut) Put(context.Context, *NetworkTest) error {
	return errors.New("record write refused")
}

// failingIndex refuses every index write.
type failingIndex struct {
	*KVNetworkTests
}

func (failingIndex) Index(context.Context, *NetworkTest) error {
	return errors.New("index write refused")
}

// serveRequests counts serve requests to node b, so a test can show that no
// runner started.
func serveRequests(t *testing.T, nc *nats.Conn) *atomic.Int32 {
	t.Helper()
	var served atomic.Int32
	sub, err := nc.Subscribe(clusterv1.NetTestServeSubject("b"), func(*nats.Msg) { served.Add(1) })
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	return &served
}

var pairArgs = map[string]string{"Plane": "lan", "Source": "a", "Target": "b", "DurationSeconds": "5"}

func TestStartNetworkTestRecordFailureKeepsTheListedTests(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	store, ids := seededBounded(t, js, 3*maxNetworkTestListed)
	served := serveRequests(t, nc)

	d := Deps{NATS: nc, NetworkTests: failingPut{store}, NodeIDs: []string{"a", "b"}}
	for range 3 {
		_, err := d.StartNetworkTest(ctx, pairArgs)
		code, _ := awserrors.ResolveErrorCode(err)
		assert.Equal(t, awserrors.ErrorServerInternal, code)
	}

	require.NoError(t, nc.Flush())
	assert.Zero(t, served.Load(), "no runner started")
	assert.Equal(t, ids[:maxNetworkTestListed], indexIDs(t, store), "the index keeps the same tests")
	out, err := Deps{NetworkTests: store}.DescribeNetworkTests(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, ids[:maxNetworkTestListed], testIDs(out.Tests))
	holder, err := store.Holder(ctx)
	require.NoError(t, err)
	assert.Empty(t, holder, "the claim was released")
}

func TestStartNetworkTestRefusesATestItCannotIndex(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	store, ids := seededBounded(t, js, 3*maxNetworkTestListed)
	served := serveRequests(t, nc)

	d := Deps{NATS: nc, NetworkTests: failingIndex{store}, NodeIDs: []string{"a", "b"}}
	_, err := d.StartNetworkTest(ctx, pairArgs)
	code, _ := awserrors.ResolveErrorCode(err)
	assert.Equal(t, awserrors.ErrorServerInternal, code)

	require.NoError(t, nc.Flush())
	assert.Zero(t, served.Load(), "the runner never started")
	assert.Equal(t, ids[:maxNetworkTestListed], indexIDs(t, store), "the index is unchanged")
	holder, err := store.Holder(ctx)
	require.NoError(t, err)
	assert.Empty(t, holder, "the claim was released")

	// The released claim still names the refused test, and its record never
	// completes, so reads report it as interrupted, like a dead runner's.
	claim, _, err := store.claims.Get(ctx, networkTestClaimKey)
	require.NoError(t, err)
	out, err := Deps{NetworkTests: store}.DescribeNetworkTests(ctx, map[string]string{"TestId": claim.TestID})
	require.NoError(t, err)
	assert.Equal(t, NetworkTestFailed, out.Tests[0].Status)
	assert.Equal(t, "interrupted", out.Tests[0].Error)

	// The bounded history still lists the newest indexed tests only.
	for name, args := range map[string]map[string]string{"history": nil, "recent": {"TestId": NetworkTestRecent}} {
		out, err = Deps{NetworkTests: store}.DescribeNetworkTests(ctx, args)
		require.NoError(t, err)
		assert.Equal(t, ids[:maxNetworkTestListed], testIDs(out.Tests), "%s: the refused test displaces none", name)
	}
}

func TestDescribeNetworkTestsListsANewlyFinishedTestFirst(t *testing.T) {
	t.Parallel()
	ns, nc, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	store, ids := seededBounded(t, js, 3*maxNetworkTestListed)
	d := Deps{NATS: nc, NetworkTests: store, NodeIDs: []string{"a", "b"}}
	fakeNode(t, nc, "a", "10.10.8.4", 23e9, false, nil)
	fakeNode(t, nc, "b", "10.10.8.5", 22e9, false, nil)

	started, err := d.StartNetworkTest(ctx, pairArgs)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		h, err := store.Holder(ctx)
		return err == nil && h == ""
	}, 10*time.Second, 20*time.Millisecond)

	reads := countStoreReads(t, ns, nc)
	tests, listings, gets := describe(t, d, reads)
	want := append([]string{started.TestID}, ids[:maxNetworkTestListed-1]...)
	assert.Equal(t, want, testIDs(tests))
	assert.Equal(t, NetworkTestComplete, tests[0].Status)
	assert.Zero(t, listings)
	assert.LessOrEqual(t, gets, maxNetworkTestListed+historyReadOverhead)

	restarted := NewKVNetworkTests(js).WithBoundedHistory()
	require.NoError(t, restarted.SeedIndex(ctx), "the restarted gateway seeds again")
	again, listings, gets := describe(t, Deps{NetworkTests: restarted}, reads)
	assert.Equal(t, want, testIDs(again), "the index survives a gateway restart")
	assert.Zero(t, listings)
	assert.LessOrEqual(t, gets, maxNetworkTestListed+historyReadOverhead)
}

func TestDescribeNetworkTestsDefaultHistoryIsUnchanged(t *testing.T) {
	t.Parallel()
	ns, nc, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	store := NewKVNetworkTests(js)
	ids := putRetained(t, store, maxNetworkTestListed+5)
	require.NoError(t, store.Index(ctx, &NetworkTest{TestID: "nt-x", StartedAt: time.Now().UTC()}))
	_, _, err := store.index.Get(ctx, networkTestIndexKey)
	require.ErrorIs(t, err, kvstore.ErrNotFound, "without the bounded history no index is written")

	tests, listings, _ := describe(t, Deps{NetworkTests: store}, countStoreReads(t, ns, nc))
	assert.Equal(t, ids[:maxNetworkTestListed], testIDs(tests), "every writer's tests are listed, as before")
	assert.Equal(t, 1, listings, "the existing read lists the bucket")
}

func TestStartIndexSeedSeedsTheIndexInTheBackground(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	ids := putRetained(t, NewKVNetworkTests(js), maxNetworkTestListed+5)
	store := NewKVNetworkTests(js).WithBoundedHistory()
	d := Deps{NetworkTests: store}

	stop := store.StartIndexSeed(ctx)
	defer stop()
	require.Eventually(t, func() bool {
		out, err := d.DescribeNetworkTests(ctx, nil)
		return err == nil && slices.Equal(ids[:maxNetworkTestListed], testIDs(out.Tests))
	}, 5*time.Second, 20*time.Millisecond)
}

func TestDescribeNetworkTestsRecentSelector(t *testing.T) {
	t.Parallel()
	ns, nc, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	ids := putRetained(t, NewKVNetworkTests(js), 3*maxNetworkTestListed)
	reads := countStoreReads(t, ns, nc)
	recent := map[string]string{"TestId": NetworkTestRecent}

	for name, c := range map[string]struct {
		store *KVNetworkTests
		code  string
		gets  int
	}{
		"default":  {NewKVNetworkTests(js), awserrors.ErrorResourceNotFound, 1},
		"unseeded": {NewKVNetworkTests(js).WithBoundedHistory(), awserrors.ErrorServiceUnavailable, 0},
	} {
		listings, gets := reads.during(t, func() {
			_, err := Deps{NetworkTests: c.store}.DescribeNetworkTests(ctx, recent)
			code, _ := awserrors.ResolveErrorCode(err)
			assert.Equal(t, c.code, code, "%s: the selector is refused", name)
		})
		assert.Zero(t, listings, "%s: no listing", name)
		assert.Equal(t, c.gets, gets, "%s: without the history, one point lookup", name)
	}

	store := NewKVNetworkTests(js).WithBoundedHistory()
	require.NoError(t, store.SeedIndex(ctx))
	var out *DescribeNetworkTestsOutput
	listings, gets := reads.during(t, func() {
		var err error
		out, err = Deps{NetworkTests: store}.DescribeNetworkTests(ctx, recent)
		require.NoError(t, err)
	})
	assert.Equal(t, ids[:maxNetworkTestListed], testIDs(out.Tests), "the seeded selector reads the newest tests")
	assert.Zero(t, listings)
	assert.LessOrEqual(t, gets, maxNetworkTestListed+historyReadOverhead)
}

func TestDescribeNetworkTestsRecentSelectorKeepsTheActionChecks(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	store, _ := seededBounded(t, js, 3)
	d := Deps{NetworkTests: store}
	args := action("DescribeNetworkTests", "TestId", NetworkTestRecent)

	var asked []string
	deny := func(_, act string, _ []string, _ iampolicy.ConditionKeys) error {
		asked = append(asked, act)
		return errors.New(awserrors.ErrorAccessDenied)
	}
	_, err := serve(t, d, awsidentifiers.DefaultAccountID(), args, deny)
	requireCode(t, err, awserrors.ErrorAccessDenied)
	assert.Equal(t, []string{"DescribeNetworkTests"}, asked, "IAM is asked for the same action")

	_, err = serve(t, d, "000000000002", args, nil)
	requireCode(t, err, awserrors.ErrorAccessDenied)

	w, err := serve(t, d, awsidentifiers.DefaultAccountID(), args, nil)
	require.NoError(t, err)
	assert.Contains(t, w.Body.String(), `"testId":"nt-0002"`)
}

func TestNetworkTestIndexSeedOfManyTests(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	const n = 20000
	entries := make([]networkTestIndexEntry, 0, 2*n)
	for i := range n {
		e := networkTestIndexEntry{TestID: fmt.Sprintf("nt-%05d", i), StartedAt: base.Add(time.Duration(i) * time.Second)}
		entries = append(entries, e, e)
	}
	var idx networkTestIndex
	require.True(t, idx.add(entries...))
	require.Len(t, idx.Tests, maxNetworkTestListed)
	assert.Equal(t, fmt.Sprintf("nt-%05d", n-1), idx.Tests[0].TestID)
	assert.Equal(t, fmt.Sprintf("nt-%05d", n-maxNetworkTestListed), idx.Tests[maxNetworkTestListed-1].TestID)
}

func TestNetworkTestIndexKeepsTheNewestDistinctTests(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	entry := func(i int) networkTestIndexEntry {
		return networkTestIndexEntry{TestID: fmt.Sprintf("nt-%04d", i), StartedAt: base.Add(time.Duration(i) * time.Minute)}
	}
	var idx networkTestIndex
	for i := range maxNetworkTestListed + 5 {
		assert.True(t, idx.add(entry(i)))
	}
	require.Len(t, idx.Tests, maxNetworkTestListed)
	assert.Equal(t, entry(maxNetworkTestListed+4), idx.Tests[0])
	assert.Equal(t, entry(5), idx.Tests[maxNetworkTestListed-1])
	assert.False(t, idx.add(entry(maxNetworkTestListed+4)), "a repeat changes nothing")
	assert.False(t, idx.add(entry(0)), "an entry older than the limit changes nothing")
}
