package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	accountlifecyclev1 "github.com/mulgadc/spinifex/contracts/accountlifecycle/v1"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

const platformBucket = "spinifex-platform"

// pagedObjects lists in pages of two keys, so a listing spans pages. It can
// fail a later page, add a common prefix to a listing, and fail the delete
// of chosen keys before or after the object is gone.
type pagedObjects struct {
	objectstore.ObjectStore

	mu         sync.Mutex
	failLater  bool
	addPrefix  bool
	failDelete map[string]bool
	lostReply  map[string]bool
}

func (p *pagedObjects) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	p.mu.Lock()
	fail, add := p.failLater && in.ContinuationToken != nil, p.addPrefix
	p.mu.Unlock()
	if fail {
		return nil, errors.New("the store went away")
	}
	page := *in
	page.MaxKeys = aws.Int64(2)
	out, err := p.ObjectStore.ListObjectsV2(ctx, &page)
	if err == nil && add {
		out.CommonPrefixes = append(out.CommonPrefixes, &s3.CommonPrefix{Prefix: aws.String(aws.StringValue(in.Prefix) + "x/")})
	}
	return out, err
}

func (p *pagedObjects) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error) {
	p.mu.Lock()
	fail, lost := p.failDelete[aws.StringValue(in.Key)], p.lostReply[aws.StringValue(in.Key)]
	p.mu.Unlock()
	if fail {
		return nil, errors.New("disk full")
	}
	out, err := p.ObjectStore.DeleteObject(ctx, in)
	if lost {
		return nil, errors.New("the reply was lost")
	}
	return out, err
}

func (p *pagedObjects) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failLater, p.addPrefix, p.failDelete, p.lostReply = false, false, map[string]bool{}, map[string]bool{}
}

func (p *pagedObjects) change(fn func(p *pagedObjects)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(p)
}

// narrowObjects is an object client that cannot list.
type narrowObjects struct{ Objects }

// faultKV fails the purge of keys with a chosen prefix, and ends the watch
// of a chosen filter before its last key, like a lost subscription.
type faultKV struct {
	jetstream.KeyValue

	mu        sync.Mutex
	failPurge string
	cutWatch  string
}

func (f *faultKV) Purge(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	f.mu.Lock()
	fail := f.failPurge != "" && strings.HasPrefix(key, f.failPurge)
	f.mu.Unlock()
	if fail {
		return errors.New("bus unreachable")
	}
	return f.KeyValue.Purge(ctx, key, opts...)
}

func (f *faultKV) Watch(ctx context.Context, keys string, opts ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	f.mu.Lock()
	cut := f.cutWatch != "" && strings.HasPrefix(keys, f.cutWatch)
	f.mu.Unlock()
	if cut {
		ch := make(chan jetstream.KeyValueEntry)
		close(ch)
		return closedWatcher(ch), nil
	}
	return f.KeyValue.Watch(ctx, keys, opts...)
}

func (f *faultKV) set(failPurge, cutWatch string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failPurge, f.cutWatch = failPurge, cutWatch
}

type closedWatcher chan jetstream.KeyValueEntry

func (c closedWatcher) Updates() <-chan jetstream.KeyValueEntry { return c }
func (closedWatcher) Stop() error                               { return nil }

// owners are the work directory owners of several gateway nodes.
type owners []*Service

func (o owners) WorkDirPresent(ctx context.Context, accountID string) (bool, error) {
	present := false
	for _, s := range o {
		p, err := s.WorkDirPresent(ctx, accountID)
		if err != nil {
			return false, err
		}
		present = present || p
	}
	return present, nil
}

func (o owners) RetireWorkDir(ctx context.Context, accountID, operationID string, fence uint64) error {
	for _, s := range o {
		if err := s.RetireWorkDir(ctx, accountID, operationID, fence); err != nil {
			return err
		}
	}
	return nil
}

// retireFixture is two accounts with every kind of migration data, a shared
// CA, a shared plugin cache, an unrelated object and two owner nodes.
type retireFixture struct {
	h       *harness
	kv      *faultKV
	objects *pagedObjects
	nodes   owners
	retire  *AccountRetire
}

func newRetireFixture(t *testing.T) *retireFixture {
	t.Helper()
	h := newHarness(t)
	mem := h.store.Objects.(*objectstore.MemoryObjectStore)
	f := &retireFixture{h: h, kv: &faultKV{KeyValue: h.kv}, objects: &pagedObjects{ObjectStore: mem}}
	f.objects.reset()
	store := &Store{KV: f.kv, Objects: f.objects, Bucket: platformBucket}
	h.store = store
	drain := h.drainer()
	root := t.TempDir()
	for _, node := range []string{"gw-a", "gw-b"} {
		f.nodes = append(f.nodes, &Service{Store: store, NodeID: node, Seals: drain.Sealer, Config: Config{WorkDir: filepath.Join(root, node)}})
	}
	f.retire = &AccountRetire{Drain: drain, WorkDirs: f.nodes}

	ctx := t.Context()
	_, err := h.kv.Put(ctx, "ca", []byte(`{"shared":true}`))
	require.NoError(t, err)
	_, err = mem.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(platformBucket), Key: aws.String("images/ami-1.raw"), Body: strings.NewReader("x")})
	require.NoError(t, err)
	for _, acct := range []string{testAccount, otherAccount} {
		f.populate(acct)
	}
	for _, s := range f.nodes {
		require.NoError(t, os.MkdirAll(filepath.Join(s.Config.WorkDir, pluginDir, "registry"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(s.Config.WorkDir, pluginDir, "registry", "provider"), []byte("p"), 0o600))
	}
	require.NoError(t, h.seal("op-1", 3))
	return f
}

// populate writes the data that the migration API writes for one account.
func (f *retireFixture) populate(acct string) {
	t, ctx, h := f.h.t, f.h.t.Context(), f.h
	conns := &connect.KVStore{KV: h.kv}
	require.NoError(t, conns.Create(ctx, connect.Record{ConnectionID: "conn-1", AccountID: acct, Name: "c", Status: connect.StatusActive}))
	_, err := conns.ClaimToken(ctx, acct, "client-token", "conn-1")
	require.NoError(t, err)
	require.NoError(t, h.store.CreateAssessment(ctx, &Assessment{AssessmentID: "asmt-2", AccountID: acct, ConnectionID: "conn-1",
		Status: StatusSucceeded, Map: &discover.Map{}, Summary: &discover.Summary{}}))
	_, err = h.store.ClaimToken(ctx, acct, "client-token", "asmt-2")
	require.NoError(t, err)
	h.migration(acct, "mig-2", func(m *Migration) { m.CopyState, m.Status = CopyCopied, StatusSucceeded })
	require.NoError(t, h.store.PutProject(ctx, acct, "mig-2", map[string][]byte{"main.tf": []byte("x"), "modules/vpc.tf": []byte("y")}))
	m, err := h.store.GetMigration(ctx, acct, "mig-2")
	require.NoError(t, err)
	require.NoError(t, h.store.PutResults(ctx, m, 7))
	// A results page whose revision no record or status names any more.
	f.putObject(resultsPageKey(acct, "mig-2", 3, 0))
	for _, s := range f.nodes {
		dir := filepath.Join(s.Config.WorkDir, acct, "mig-2", ".terraform")
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "terraform.tfstate"), []byte("{}"), 0o600))
	}
}

func (f *retireFixture) putObject(key string) {
	f.h.t.Helper()
	_, err := f.objects.PutObject(f.h.t.Context(), &s3.PutObjectInput{Bucket: aws.String(platformBucket), Key: aws.String(key), Body: strings.NewReader("{}")})
	require.NoError(f.h.t, err)
}

func (f *retireFixture) put(key, value string) {
	f.h.t.Helper()
	_, err := f.h.kv.Put(f.h.t.Context(), key, []byte(value))
	require.NoError(f.h.t, err)
}

func (f *retireFixture) run() RetireReport {
	f.h.t.Helper()
	r, err := f.retire.Retire(f.h.t.Context(), testAccount, "op-1", 3)
	require.NoError(f.h.t, err)
	return r
}

// resolve deletes the account's cleanup obligation and keeps its seal.
func (f *retireFixture) resolve() {
	f.h.t.Helper()
	require.NoError(f.h.t, f.h.kv.Delete(f.h.t.Context(), accounttermination.ObligationKey(testAccount)))
}

// inventory is the full scan that the sweeper's retire reads; the route's
// inventory answers from the obligation while it exists.
func (f *retireFixture) inventory() AccountInventory {
	f.h.t.Helper()
	return f.retire.scan(f.h.t.Context(), testAccount)
}

// kvState is every key of the bucket and its revision.
func (f *retireFixture) kvState() map[string]uint64 {
	f.h.t.Helper()
	keys, err := accounttermination.ListKeys(f.h.t.Context(), f.h.kv, ">")
	require.NoError(f.h.t, err)
	out := map[string]uint64{}
	for _, k := range keys {
		e, err := f.h.kv.Get(f.h.t.Context(), k)
		require.NoError(f.h.t, err)
		out[k] = e.Revision()
	}
	return out
}

func (f *retireFixture) objectKeys(prefix string) []string {
	f.h.t.Helper()
	objs, _, err := objectstore.ListAll(f.h.t.Context(), f.objects.ObjectStore, &s3.ListObjectsV2Input{Bucket: aws.String(platformBucket), Prefix: aws.String(prefix)})
	require.NoError(f.h.t, err)
	var out []string
	for _, o := range objs {
		out = append(out, *o.Key)
	}
	return out
}

func (f *retireFixture) workDir(node int, acct string) string {
	return filepath.Join(f.nodes[node].Config.WorkDir, acct)
}

// untouched asserts that the account's data is all still in place.
func (f *retireFixture) untouched(kv map[string]uint64, objects []string) {
	t := f.h.t
	t.Helper()
	assert.Equal(t, kv, f.kvState())
	assert.Equal(t, objects, f.objectKeys(""))
	for n := range f.nodes {
		assert.True(t, exists(t, filepath.Join(f.workDir(n, testAccount), "mig-2", ".terraform", "terraform.tfstate")))
	}
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	require.NoError(t, err)
	return true
}

// mentions is the subset of state whose key names the account.
func mentions(state map[string]uint64, acct string) map[string]uint64 {
	out := map[string]uint64{}
	for k, v := range state {
		if slices.Contains(strings.Split(k, "."), acct) {
			out[k] = v
		}
	}
	return out
}

func without(state map[string]uint64, acct string) map[string]uint64 {
	out := map[string]uint64{}
	for k, v := range state {
		if !slices.Contains(strings.Split(k, "."), acct) {
			out[k] = v
		}
	}
	return out
}

func keysOf(m map[string]uint64) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func blocked(r RetireReport) map[string]string { return reasons(DrainReport{Blocked: r.Blocked}) }

func classes(inv AccountInventory) map[string]accountlifecyclev1.ClassReport {
	out := map[string]accountlifecyclev1.ClassReport{}
	for _, c := range inv.Classes {
		out[c.Class] = c
	}
	return out
}

// Each automatic deletion of a retirement is limited to the migration data
// of the sealed account. The other account, the shared CA and plugin cache,
// the account's seal and cleanup obligation and other objects stay as they were.
func TestS7_ARetireRemovesOnlyTheAccountsMigrationData(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	acct := testAccount
	before := f.kvState()
	for _, k := range []string{"conn." + acct + ".conn-1", "connidx." + acct, "asum." + acct + ".asmt-2", "admit." + acct + ".asmt-2",
		"assess." + acct + ".asmt-2", "mig." + acct + ".mig-2", "msum." + acct + ".mig-2", "jobidx.assess." + acct + ".0", "jobidx.mig." + acct + ".0"} {
		require.Contains(t, before, k)
	}
	require.Len(t, mentions(before, acct), 17, "connection 4, two assessments 8, migration 3, seal and obligation")
	ownPrefix := "migration/" + acct + "/"
	require.Contains(t, f.objectKeys(ownPrefix), resultsPageKey(acct, "mig-2", 3, 0))
	require.Greater(t, len(f.objectKeys(ownPrefix)), 4, "the listing has later pages")
	otherObjects := f.objectKeys("migration/" + otherAccount + "/")
	otherKV := without(before, acct)

	r := f.run()
	require.True(t, r.Clean, "%+v", r.Blocked)
	assert.Empty(t, f.objectKeys(ownPrefix))
	assert.Equal(t, otherObjects, f.objectKeys("migration/"+otherAccount+"/"))
	assert.Equal(t, []string{"images/ami-1.raw"}, f.objectKeys("images/"))

	after := f.kvState()
	assert.Equal(t, otherKV, without(after, acct), "keys of other accounts and the CA keep their revisions")
	assert.ElementsMatch(t, []string{accounttermination.SealKey(acct), accounttermination.ObligationKey(acct)}, keysOf(mentions(after, acct)))
	hist, err := f.h.kv.History(t.Context(), migrationKey(acct, "mig-2"))
	if !errors.Is(err, jetstream.ErrKeyNotFound) {
		require.NoError(t, err)
		for _, e := range hist {
			assert.NotEqual(t, jetstream.KeyValuePut, e.Operation(), "a purge keeps no earlier revision")
		}
	}

	for n := range f.nodes {
		assert.False(t, exists(t, f.workDir(n, acct)))
		assert.True(t, exists(t, filepath.Join(f.workDir(n, otherAccount), "mig-2", ".terraform", "terraform.tfstate")))
		assert.True(t, exists(t, filepath.Join(f.nodes[n].Config.WorkDir, pluginDir, "registry", "provider")))
	}

	r = f.run()
	assert.True(t, r.Clean)
	assert.Zero(t, r.Removed, "a fresh pass finds nothing")
}

// The inventory reads every declared class and writes nothing. After a
// clean retirement it still sees new residue of the account.
func TestTheInventoryReportsEachClassAndWritesNothing(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	kv, objects := f.kvState(), f.objectKeys("")

	inv := f.inventory()
	c := classes(inv)
	require.Len(t, c, 4)
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassConnection, Remaining: 4, Status: accountlifecyclev1.StatusPresent}, c[migrationv1.ClassConnection])
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassAssessment, Remaining: 8, Status: accountlifecyclev1.StatusPresent}, c[migrationv1.ClassAssessment])
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassMigration, Remaining: 3, Status: accountlifecyclev1.StatusPresent},
		c[migrationv1.ClassMigration], "a record that is not marked yet is present")
	assert.Equal(t, 8, c[migrationv1.ClassArtifact].Remaining, "two map pages, three project objects, two results pages and the work directory")
	assert.True(t, inv.WorkDirPresent)
	f.untouched(kv, objects)

	// An active account has no seal: the inventory lists nothing for it.
	other, err := f.retire.Inventory(t.Context(), otherAccount)
	require.NoError(t, err)
	for _, c := range other.Classes {
		assert.Equal(t, accountlifecyclev1.StatusIncomplete, c.Status, c.Class)
		assert.Equal(t, []string{accountlifecyclev1.ReasonDraining}, c.Reasons, c.Class)
	}
	// Its data is still there and has no session proof to give.
	for _, c := range f.retire.scan(t.Context(), otherAccount).Classes {
		assert.Equal(t, accountlifecyclev1.StatusPresent, c.Status, c.Class)
	}

	require.True(t, f.run().Clean)
	assert.True(t, f.inventory().Clean())

	f.put(accounttermination.AdmissionKey(testAccount, "node-c", "inst-c", "copy-01"), "{}")
	f.putObject(mapPageKey(testAccount, "asmt-2", 0))
	c = classes(f.inventory())
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassMigration, Remaining: 1, Status: accountlifecyclev1.StatusPresent,
		Reasons: []string{accountlifecyclev1.ReasonDraining}}, c[migrationv1.ClassMigration])
	assert.Equal(t, 1, c[migrationv1.ClassArtifact].Remaining)

	// An owner or a store that cannot answer leaves its class incomplete.
	f.retire.WorkDirs = nil
	assert.Equal(t, accountlifecyclev1.StatusIncomplete, classes(f.inventory())[migrationv1.ClassArtifact].Status)
	f.retire.WorkDirs = f.nodes
	f.retire.Drain.Store = &Store{KV: f.kv, Objects: narrowObjects{f.objects}, Bucket: platformBucket}
	assert.Equal(t, accountlifecyclev1.StatusIncomplete, classes(f.inventory())[migrationv1.ClassArtifact].Status, "a client that cannot list")
}

// Without the proven seal of the caller's operation and fence, or while the
// drain still has work, a retirement deletes nothing.
func TestARetireDeletesNothingWithoutTheSealOrTheDrain(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	keys := keysOf(f.kvState())
	objects := f.objectKeys("")

	_, err := f.retire.Retire(t.Context(), testAccount, "op-1", 2)
	require.ErrorIs(t, err, accounttermination.ErrOperationMismatch)
	f.h.iam("op-1", 4)
	_, err = f.retire.Retire(t.Context(), testAccount, "op-1", 3)
	require.ErrorIs(t, err, accounttermination.ErrOperationMismatch, "IAM moved to a later fence")
	f.h.iam("op-1", 3)

	// A retained volume whose export holder never confirmed the close.
	f.h.migration(testAccount, "mig-3", func(m *Migration) {
		m.CopyState, m.Status = CopyFailed, StatusFailed
		m.Volumes = []VolumeCopy{{SourceVolumeID: "vol-src1", TargetVolumeID: "vol-t1", ExportNode: "node-a", ExportOpen: true, PublishDone: true}}
	})
	keys = append(keys, migrationKey(testAccount, "mig-3"), migrationStatusKey(testAccount, "mig-3"))
	// A live writer of the account.
	g := f.h.process("node-c", "inst-c", migrationv1.RoleGateway)
	require.NoError(t, g.Beat(t.Context()))
	f.put(accounttermination.AdmissionKey(testAccount, "node-c", "inst-c", "op-x"), "{}")
	keys = append(keys, accounttermination.AdmissionKey(testAccount, "node-c", "inst-c", "op-x"), accounttermination.PresenceKey("node-c", "inst-c"))

	r := f.run()
	assert.False(t, r.Clean)
	assert.False(t, r.Drain.Done)
	assert.Contains(t, reasons(r.Drain), migrationKey(testAccount, "mig-3"))
	assert.ElementsMatch(t, keys, keysOf(f.kvState()))
	assert.Equal(t, objects, f.objectKeys(""))
	assert.Zero(t, r.Removed)
	for n := range f.nodes {
		assert.True(t, exists(t, f.workDir(n, testAccount)))
	}
}

// A record that this build cannot read whole stays byte for byte, and no
// artifact or record of its account is removed while it is there.
func TestARecordThisBuildCannotReadHoldsEverything(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	newer := `{"migrationId":"mig-4","accountId":"` + testAccount + `","copyState":"copied","volumes":[],"buckets":[],"applied":[],"planned":0,` +
		`"status":"succeeded","phase":"complete","progress":100,"statusMessage":"","createdAt":0,"assessmentId":"asmt-2","connectionId":"conn-1","laterField":{"x":1}}`
	f.put(migrationKey(testAccount, "mig-4"), newer)
	before, err := f.h.kv.Get(t.Context(), migrationKey(testAccount, "mig-4"))
	require.NoError(t, err)
	objects := f.objectKeys("")
	r := f.run()
	assert.False(t, r.Drain.Done)
	assert.Equal(t, BlockRecordShape, reasons(r.Drain)[migrationKey(testAccount, "mig-4")])
	e, err := f.h.kv.Get(t.Context(), migrationKey(testAccount, "mig-4"))
	require.NoError(t, err)
	assert.Equal(t, newer, string(e.Value()), "the mark does not rewrite a newer record")
	assert.Equal(t, before.Revision(), e.Revision())
	assert.Equal(t, objects, f.objectKeys(""))
	require.NoError(t, f.h.kv.Purge(t.Context(), migrationKey(testAccount, "mig-4")))

	// An assessment record that is not valid holds the objects and work
	// directories that it may still name.
	f.put(assessmentKey(testAccount, "asmt-8"), `{"assessmentId":"asmt-8","accountId":"`+otherAccount+`","status":"succeeded"}`)
	f.h.drain()
	kv := f.kvState()
	r = f.run()
	assert.False(t, r.Clean)
	assert.Equal(t, BlockRecordShape, blocked(r)[assessmentKey(testAccount, "asmt-8")])
	assert.Zero(t, r.Removed)
	f.untouched(kv, objects)
}

// A retirement interrupted at each stage keeps the cleanup obligation and
// the records, and a later pass resumes it to clean.
func TestARetireResumesAfterEachInterruptedStage(t *testing.T) {
	f := newRetireFixture(t)
	acct := testAccount
	obligation := accounttermination.ObligationKey(acct)
	archive := projectFileKey(acct, "mig-2", archiveName)

	f.objects.change(func(p *pagedObjects) { p.failDelete[archive] = true })
	logs := captureLog(t)
	r := f.run()
	assert.False(t, r.Clean)
	assert.Equal(t, map[string]string{archive: RetireDeleteFailed}, blocked(r))
	assert.Contains(t, logs.String(), "key="+archive)
	assert.Contains(t, logs.String(), `err="disk full"`, "the blocker's cause reaches the log")
	assert.Equal(t, []string{archive}, f.objectKeys("migration/"+acct+"/"))
	assert.True(t, exists(t, f.workDir(0, acct)), "the work directories wait for the objects")
	assert.Contains(t, f.kvState(), migrationKey(acct, "mig-2"))

	// A delete whose reply is lost after the object went: the read-back is
	// empty, but the pass is not clean.
	f.objects.reset()
	f.objects.change(func(p *pagedObjects) { p.lostReply[archive] = true })
	r = f.run()
	assert.False(t, r.Clean)
	assert.Equal(t, map[string]string{archive: RetireDeleteFailed}, blocked(r))
	assert.Empty(t, f.objectKeys("migration/"+acct+"/"))
	assert.True(t, exists(t, f.workDir(0, acct)))
	assert.Contains(t, f.kvState(), obligation)

	// A failing disk on one owner node.
	f.objects.reset()
	require.NoError(t, os.Chmod(f.workDir(1, acct), 0o500))
	t.Cleanup(func() { _ = os.Chmod(f.workDir(1, acct), 0o700) })
	r = f.run()
	assert.False(t, r.Clean)
	assert.False(t, exists(t, f.workDir(0, acct)))
	assert.True(t, exists(t, f.workDir(1, acct)))
	state := f.kvState()
	assert.Contains(t, state, migrationKey(acct, "mig-2"), "the records wait for the work directories")
	assert.Contains(t, state, statusKey(acct, "asmt-2"))

	// A purge that fails on the migration record keeps every record.
	require.NoError(t, os.Chmod(f.workDir(1, acct), 0o700))
	f.kv.set("mig.", "")
	r = f.run()
	assert.False(t, r.Clean)
	assert.False(t, exists(t, f.workDir(1, acct)))
	state = f.kvState()
	assert.Contains(t, state, migrationKey(acct, "mig-2"))
	assert.NotContains(t, state, statusKey(acct, "asmt-2"), "the summaries go before the records")
	assert.Contains(t, state, obligation)

	f.kv.set("", "")
	r = f.run()
	require.True(t, r.Clean, "%+v", r.Blocked)
	assert.ElementsMatch(t, []string{accounttermination.SealKey(acct), obligation}, keysOf(mentions(f.kvState(), acct)))
}

// An object that is left after the last record is gone still holds the
// retirement, and the obligation stays until a pass removes it.
func TestAnObjectLeftAfterTheRecordsHoldsTheRetirement(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	acct := testAccount
	for k := range mentions(f.kvState(), acct) {
		if !strings.HasPrefix(k, "seal.") && !strings.HasPrefix(k, "cleanup.") {
			require.NoError(t, f.h.kv.Purge(t.Context(), k))
		}
	}
	page := resultsPageKey(acct, "mig-2", 3, 0)
	f.objects.change(func(p *pagedObjects) { p.failDelete[page] = true })
	r := f.run()
	assert.False(t, r.Clean)
	assert.Equal(t, []string{page}, f.objectKeys("migration/"+acct+"/"))
	assert.Contains(t, f.kvState(), accounttermination.ObligationKey(acct))

	f.objects.reset()
	assert.True(t, f.run().Clean)
}

// A listing that fails on a later page, carries a common prefix or ends
// early deletes nothing of the account and holds the retirement.
func TestAnIncompleteListingHoldsTheRetirement(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	acct := testAccount
	f.h.drain()
	kv, objects := f.kvState(), f.objectKeys("")

	for name, fault := range map[string]func(){
		"a later page fails":  func() { f.objects.change(func(p *pagedObjects) { p.failLater = true }) },
		"a common prefix":     func() { f.objects.change(func(p *pagedObjects) { p.addPrefix = true }) },
		"a watch ends early":  func() { f.kv.set("", "asum."+acct) },
		"an index watch ends": func() { f.kv.set("", "jobidx.*."+acct) },
	} {
		fault()
		r := f.run()
		assert.False(t, r.Clean, name)
		assert.Equal(t, RetireIncomplete, blocked(r)[acct], name)
		assert.Zero(t, r.Removed, name)
		f.untouched(kv, objects)
		f.objects.reset()
		f.kv.set("", "")
	}
	assert.True(t, f.run().Clean)
}

// An object that no key builder makes and a key that is corrupt or of an
// unknown shape hold the whole retirement.
func TestUnknownAndCorruptDataHoldsTheRetirement(t *testing.T) {
	t.Parallel()
	acct := testAccount
	object := func(k string) func(f *retireFixture) string {
		return func(f *retireFixture) string { f.putObject(k); return k }
	}
	key := func(k, v string) func(f *retireFixture) string {
		return func(f *retireFixture) string { f.put(k, v); return k }
	}
	cases := map[string]func(f *retireFixture) string{
		"stray object":       object("migration/" + acct + "/stray.txt"),
		"results revision":   object("migration/" + acct + "/migrations/mig-2/results/x/0.json"),
		"leading zero page":  object("migration/" + acct + "/assessments/asmt-2/map/01.json"),
		"negative page":      object("migration/" + acct + "/assessments/asmt-2/map/-1.json"),
		"truncated summary":  key(statusKey(acct, "asmt-9"), "{"),
		"extra segment":      key(migrationStatusKey(acct, "mig-2")+".x", "{}"),
		"bad client token":   key("token."+acct+".zz", "conn-1"),
		"unknown index kind": key("jobidx.copy."+acct, `{"last":0}`),
		"negative chunk":     key("jobidx.mig."+acct+".-1", `{"ids":[]}`),
		"connection chunk":   key("connidx."+acct+".abc.-1", `{"ids":[]}`),
		"trailing data": func(f *retireFixture) string {
			k := statusKey(acct, "asmt-2")
			e, err := f.h.kv.Get(f.h.t.Context(), k)
			require.NoError(f.h.t, err)
			f.put(k, string(e.Value())+" {}")
			return k
		},
	}
	cases["foreign start"] = key(tokenKey(acct, "tok-x"), startJSON(t, otherAccount, nil))
	cases["unknown start field"] = key(tokenKey(acct, "tok-x"), strings.Replace(startJSON(t, acct, nil), "{", `{"extra":1,`, 1))
	cases["start of a foreign role"] = key(tokenKey(acct, "tok-x"), startJSON(t, acct, func(b *StartBinding) {
		b.Role.RoleARN = "arn:aws:iam::" + otherAccount + ":role/migration"
	}))
	cases["record of a foreign role"] = func(f *retireFixture) string {
		k := migrationKey(acct, "mig-2")
		e, err := f.h.kv.Get(f.h.t.Context(), k)
		require.NoError(f.h.t, err)
		var m Migration
		require.NoError(f.h.t, json.Unmarshal(e.Value(), &m))
		m.Role = &RoleBinding{RoleARN: "arn:aws:iam::" + otherAccount + ":role/migration", RoleID: testRoleID, SessionName: roleSessionName("mig-2")}
		raw, err := json.Marshal(m)
		require.NoError(f.h.t, err)
		f.put(k, string(raw))
		return k
	}
	permit := func(mutate func(p *RetryPermit)) func(f *retireFixture) string {
		return func(f *retireFixture) string {
			p := RetryPermit{AccountID: acct, MigrationID: "mig-2", Gen: 1, State: PermitIdle,
				Role: RoleBinding{RoleARN: "arn:aws:iam::" + acct + ":role/migration", RoleID: testRoleID, SessionName: roleSessionName("mig-2")}}
			mutate(&p)
			raw, err := json.Marshal(p)
			require.NoError(f.h.t, err)
			k := retryPermitKey(acct, "mig-2")
			f.put(k, string(raw))
			return k
		}
	}
	cases["permit of a foreign account"] = permit(func(p *RetryPermit) { p.AccountID = otherAccount })
	cases["permit of another job"] = permit(func(p *RetryPermit) { p.MigrationID = "mig-9" })
	cases["permit of a foreign role"] = permit(func(p *RetryPermit) { p.Role.RoleARN = "arn:aws:iam::" + otherAccount + ":role/migration" })
	cases["permit in an unknown state"] = permit(func(p *RetryPermit) { p.State = "running" })
	cases["permit of generation zero"] = permit(func(p *RetryPermit) { p.Gen = 0 })
	cases["ready permit with no failed epoch"] = permit(func(p *RetryPermit) { p.State = PermitReady })
	cases["idle permit with a failed epoch"] = permit(func(p *RetryPermit) { p.FailedEpoch = 2 })
	cases["permit with an unknown field"] = func(f *retireFixture) string {
		k := permit(func(*RetryPermit) {})(f)
		e, err := f.h.kv.Get(f.h.t.Context(), k)
		require.NoError(f.h.t, err)
		f.put(k, strings.Replace(string(e.Value()), "{", `{"extra":1,`, 1))
		return k
	}
	cases["oversized permit"] = func(f *retireFixture) string {
		k := permit(func(*RetryPermit) {})(f)
		e, err := f.h.kv.Get(f.h.t.Context(), k)
		require.NoError(f.h.t, err)
		f.put(k, string(e.Value())+strings.Repeat(" ", maxRetryPermitBytes))
		return k
	}
	record := func(mutate func(m *Migration)) func(f *retireFixture) string {
		return func(f *retireFixture) string {
			k := migrationKey(acct, "mig-2")
			e, err := f.h.kv.Get(f.h.t.Context(), k)
			require.NoError(f.h.t, err)
			var m Migration
			require.NoError(f.h.t, json.Unmarshal(e.Value(), &m))
			mutate(&m)
			raw, err := json.Marshal(m)
			require.NoError(f.h.t, err)
			f.put(k, string(raw))
			return k
		}
	}
	withRole := func(m *Migration) {
		m.Role = &RoleBinding{RoleARN: "arn:aws:iam::" + acct + ":role/migration", RoleID: testRoleID, SessionName: roleSessionName("mig-2")}
	}
	cases["record with an unknown apply state"] = record(func(m *Migration) { withRole(m); m.ApplyState, m.ApplyGen = "running", 1 })
	cases["apply state without a role"] = record(func(m *Migration) { m.ApplyState, m.ApplyGen = ApplyFailed, 1 })
	cases["apply state of generation zero"] = record(func(m *Migration) { withRole(m); m.ApplyState = ApplyFailed })
	pointers := func(mutate func(in *IntentPointer, cp *CheckpointPointer)) func(f *retireFixture) string {
		return record(func(m *Migration) {
			withRole(m)
			m.ApplyState, m.ApplyGen, m.ClaimEpoch = ApplyDone, 1, 1
			m.Intent, m.Checkpoint = testPointers(acct, "mig-2")
			mutate(m.Intent, m.Checkpoint)
		})
	}
	cases["intent pointer of another job"] = pointers(func(in *IntentPointer, _ *CheckpointPointer) {
		in.Key = intentKey(acct, "mig-9", in.Gen, in.Epoch, in.Digest)
	})
	cases["checkpoint pointer of another account"] = pointers(func(_ *IntentPointer, cp *CheckpointPointer) {
		cp.Key = checkpointKey(otherAccount, "mig-2", cp.Gen, cp.Epoch, cp.Digest)
	})
	cases["intent in an unknown state"] = pointers(func(in *IntentPointer, _ *CheckpointPointer) { in.State = "running" })
	cases["pointers without a role"] = record(func(m *Migration) { m.Intent, _ = testPointers(acct, "mig-2") })
	private := "migration/" + acct + "/migrations/mig-2/private/"
	cases["unknown private kind"] = object(private + "other/1/1/" + hexOf('a') + ".state")
	cases["private key too short"] = object(private + "checkpoint/1/" + hexOf('a') + ".state")
	cases["private key too long"] = object(private + "checkpoint/1/1/1/" + hexOf('a') + ".state")
	cases["private digest not hex"] = object(private + "intent/1/1/" + hexOf('g') + ".json")
	cases["private digest short"] = object(private + "intent/1/1/abc.json")
	cases["private generation zero"] = object(private + "checkpoint/0/1/" + hexOf('a') + ".state")
	cases["private epoch with a leading zero"] = object(private + "checkpoint/1/01/" + hexOf('a') + ".state")
	cases["private kind of another suffix"] = object(private + "checkpoint/1/1/" + hexOf('a') + ".json")
	for name, add := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRetireFixture(t)
			f.h.drain()
			k := add(f)
			kv, objects := f.kvState(), f.objectKeys("")
			r := f.run()
			assert.False(t, r.Clean)
			assert.Equal(t, BlockRecordShape, blocked(r)[k])
			assert.Zero(t, r.Removed)
			f.untouched(kv, objects)
		})
	}
}

// A record with an open intent, a settled intent and a checkpoint, its
// sealed objects, and a checkpoint that no pointer names all retire.
func TestTheApplyPointersAndPrivateObjectsRetire(t *testing.T) {
	for _, state := range []string{IntentOpen, IntentSettled} {
		t.Run(state, func(t *testing.T) {
			f := newRetireFixture(t)
			acct, aead := testAccount, testAEAD(t)
			role := RoleBinding{RoleARN: "arn:aws:iam::" + acct + ":role/migration", RoleID: testRoleID, SessionName: roleSessionName("mig-3")}
			state1, state2, intent := testState(1), testState(2), []byte(`{"intent":1}`)
			cur := checkpointKey(acct, "mig-3", 1, 1, digestOf(state1))
			orphan := checkpointKey(acct, "mig-3", 1, 2, digestOf(state2))
			ik := intentKey(acct, "mig-3", 1, 1, digestOf(intent))
			for k, body := range map[string][]byte{cur: state1, orphan: state2, ik: intent} {
				require.NoError(t, f.h.store.putPrivate(t.Context(), aead, k, body))
			}
			f.h.migration(acct, "mig-3", func(m *Migration) {
				m.AssessmentID, m.Role, m.CopyState = "asmt-2", &role, CopyCopied
				m.ApplyState, m.ApplyGen, m.ApplyNode, m.ApplyStarted, m.ClaimEpoch = ApplyDone, 1, ApplyNodeDaemon, true, 2
				in, cp := testPointers(acct, "mig-3")
				in.Digest, in.Key, in.State = digestOf(intent), ik, state
				cp.Digest, cp.Key = digestOf(state1), cur
				m.Intent, m.Checkpoint = in, cp
			})
			f.h.drain()

			inv := f.inventory()
			listed := map[string]bool{}
			for _, it := range inv.Items {
				assert.Empty(t, it.Reason, it.Key)
				listed[it.Key] = it.Object
			}
			for _, k := range []string{cur, orphan, ik} {
				assert.True(t, listed[k], "%s is an owned object", k)
			}
			r := f.run()
			require.True(t, r.Clean, "%+v", r.Blocked)
			assert.Empty(t, f.objectKeys("migration/"+acct+"/"))
		})
	}
}

// startJSON is the encoded start binding of mig-3 in acct.
func startJSON(t *testing.T, acct string, mutate func(*StartBinding)) string {
	t.Helper()
	b := StartBinding{AccountID: acct, AssessmentID: "asmt-2", MigrationID: "mig-3", Role: RoleBinding{
		RoleARN: "arn:aws:iam::" + acct + ":role/migration", RoleID: testRoleID, SessionName: roleSessionName("mig-3")}}
	if mutate != nil {
		mutate(&b)
	}
	raw, err := json.Marshal(b)
	require.NoError(t, err)
	return string(raw)
}

// The inventory, the preview and the retirement read a start binding and a
// record with a role the same as the bare token and the record without one,
// with and without the retry permit of the job.
func TestAStartBindingAndARoleRecordRetireWithTheOldShapes(t *testing.T) {
	type shape struct {
		permit bool
		apply  string
	}
	shapes := []shape{{}, {permit: true}}
	for _, st := range []string{ApplyClaimed, ApplyFailed, ApplyHeld, ApplyQueued, ApplyDone} {
		shapes = append(shapes, shape{permit: true, apply: st})
	}
	for _, sh := range shapes {
		withPermit := sh.permit
		t.Run(fmt.Sprintf("permit=%t,apply=%q", withPermit, sh.apply), func(t *testing.T) {
			f := newRetireFixture(t)
			acct := testAccount
			role := RoleBinding{RoleARN: "arn:aws:iam::" + acct + ":role/migration", RoleID: testRoleID, SessionName: roleSessionName("mig-3")}
			f.put(tokenKey(acct, "tok-role"), startJSON(t, acct, nil))
			f.h.migration(acct, "mig-3", func(m *Migration) {
				m.AssessmentID = "asmt-2"
				m.Role = &role
				if sh.apply != "" {
					m.CopyState, m.ApplyState, m.ApplyGen, m.ApplyNode, m.ApplyStarted = CopyCopied, sh.apply, 1, ApplyNodeDaemon, true
				}
			})
			if withPermit {
				raw, err := encodePermit(&RetryPermit{AccountID: acct, MigrationID: "mig-3", Role: role, Gen: 2, State: PermitReady, FailedEpoch: 3})
				require.NoError(t, err)
				f.put(retryPermitKey(acct, "mig-3"), string(raw))
			}
			before := f.kvState()
			require.Contains(t, before, tokenKey(acct, "client-token"), "the bare token of the fixture")
			require.Contains(t, before, tokenKey(acct, "tok-role"))
			f.h.drain()

			inv := f.inventory()
			for _, it := range inv.Items {
				assert.Empty(t, it.Reason, it.Key)
			}
			keys := map[string]InventoryItem{}
			for _, it := range inv.Items {
				keys[it.Key] = it
			}
			assert.Equal(t, migrationv1.ClassAssessment, keys[tokenKey(acct, "client-token")].Class)
			assert.Equal(t, migrationv1.ClassMigration, keys[tokenKey(acct, "tok-role")].Class)
			assert.True(t, keys[migrationKey(acct, "mig-3")].Record)
			permit, ok := keys[retryPermitKey(acct, "mig-3")]
			assert.Equal(t, withPermit, ok)
			if withPermit {
				assert.Equal(t, migrationv1.ClassMigration, permit.Class)
				assert.False(t, permit.Record)
			}

			// The preview answers from the obligation while it exists.
			obligation, err := f.h.kv.Get(t.Context(), accounttermination.ObligationKey(acct))
			require.NoError(t, err)
			f.resolve()
			preview, err := f.retire.Preview(t.Context(), acct)
			require.NoError(t, err)
			for _, c := range preview.Classes {
				assert.NotContains(t, c.Reasons, accountlifecyclev1.ReasonStoreError, c.Class)
			}
			f.put(accounttermination.ObligationKey(acct), string(obligation.Value()))

			r := f.run()
			require.True(t, r.Clean, "%+v", r.Blocked)
			assert.ElementsMatch(t, []string{accounttermination.SealKey(acct), accounttermination.ObligationKey(acct)}, keysOf(mentions(f.kvState(), acct)))
		})
	}
}

// The work directory removal of one node removes only the account's
// migration directories, needs the operation and fence, and refuses
// anything else whole.
func TestRetireWorkDirRemovesOnlyTheAccountsDirectory(t *testing.T) {
	f := newRetireFixture(t)
	s := f.nodes[0]
	root := s.Config.WorkDir
	own := filepath.Join(root, testAccount, "mig-2")
	retire := func(acct string) error { return s.RetireWorkDir(t.Context(), acct, "op-1", 3) }

	require.Error(t, retire(pluginDir))
	require.Error(t, retire("../"+otherAccount))
	require.Error(t, retire(""))

	require.ErrorIs(t, s.RetireWorkDir(t.Context(), testAccount, "op-1", 2), accounttermination.ErrOperationMismatch)
	assert.True(t, exists(t, own), "nothing is removed without the operation and fence")

	require.True(t, s.enterDir(own))
	require.Error(t, retire(testAccount), "a run of this process uses the directory")
	s.leaveDir(own)
	assert.True(t, exists(t, own))

	stray := filepath.Join(root, testAccount, "keep")
	require.NoError(t, os.Mkdir(stray, 0o700))
	require.Error(t, retire(testAccount))
	assert.True(t, exists(t, own), "nothing is removed beside an unknown entry")
	require.NoError(t, os.Remove(stray))

	// The account directory is replaced by a link to another account after it was read.
	moved := filepath.Join(root, "moved")
	workDirOpened = func() {
		require.NoError(t, os.Rename(filepath.Join(root, testAccount), moved))
		require.NoError(t, os.Symlink(filepath.Join(root, otherAccount), filepath.Join(root, testAccount)))
	}
	t.Cleanup(func() { workDirOpened = func() {} })
	require.Error(t, retire(testAccount))
	workDirOpened = func() {}
	assert.True(t, exists(t, filepath.Join(root, otherAccount, "mig-2", ".terraform", "terraform.tfstate")))
	require.NoError(t, os.Remove(filepath.Join(root, testAccount)))
	require.NoError(t, os.Rename(moved, filepath.Join(root, testAccount)))

	require.NoError(t, retire(testAccount))
	assert.False(t, exists(t, filepath.Join(root, testAccount)))
	assert.True(t, exists(t, filepath.Join(root, otherAccount, "mig-2")))
	assert.True(t, exists(t, filepath.Join(root, pluginDir, "registry")))
	require.NoError(t, retire(testAccount), "an absent directory reads back as retired")

	// A link in place of the account directory is not followed.
	require.NoError(t, os.Symlink(filepath.Join(root, otherAccount), filepath.Join(root, testAccount)))
	require.Error(t, retire(testAccount))
	assert.True(t, exists(t, filepath.Join(root, otherAccount, "mig-2")))
}

// Work that appears after the drain reports done holds the whole pass: an
// admission, a session holder of the seal, or a record without a delete
// request. Only the drain clears or marks them.
func TestResidueAfterTheDrainHoldsTheRetirement(t *testing.T) {
	cases := map[string]struct {
		add    func(f *retireFixture) string
		reason string
	}{
		"admission": {func(f *retireFixture) string {
			k := accounttermination.AdmissionKey(testAccount, "node-c", "inst-c", "copy-01")
			f.put(k, "{}")
			return k
		}, BlockDraining},
		"session holder": {func(f *retireFixture) string {
			require.NoError(f.h.t, f.h.process("node-c", "inst-c", migrationv1.RoleGateway).Beat(f.h.t.Context()))
			return accounttermination.PresenceKey("node-c", "inst-c")
		}, BlockDraining},
		"unmarked record": {func(f *retireFixture) string {
			f.h.migration(testAccount, "mig-5", func(m *Migration) { m.CopyState, m.Status = CopyCopied, StatusSucceeded })
			return migrationKey(testAccount, "mig-5")
		}, BlockNotMarked},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newRetireFixture(t)
			f.h.drain()
			var key string
			var kv map[string]uint64
			var objects []string
			drainDone = func() {
				key = c.add(f)
				kv, objects = f.kvState(), f.objectKeys("")
			}
			t.Cleanup(func() { drainDone = func() {} })
			r := f.run()
			drainDone = func() {}
			assert.True(t, r.Drain.Done)
			assert.False(t, r.Clean)
			assert.Equal(t, c.reason, blocked(r)[key])
			assert.Zero(t, r.Removed)
			f.untouched(kv, objects)
		})
	}
}

// With no resource key left, a sealed account is clean only when every
// present process has dropped its sessions at the current seal.
func TestASessionHolderKeepsASealedAccountFromClean(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	require.True(t, f.run().Clean)

	g := f.h.process("node-c", "inst-c", migrationv1.RoleGateway)
	require.NoError(t, g.Beat(t.Context()))
	c := classes(f.inventory())[migrationv1.ClassMigration]
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassMigration, Remaining: 1, Status: accountlifecyclev1.StatusPresent,
		Reasons: []string{accountlifecyclev1.ReasonDraining}}, c)

	f.h.clock.Advance(2 * time.Minute)
	c = classes(f.inventory())[migrationv1.ClassMigration]
	assert.Equal(t, accountlifecyclev1.StatusIncomplete, c.Status, "a stale process gives no proof")
	assert.Contains(t, c.Reasons, accountlifecyclev1.ReasonOwnerNotStopped)

	require.NoError(t, g.Beat(t.Context()))
	f.h.evicted(g)
	assert.True(t, f.inventory().Clean(), "the process dropped the sessions at the current seal")
}

// logBuffer keeps what the default logger writes during a test.
type logBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	b := &logBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(b, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return b
}

// blockedObjects holds every listing until the test releases it, and counts
// the listings that started.
type blockedObjects struct {
	objectstore.ObjectStore

	release chan struct{}
	lists   atomic.Int32
}

func (b *blockedObjects) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	b.lists.Add(1)
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return b.ObjectStore.ListObjectsV2(ctx, in)
}

// silentOwners fail the test if a preview asks a gateway for its directory.
type silentOwners struct{ t *testing.T }

func (o silentOwners) WorkDirPresent(context.Context, string) (bool, error) {
	o.t.Error("a preview asked the gateways for the work directory")
	return false, errors.New("not asked")
}

func (o silentOwners) RetireWorkDir(context.Context, string, string, uint64) error {
	o.t.Error("a preview retired a work directory")
	return errors.New("not asked")
}

// A preview of an account with only migration records counts them, writes
// nothing and starts no object listing or gateway request: the artifact
// class needs a full scan, so it is incomplete although the preview saw nothing.
func TestAPreviewCountsTheRecordsAndStartsNoFullScan(t *testing.T) {
	t.Parallel()
	const acct = "777788889999"
	f := newRetireFixture(t)
	f.h.migration(acct, "mig-3", nil)
	kv, objects := f.kvState(), f.objectKeys("")
	store := &blockedObjects{ObjectStore: f.objects, release: make(chan struct{})}
	t.Cleanup(func() { close(store.release) })
	f.retire.Drain.Store = &Store{KV: f.kv, Objects: store, Bucket: platformBucket}
	f.retire.WorkDirs = silentOwners{t}

	inv, err := f.retire.Preview(t.Context(), acct)
	require.NoError(t, err)
	c := classes(inv)
	require.Len(t, c, 4)
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassConnection, Status: accountlifecyclev1.StatusClean}, c[migrationv1.ClassConnection])
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassAssessment, Status: accountlifecyclev1.StatusClean}, c[migrationv1.ClassAssessment])
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassMigration, Remaining: 3, Status: accountlifecyclev1.StatusPresent},
		c[migrationv1.ClassMigration], "the record, its status and its index")
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassArtifact, Status: accountlifecyclev1.StatusIncomplete,
		Reasons: []string{accountlifecyclev1.ReasonScanRequired}}, c[migrationv1.ClassArtifact])
	assert.Zero(t, store.lists.Load(), "no object listing started")
	f.untouched(kv, objects)

	// The retry permit of the job counts with the job.
	raw, err := encodePermit(&RetryPermit{AccountID: acct, MigrationID: "mig-3", Gen: 1, State: PermitIdle,
		Role: RoleBinding{RoleARN: "arn:aws:iam::" + acct + ":role/migration", RoleID: testRoleID, SessionName: roleSessionName("mig-3")}})
	require.NoError(t, err)
	f.put(retryPermitKey(acct, "mig-3"), string(raw))
	inv, err = f.retire.Preview(t.Context(), acct)
	require.NoError(t, err)
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassMigration, Remaining: 4, Status: accountlifecyclev1.StatusPresent},
		classes(inv)[migrationv1.ClassMigration])

	// An admission that may still write shows as draining.
	f.put(accounttermination.AdmissionKey(acct, "node-c", "inst-c", "copy-01"), "{}")
	inv, err = f.retire.Preview(t.Context(), acct)
	require.NoError(t, err)
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassMigration, Remaining: 5, Status: accountlifecyclev1.StatusPresent,
		Reasons: []string{accountlifecyclev1.ReasonDraining}}, classes(inv)[migrationv1.ClassMigration])
}

// Only a job token's value names its job, so a preview that finds one leaves
// both job classes incomplete and counts the keys whose class the key shows.
// A sealed account's migration class is incomplete: the preview takes no census.
func TestAPreviewOfJobTokensOrASealIsIncomplete(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	f.resolve()
	full := classes(f.inventory())
	tokens, err := accounttermination.ListKeys(t.Context(), f.h.kv, "jobtoken."+testAccount+".>")
	require.NoError(t, err)
	require.NotEmpty(t, tokens)

	inv, err := f.retire.Preview(t.Context(), testAccount)
	require.NoError(t, err)
	c := classes(inv)
	assert.Equal(t, full[migrationv1.ClassConnection], c[migrationv1.ClassConnection])
	for _, class := range []string{migrationv1.ClassAssessment, migrationv1.ClassMigration} {
		assert.Equal(t, accountlifecyclev1.StatusIncomplete, c[class].Status, class)
		assert.Equal(t, []string{accountlifecyclev1.ReasonScanRequired}, c[class].Reasons, class)
	}
	assert.Equal(t, full[migrationv1.ClassAssessment].Remaining+full[migrationv1.ClassMigration].Remaining,
		c[migrationv1.ClassAssessment].Remaining+c[migrationv1.ClassMigration].Remaining+len(tokens),
		"every key but the tokens is counted once")

	const acct = "777788889999"
	f.h.migration(acct, "mig-3", nil)
	_, err = f.h.kv.Put(t.Context(), accounttermination.SealKey(acct), []byte("{}"))
	require.NoError(t, err)
	census := &blockingCensusKV{KeyValue: f.h.kv, entered: make(chan struct{})}
	f.retire.Drain.Census.KV = census
	bounded, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	inv, err = f.retire.Preview(bounded, acct)
	require.NoError(t, err)
	assert.Equal(t, accountlifecyclev1.ClassReport{Class: migrationv1.ClassMigration, Remaining: 3, Status: accountlifecyclev1.StatusIncomplete,
		Reasons: []string{accountlifecyclev1.ReasonScanRequired}}, classes(inv)[migrationv1.ClassMigration])
	assert.False(t, census.wasEntered(), "the preview reads no presence")

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = f.retire.Drain.Census.Take(ctx, acct)
	require.Error(t, err, "a census on this fixture blocks")
	assert.True(t, census.wasEntered())
}

// blockingCensusKV holds every presence listing until its caller gives up.
type blockingCensusKV struct {
	jetstream.KeyValue

	entered chan struct{}
	once    sync.Once
}

func (k *blockingCensusKV) Watch(ctx context.Context, filter string, opts ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	if filter == accounttermination.PresenceFilter() {
		k.once.Do(func() { close(k.entered) })
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return k.KeyValue.Watch(ctx, filter, opts...)
}

func (k *blockingCensusKV) wasEntered() bool {
	select {
	case <-k.entered:
		return true
	default:
		return false
	}
}

// Past its key bound a preview reports the class it could not count whole as
// incomplete with the count it saw, and reads no further entry.
func TestAPreviewPastItsBoundIsIncomplete(t *testing.T) {
	t.Parallel()
	const acct = "777788889999"
	f := newRetireFixture(t)
	f.h.migration(acct, "mig-3", nil)
	f.retire.PreviewKeys = 2
	inv, err := f.retire.Preview(t.Context(), acct)
	require.NoError(t, err)
	c := classes(inv)[migrationv1.ClassMigration]
	assert.Equal(t, accountlifecyclev1.StatusIncomplete, c.Status)
	assert.Equal(t, []string{accountlifecyclev1.ReasonScanRequired}, c.Reasons)
	assert.Equal(t, 2, c.Remaining)
	assert.Equal(t, accountlifecyclev1.StatusIncomplete, classes(inv)[migrationv1.ClassConnection].Status,
		"a class the bound left unread is not known to be clean")
}

// A key listing that the store ends early is a store error, not a bound.
func TestAPreviewWhoseListingEndsEarlyIsAStoreError(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	f.resolve()
	f.kv.set("", "mig.")
	inv, err := f.retire.Preview(t.Context(), testAccount)
	require.NoError(t, err)
	c := classes(inv)[migrationv1.ClassMigration]
	assert.Equal(t, accountlifecyclev1.StatusIncomplete, c.Status)
	assert.Contains(t, c.Reasons, accountlifecyclev1.ReasonStoreError)
}

// The final read still lists the whole artifact prefix.
func TestTheFullInventoryStillListsTheObjects(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	store := &blockedObjects{ObjectStore: f.objects, release: make(chan struct{})}
	close(store.release)
	f.retire.Drain.Store = &Store{KV: f.kv, Objects: store, Bucket: platformBucket}
	assert.Equal(t, 8, classes(f.inventory())[migrationv1.ClassArtifact].Remaining)
	assert.Positive(t, store.lists.Load())
}

// A job that an earlier gateway started with no role retires with the
// account, and the data of the other account stays.
func TestAJobWithNoRoleRetiresWithTheAccount(t *testing.T) {
	f := newRetireFixture(t)
	acct := testAccount
	legacyJob(t, f.h, acct, "mig-4")
	require.Contains(t, f.kvState(), migrationKey(acct, "mig-4"))
	otherKV := without(f.kvState(), acct)
	f.h.drain()

	r := f.run()
	require.True(t, r.Clean, "%+v", r.Blocked)
	after := f.kvState()
	assert.ElementsMatch(t, []string{accounttermination.SealKey(acct), accounttermination.ObligationKey(acct)}, keysOf(mentions(after, acct)))
	assert.Equal(t, otherKV, without(after, acct))
	assert.Empty(t, f.objectKeys("migration/"+acct+"/"))
}
