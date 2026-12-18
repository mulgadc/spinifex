package run

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

// keyReadKV records the keys that reads reach.
type keyReadKV struct {
	jetstream.KeyValue

	mu   sync.Mutex
	keys []string
}

func (k *keyReadKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.mu.Lock()
	k.keys = append(k.keys, key)
	k.mu.Unlock()
	return k.KeyValue.Get(ctx, key)
}

func (k *keyReadKV) read(prefix string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := 0
	for _, key := range k.keys {
		if strings.HasPrefix(key, prefix) {
			n++
		}
	}
	return n
}

// pageWrites counts the result page objects that writes reach.
type pageWrites struct {
	*objectstore.MemoryObjectStore

	mu   sync.Mutex
	revs map[string]bool
}

func (p *pageWrites) PutObject(ctx context.Context, in *s3.PutObjectInput) (*s3.PutObjectOutput, error) {
	if key := aws.StringValue(in.Key); strings.Contains(key, "/results/") && strings.HasSuffix(key, "/0.json") {
		p.mu.Lock()
		p.revs[key] = true
		p.mu.Unlock()
	}
	return p.MemoryObjectStore.PutObject(ctx, in)
}

func (p *pageWrites) snapshots() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.revs)
}

func statusStore(t *testing.T) (*Store, *keyReadKV, *pageWrites) {
	t.Helper()
	st, reads, objs, _ := statusStoreGate(t)
	return st, reads, objs
}

// statusStoreGate is statusStore with a real admission gate on its bus.
func statusStoreGate(t *testing.T) (*Store, *keyReadKV, *pageWrites, *accounttermination.Gate) {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	reads := &keyReadKV{KeyValue: kv}
	objs := &pageWrites{MemoryObjectStore: objectstore.NewMemoryObjectStore(), revs: map[string]bool{}}
	gate := &accounttermination.Gate{NC: nc, JS: js, KV: kv, Bucket: connect.Bucket, Node: "gw-1", Instance: "inst-1",
		Role: migrationv1.RoleGateway}
	return &Store{KV: reads, Objects: objs, Bucket: "spinifex-platform"}, reads, objs, gate
}

func bigMigration(id string, applied int) *Migration {
	m := &Migration{MigrationID: id, AccountID: testAccount, Status: StatusRunning, Phase: PhaseApply, ApplyNode: "gw-1",
		StatusMessage: strings.Repeat("s", 4000)}
	for i := range applied {
		m.Applied = append(m.Applied, AppliedResource{Address: fmt.Sprintf("aws_instance.web_%06d", i), Kind: []string{"instance", "vpc", "subnet"}[i%3],
			Name: strings.Repeat("n", 64), Action: "create", State: "created"})
	}
	for i := range 40 {
		m.Volumes = append(m.Volumes, VolumeCopy{Name: fmt.Sprintf("vol-%d", i), Status: StatusSucceeded})
	}
	m.Differences = []string{"d1", "d2"}
	m.Log = []string{"line"}
	return m
}

// The status record of a large migration stays small, and a describe
// reads status records only.
func TestDescribeReadsOnlySmallStatusRecords(t *testing.T) {
	t.Parallel()
	st, reads, _ := statusStore(t)
	ctx := t.Context()
	for i := range 3 {
		require.NoError(t, st.CreateMigration(ctx, bigMigration(fmt.Sprintf("mig-%d", i), 5000)))
	}
	raw, err := st.KV.Get(ctx, migrationStatusKey(testAccount, "mig-0"))
	require.NoError(t, err)
	assert.Less(t, len(raw.Value()), 8<<10)
	var s MigrationStatus
	require.NoError(t, json.Unmarshal(raw.Value(), &s))
	assert.Equal(t, 5000, s.AppliedCount)
	assert.Equal(t, map[string]int{"instance": 1667, "vpc": 1667, "subnet": 1666}, s.AppliedKinds)
	assert.Equal(t, 40, s.VolumesSucceeded)

	reads.mu.Lock()
	reads.keys = nil
	reads.mu.Unlock()
	page, _, err := st.PageMigrations(ctx, testAccount, "", 100)
	require.NoError(t, err)
	assert.Len(t, page, 3)
	named, err := st.GetMigrations(ctx, testAccount, []string{"mig-0", "mig-2"})
	require.NoError(t, err)
	assert.Len(t, named, 2)
	assert.Zero(t, reads.read("mig."), "a describe reads no migration record")

	_, err = st.GetMigrations(ctx, testAccount, []string{"mig-none"})
	require.ErrorIs(t, err, ErrNotFound)
}

// A status of an older revision never replaces a newer one.
func TestStatusOfOlderRevisionDoesNotReplaceNewer(t *testing.T) {
	t.Parallel()
	st, _, _ := statusStore(t)
	ctx := t.Context()
	m := bigMigration("mig-1", 1)
	m.Status = StatusSucceeded
	_, err := st.syncStatus(ctx, m, 9)
	require.NoError(t, err)
	m.Status = StatusRunning
	_, err = st.syncStatus(ctx, m, 5)
	require.NoError(t, err)

	got, err := st.GetMigrationStatus(ctx, testAccount, "mig-1")
	require.NoError(t, err)
	assert.Equal(t, uint64(9), got.Revision)
	assert.Equal(t, StatusSucceeded, got.Status)
}

// The watcher scan rewrites a status that is missing or older than its record.
func TestWatcherScanRepairsStatus(t *testing.T) {
	t.Parallel()
	st, _, _, gate := statusStoreGate(t)
	ctx := t.Context()
	require.NoError(t, st.CreateMigration(ctx, bigMigration("mig-1", 1)))
	require.NoError(t, st.CreateMigration(ctx, bigMigration("mig-2", 1)))
	require.NoError(t, st.KV.Delete(ctx, migrationStatusKey(testAccount, "mig-1")))
	// A record write whose status write is lost leaves the status older.
	raw, err := json.Marshal(func() *Migration { m := bigMigration("mig-2", 1); m.Status = StatusFailed; return m }())
	require.NoError(t, err)
	_, err = st.KV.Put(ctx, migrationKey(testAccount, "mig-2"), raw)
	require.NoError(t, err)

	svc := &Service{Store: st, NodeID: "gw-other", Admissions: gate}
	svc.scanApplies(ctx, false)

	_, err = st.GetMigrationStatus(ctx, testAccount, "mig-1")
	require.NoError(t, err)
	got, err := st.GetMigrationStatus(ctx, testAccount, "mig-2")
	require.NoError(t, err)
	assert.Equal(t, StatusFailed, got.Status)
}

func readAllResults(t *testing.T, st *Store, id string) (*ResultsPage, int) {
	t.Helper()
	all, pages, token := &ResultsPage{}, 0, ""
	for {
		p, err := st.GetResultsPage(t.Context(), testAccount, id, token)
		require.NoError(t, err)
		pages++
		all.Volumes, all.Applied = append(all.Volumes, p.Volumes...), append(all.Applied, p.Applied...)
		all.Differences, all.Log = append(all.Differences, p.Differences...), append(all.Log, p.Log...)
		if token = p.Next; token == "" {
			return all, pages
		}
	}
}

// Each results request reads one bounded page object, and the pages of one
// read come from one snapshot.
func TestResultsPagesAreBoundedAndStable(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	objs := &readCounter{MemoryObjectStore: objectstore.NewMemoryObjectStore()}
	st := &Store{KV: kv, Objects: objs, Bucket: "spinifex-platform"}
	ctx := t.Context()
	m := bigMigration("mig-1", 5000)
	require.NoError(t, st.CreateMigration(ctx, m))
	require.NoError(t, st.PutResults(ctx, m, 1))

	objs.reset()
	all, pages := readAllResults(t, st, "mig-1")
	require.Greater(t, pages, 2)
	assert.Len(t, objs.keys, pages, "one page object for each request")
	for _, n := range objs.sizes {
		assert.LessOrEqual(t, n, maxMapPage)
	}
	assert.Equal(t, m.Applied, all.Applied)
	assert.Equal(t, m.Volumes, all.Volumes)
	assert.Equal(t, m.Differences, all.Differences)
	assert.Equal(t, m.Log, all.Log)

	first, err := st.GetResultsPage(ctx, testAccount, "mig-1", "")
	require.NoError(t, err)
	m.Applied = append([]AppliedResource{{Address: "aws_vpc.new", Kind: "vpc"}}, m.Applied...)
	require.NoError(t, st.PutResults(ctx, m, 2))
	second, err := st.GetResultsPage(ctx, testAccount, "mig-1", first.Next)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), second.Revision, "the rest of a read comes from its snapshot")
	require.NotEmpty(t, second.Applied)
	assert.Equal(t, fmt.Sprintf("aws_instance.web_%06d", len(first.Applied)), second.Applied[0].Address, "an apply between two pages moves no entry")
	newer, _ := readAllResults(t, st, "mig-1")
	assert.Equal(t, "aws_vpc.new", newer.Applied[0].Address, "the next read shows the new entry")

	require.NoError(t, st.PutResults(ctx, m, 3))
	_, err = st.GetResultsPage(ctx, testAccount, "mig-1", first.Next)
	require.ErrorIs(t, err, ErrRefused, "the snapshot of the token is deleted")
	_, err = st.GetResultsPage(ctx, testAccount, "mig-1", fmt.Sprintf("3.%d", pages+5))
	require.ErrorIs(t, err, ErrRefused, "a token past the last page")
	for n := range pages {
		_, err := st.Objects.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(st.Bucket), Key: aws.String(resultsPageKey(testAccount, "mig-1", 1, n))})
		assert.True(t, objectstore.IsNoSuchKeyError(err), "page %d of the old snapshot is deleted", n)
	}
}

type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Only the apply node writes snapshots, a burst of changes writes one
// snapshot per interval, and a final change writes at once.
func TestResultsSnapshotsAreThrottled(t *testing.T) {
	t.Parallel()
	st, _, objs, gate := statusStoreGate(t)
	ctx := t.Context()
	clk := &stepClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	svc := func(node string) *Service {
		s := &Service{Store: st, NodeID: node, Admissions: gate}
		s.results = &resultsWriter{store: st, now: clk.now, interval: time.Hour, ctx: ctx, jobs: map[string]*resultsJob{}, admit: s.admit}
		return s
	}
	apply, other := svc("gw-1"), svc("gw-2")
	m := bigMigration("mig-1", 10)
	require.NoError(t, st.CreateMigration(ctx, m))

	for rev := uint64(100); rev < 110; rev++ {
		other.followRecord(ctx, m, rev)
	}
	assert.Zero(t, objs.snapshots(), "a gateway that does not apply writes no snapshot")

	for rev := uint64(100); rev < 110; rev++ {
		apply.followRecord(ctx, m, rev)
	}
	require.Eventually(t, func() bool { return objs.snapshots() == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Never(t, func() bool { return objs.snapshots() > 1 }, 200*time.Millisecond, 10*time.Millisecond, "a burst writes one snapshot")

	m.Status = StatusSucceeded
	apply.followRecord(ctx, m, 200)
	require.Eventually(t, func() bool {
		s, err := st.GetMigrationStatus(ctx, testAccount, "mig-1")
		return err == nil && s.ResultsRevision == 200
	}, 5*time.Second, 10*time.Millisecond, "a final change writes at once")
	assert.Equal(t, 2, objs.snapshots())
}

// Missing records count against the page size of a job page, so they
// cannot make one page read on.
func TestJobPageCountsMissingRecords(t *testing.T) {
	t.Parallel()
	st, reads, _ := statusStore(t)
	ctx := t.Context()
	require.NoError(t, st.CreateMigration(ctx, bigMigration("mig-0", 1)))
	for i := 1; i <= 10; i++ {
		require.NoError(t, st.addToIndex(ctx, "mig", testAccount, fmt.Sprintf("mig-%d", i)))
	}

	reads.mu.Lock()
	reads.keys = nil
	reads.mu.Unlock()
	page, next, err := st.PageMigrations(ctx, testAccount, "", 1)
	require.NoError(t, err)
	assert.Empty(t, page)
	assert.NotEmpty(t, next, "IDs remain, so the empty page has a token")
	assert.Equal(t, 1, reads.read("msum."))

	var got []string
	for token := ""; ; {
		page, next, err := st.PageMigrations(ctx, testAccount, token, 1)
		require.NoError(t, err)
		for _, m := range page {
			got = append(got, m.MigrationID)
		}
		if token = next; token == "" {
			break
		}
	}
	assert.Equal(t, []string{"mig-0"}, got)
}
