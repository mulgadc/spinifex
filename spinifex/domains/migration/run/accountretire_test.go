package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

const platformBucket = "spinifex-platform"

// pagedObjects lists in pages of two keys, so a listing spans pages. It can
// fail a later page or the delete of chosen keys, like a failing store.
type pagedObjects struct {
	objectstore.ObjectStore
	mu         sync.Mutex
	failLater  bool
	failDelete map[string]bool
}

func (p *pagedObjects) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	p.mu.Lock()
	fail := p.failLater && in.ContinuationToken != nil
	p.mu.Unlock()
	if fail {
		return nil, errors.New("the store went away")
	}
	page := *in
	page.MaxKeys = aws.Int64(2)
	return p.ObjectStore.ListObjectsV2(ctx, &page)
}

func (p *pagedObjects) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error) {
	p.mu.Lock()
	fail := p.failDelete[aws.StringValue(in.Key)]
	p.mu.Unlock()
	if fail {
		return nil, errors.New("disk full")
	}
	return p.ObjectStore.DeleteObject(ctx, in)
}

func (p *pagedObjects) set(failLater bool, failDelete ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failLater, p.failDelete = failLater, map[string]bool{}
	for _, k := range failDelete {
		p.failDelete[k] = true
	}
}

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

// retireFixture is two accounts with every kind of migration data, a shared
// CA, a shared plugin cache, an unrelated object and two owner nodes.
type retireFixture struct {
	h       *harness
	kv      *faultKV
	objects *pagedObjects
	nodes   []*Service
	root    string
	retire  *AccountRetire
}

func newRetireFixture(t *testing.T) *retireFixture {
	t.Helper()
	h := newHarness(t)
	mem := h.store.Objects.(*objectstore.MemoryObjectStore)
	f := &retireFixture{h: h, kv: &faultKV{KeyValue: h.kv}, objects: &pagedObjects{ObjectStore: mem}, root: t.TempDir()}
	f.objects.set(false)
	store := &Store{KV: f.kv, Objects: f.objects, Bucket: platformBucket}
	h.store = store
	drain := h.drainer()
	drain.Store = store
	for _, node := range []string{"gw-a", "gw-b"} {
		f.nodes = append(f.nodes, &Service{Store: store, NodeID: node, Config: Config{WorkDir: filepath.Join(f.root, node)}})
	}
	f.retire = &AccountRetire{Drain: drain, Objects: f.objects, WorkDirs: func(ctx context.Context, accountID string) error {
		var errs []error
		for _, s := range f.nodes {
			errs = append(errs, s.RetireWorkDir(ctx, accountID))
		}
		return errors.Join(errs...)
	}}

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
	_, err = f.objects.ObjectStore.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(platformBucket),
		Key: aws.String(resultsPageKey(acct, "mig-2", 3, 0)), Body: strings.NewReader("{}")})
	require.NoError(t, err)
	for _, s := range f.nodes {
		dir := filepath.Join(s.Config.WorkDir, acct, "mig-2", ".terraform")
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "terraform.tfstate"), []byte("{}"), 0o600))
	}
}

func (f *retireFixture) run() RetireReport {
	f.h.t.Helper()
	r, err := f.retire.Retire(f.h.t.Context(), testAccount, "op-1", 3)
	require.NoError(f.h.t, err)
	return r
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

// Each automatic deletion of a retirement is limited to the migration data
// of the sealed account. The other account, the shared CA and plugin cache,
// the account's seal and cleanup obligation and other objects stay as they were.
func TestS7_ARetireRemovesOnlyTheAccountsMigrationData(t *testing.T) {
	f := newRetireFixture(t)
	acct := testAccount
	before := f.kvState()
	for _, k := range []string{"conn." + acct + ".conn-1", "connidx." + acct, "asum." + acct + ".asmt-2", "admit." + acct + ".asmt-2",
		"assess." + acct + ".asmt-2", "mig." + acct + ".mig-2", "msum." + acct + ".mig-2", "jobidx.assess." + acct + ".0", "jobidx.mig." + acct + ".0"} {
		require.Contains(t, before, k)
	}
	require.Len(t, mentions(before, acct), 17, "connection 4, two assessments 7, migration 4, seal and obligation")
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

func keysOf(m map[string]uint64) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Without the proven seal of the caller's operation and fence, or while the
// drain still has work, a retirement deletes nothing.
func TestARetireDeletesNothingWithoutTheSealOrTheDrain(t *testing.T) {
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
	_, err = f.h.kv.Put(t.Context(), accounttermination.AdmissionKey(testAccount, "node-c", "inst-c", "op-x"), []byte("{}"))
	require.NoError(t, err)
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

// A retirement interrupted at each stage keeps the cleanup obligation and
// the records, and a later pass resumes it to clean.
func TestARetireResumesAfterEachInterruptedStage(t *testing.T) {
	f := newRetireFixture(t)
	acct := testAccount
	obligation := accounttermination.ObligationKey(acct)
	archive := projectFileKey(acct, "mig-2", archiveName)

	f.objects.set(false, archive)
	r := f.run()
	assert.False(t, r.Clean)
	assert.False(t, r.ObjectsClean)
	assert.Equal(t, map[string]string{archive: RetireDeleteFailed}, reasons(DrainReport{Blocked: r.Blocked}))
	assert.Equal(t, []string{archive}, f.objectKeys("migration/"+acct+"/"))
	assert.True(t, exists(t, f.workDir(0, acct)), "the work directories wait for the objects")
	assert.Contains(t, f.kvState(), migrationKey(acct, "mig-2"))

	// A failing disk on one owner node.
	f.objects.set(false)
	require.NoError(t, os.Chmod(f.workDir(1, acct), 0o500))
	t.Cleanup(func() { _ = os.Chmod(f.workDir(1, acct), 0o700) })
	r = f.run()
	assert.True(t, r.ObjectsClean)
	assert.False(t, r.WorkDirsClean)
	assert.False(t, r.Clean)
	assert.Empty(t, f.objectKeys("migration/"+acct+"/"))
	assert.True(t, exists(t, f.workDir(1, acct)))
	state := f.kvState()
	assert.Contains(t, state, migrationKey(acct, "mig-2"), "the records wait for the work directories")
	assert.Contains(t, state, statusKey(acct, "asmt-2"))

	// A purge that fails on the migration record keeps every record.
	require.NoError(t, os.Chmod(f.workDir(1, acct), 0o700))
	f.kv.set("mig.", "")
	r = f.run()
	assert.True(t, r.WorkDirsClean)
	assert.False(t, r.RecordsClean)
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
	f := newRetireFixture(t)
	acct := testAccount
	for k := range mentions(f.kvState(), acct) {
		if !strings.HasPrefix(k, "seal.") && !strings.HasPrefix(k, "cleanup.") {
			require.NoError(t, f.h.kv.Purge(t.Context(), k))
		}
	}
	page := resultsPageKey(acct, "mig-2", 3, 0)
	f.objects.set(false, page)
	r := f.run()
	assert.False(t, r.Clean)
	assert.Equal(t, []string{page}, f.objectKeys("migration/"+acct+"/"))
	assert.Contains(t, f.kvState(), accounttermination.ObligationKey(acct))

	f.objects.set(false)
	assert.True(t, f.run().Clean)
}

// A listing that fails on a later page or ends early deletes nothing of its
// class and holds the retirement.
func TestAnIncompleteListingHoldsTheRetirement(t *testing.T) {
	f := newRetireFixture(t)
	acct := testAccount
	objects := f.objectKeys("")

	f.objects.set(true)
	r := f.run()
	assert.False(t, r.Clean)
	assert.Equal(t, RetireListIncomplete, reasons(DrainReport{Blocked: r.Blocked})["migration/"+acct+"/"])
	assert.Equal(t, objects, f.objectKeys(""))

	f.objects.set(false)
	keys := keysOf(f.kvState())
	f.kv.set("", "asum."+acct)
	r = f.run()
	assert.True(t, r.ObjectsClean)
	assert.False(t, r.RecordsClean)
	assert.Equal(t, RetireListIncomplete, reasons(DrainReport{Blocked: r.Blocked})["asum."+acct+".>"])
	assert.ElementsMatch(t, keys, keysOf(f.kvState()), "no key is purged from an incomplete list")

	f.kv.set("", "")
	assert.True(t, f.run().Clean)
}

// An object that no key builder makes and a record that is corrupt or of an
// unknown shape stay, with the records of the account, and hold the
// retirement. Validated data around them goes.
func TestUnknownAndCorruptDataHoldsTheRetirement(t *testing.T) {
	f := newRetireFixture(t)
	acct := testAccount
	stray := []string{"migration/" + acct + "/stray.txt", "migration/" + acct + "/migrations/mig-2/results/x/0.json",
		"migration/" + acct + "/assessments/asmt-2/map/01.json"}
	for _, k := range stray {
		_, err := f.objects.ObjectStore.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(platformBucket), Key: aws.String(k), Body: strings.NewReader("?")})
		require.NoError(t, err)
	}
	r := f.run()
	assert.False(t, r.ObjectsClean)
	assert.ElementsMatch(t, stray, f.objectKeys("migration/"+acct+"/"))
	for _, k := range stray {
		assert.Equal(t, RetireUnsupported, reasons(DrainReport{Blocked: r.Blocked})[k])
	}
	assert.True(t, exists(t, f.workDir(0, acct)))
	for _, k := range stray {
		_, err := f.objects.ObjectStore.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String(platformBucket), Key: aws.String(k)})
		require.NoError(t, err)
	}

	corrupt := map[string]string{
		statusKey(acct, "asmt-9"):                "{",
		migrationStatusKey(acct, "mig-2") + ".x": "{}",
		"token." + acct + ".zz":                  "conn-1",
		assessmentKey(acct, "asmt-8"):            `{"assessmentId":"asmt-8","accountId":"` + otherAccount + `","status":"succeeded"}`,
	}
	for k, v := range corrupt {
		_, err := f.h.kv.Put(t.Context(), k, []byte(v))
		require.NoError(t, err)
	}
	r = f.run()
	assert.True(t, r.WorkDirsClean)
	assert.False(t, r.RecordsClean)
	got := reasons(DrainReport{Blocked: r.Blocked})
	for k := range corrupt {
		assert.Equal(t, RetireUnsupported, got[k], k)
	}
	state := f.kvState()
	for k := range corrupt {
		assert.Contains(t, state, k)
	}
	for _, k := range []string{migrationKey(acct, "mig-2"), assessmentKey(acct, "asmt-2"), "conn." + acct + ".conn-1"} {
		assert.Contains(t, state, k, "the records stay while anything of the account is held")
	}
	assert.NotContains(t, state, statusKey(acct, "asmt-2"))
}

// The work directory removal of one node removes only the account's
// migration directories and refuses anything else whole.
func TestRetireWorkDirRemovesOnlyTheAccountsDirectory(t *testing.T) {
	root := t.TempDir()
	s := &Service{Config: Config{WorkDir: root}}
	mk := func(parts ...string) string {
		p := filepath.Join(append([]string{root}, parts...)...)
		require.NoError(t, os.MkdirAll(p, 0o700))
		return p
	}
	own := mk(testAccount, "mig-2")
	mk(otherAccount, "mig-2")
	mk(pluginDir, "registry")

	require.Error(t, s.RetireWorkDir(t.Context(), pluginDir))
	require.Error(t, s.RetireWorkDir(t.Context(), "../"+otherAccount))
	require.Error(t, s.RetireWorkDir(t.Context(), ""))

	require.True(t, s.enterDir(own))
	require.Error(t, s.RetireWorkDir(t.Context(), testAccount), "a run of this process uses the directory")
	s.leaveDir(own)
	assert.True(t, exists(t, own))

	stray := mk(testAccount, "keep")
	require.Error(t, s.RetireWorkDir(t.Context(), testAccount))
	assert.True(t, exists(t, own), "nothing is removed beside an unknown entry")
	require.NoError(t, os.Remove(stray))

	require.NoError(t, s.RetireWorkDir(t.Context(), testAccount))
	assert.False(t, exists(t, filepath.Join(root, testAccount)))
	assert.True(t, exists(t, filepath.Join(root, otherAccount, "mig-2")))
	assert.True(t, exists(t, filepath.Join(root, pluginDir, "registry")))
	require.NoError(t, s.RetireWorkDir(t.Context(), testAccount), "an absent directory reads back as retired")

	// A link in place of the account directory is not followed.
	require.NoError(t, os.Symlink(filepath.Join(root, otherAccount), filepath.Join(root, testAccount)))
	require.Error(t, s.RetireWorkDir(t.Context(), testAccount))
	assert.True(t, exists(t, filepath.Join(root, otherAccount, "mig-2")))
}
