package ebsdump

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

const (
	testBucket  = "predastore"
	testAccount = "000000000002"
	chunkA1     = "chunks/chunk.00000000000000000007.00000000000000000001.bin"
	baseA1      = "map/base.00000000000000000009.00000000000000000001"
	headA1      = "map/head.00000000000000000009.00000000000000000002"
	oneGiB      = 1 << 30
)

// configBody is a config.json of a 1 GiB volume.
func configBody(id string) string {
	return fmt.Sprintf(`{"VolumeName":%q,"VolumeSize":%d}`, id, oneGiB)
}

// noSuchKey is the error the store gives for an absent object.
func noSuchKey(key string) error { return &objectstore.NoSuchKeyError{Key: key} }

// countingStore is a memory store that counts body reads per key and can
// fail or run a hook on an operation.
type countingStore struct {
	*objectstore.MemoryObjectStore

	mu       sync.Mutex
	gets     map[string]int
	failGet  func(key string) error
	failList error
	onGet    func(key string)
	onList   func(prefix string)
}

func newStore() *countingStore {
	return &countingStore{MemoryObjectStore: objectstore.NewMemoryObjectStore(), gets: map[string]int{}}
}

func (s *countingStore) GetObject(ctx context.Context, in *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	key := aws.StringValue(in.Key)
	s.mu.Lock()
	s.gets[key]++
	s.mu.Unlock()
	if s.failGet != nil {
		if err := s.failGet(key); err != nil {
			return nil, err
		}
	}
	if s.onGet != nil && !strings.HasPrefix(key, "spinifex/") {
		s.onGet(key)
	}
	return s.MemoryObjectStore.GetObject(ctx, in)
}

func (s *countingStore) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	if s.failList != nil && !strings.HasPrefix(aws.StringValue(in.Prefix), "spinifex/") {
		return nil, s.failList
	}
	if s.onList != nil {
		s.onList(aws.StringValue(in.Prefix))
	}
	return s.MemoryObjectStore.ListObjectsV2(ctx, in)
}

func (s *countingStore) put(t *testing.T, key, body string) {
	t.Helper()
	require.NoError(t, s.putRaw(key, body))
}

func (s *countingStore) putRaw(key, body string) error {
	_, err := s.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(testBucket), Key: aws.String(key), Body: strings.NewReader(body)})
	return err
}

func (s *countingStore) putVolume(t *testing.T, v ebsmetadata.Volume) {
	t.Helper()
	if v.TenantID == "" {
		v.TenantID = testAccount
	}
	if v.State == "" {
		v.State = ebsmetadata.VolumeStateAvailable
	}
	key, err := ebsmetadata.VolumeKey(v.TenantID, v.VolumeID)
	require.NoError(t, err)
	data, err := ebsmetadata.MarshalVolume(v)
	require.NoError(t, err)
	s.put(t, key, string(data))
}

func (s *countingStore) bodyReads() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for k, n := range s.gets {
		if !strings.HasPrefix(k, "spinifex/") {
			out[k] = n
		}
	}
	return out
}

func (s *countingStore) resetReads() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets = map[string]int{}
}

// fakeChain reads a test map: a head lists its map object keys, one a
// line, and each map object lists its chunk keys.
type fakeChain struct {
	store   *countingStore
	volSnap map[string]string
	snapSrc map[string][]string

	mu    sync.Mutex
	heads int
}

func (c *fakeChain) NewestHead(ctx context.Context, id string) (string, []byte, error) {
	c.mu.Lock()
	c.heads++
	c.mu.Unlock()
	objs, _, err := objectstore.ListAll(ctx, c.store.MemoryObjectStore, &s3.ListObjectsV2Input{Bucket: aws.String(testBucket), Prefix: aws.String(id + "/map/head.")})
	if err != nil {
		return "", nil, err
	}
	if len(objs) == 0 {
		return "", nil, ErrNoMapHead
	}
	key := aws.StringValue(objs[len(objs)-1].Key)
	resp, err := c.store.MemoryObjectStore.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(testBucket), Key: aws.String(key)})
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return key, data, err
}

func (c *fakeChain) headReads() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.heads
}

func (c *fakeChain) MapObjects(_, _ string, head []byte) ([]string, error) {
	return strings.Fields(string(head)), nil
}

func (c *fakeChain) MapChunks(_, _ string, _ []byte, objects [][]byte) ([]string, error) {
	var out []string
	for _, o := range objects {
		out = append(out, strings.Fields(string(o))...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func (c *fakeChain) VolumeSnapshot(_ context.Context, id string) (string, error) {
	return c.volSnap[id], nil
}

func (c *fakeChain) SnapshotSources(_ context.Context, id string) ([]string, error) {
	src, ok := c.snapSrc[id]
	if !ok {
		return nil, errors.New("no such snapshot")
	}
	return src, nil
}

type fakeMarkers struct {
	mu     sync.Mutex
	leased map[string]bool
	dirty  map[string]bool
}

func newMarkers() *fakeMarkers {
	return &fakeMarkers{leased: map[string]bool{}, dirty: map[string]bool{}}
}

func (m *fakeMarkers) Leased(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.leased[id], nil
}

func (m *fakeMarkers) Dirty(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dirty[id], nil
}

func (m *fakeMarkers) set(leased, dirty string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if leased != "" {
		m.leased[leased] = true
	}
	if dirty != "" {
		m.dirty[dirty] = true
	}
}

type fakeAccounts map[string]string

func (a fakeAccounts) GetAccount(id string) (*iamdomain.Account, error) {
	name, ok := a[id]
	if !ok {
		return nil, errors.New("no such account")
	}
	return &iamdomain.Account{AccountID: id, AccountName: name, Status: "ACTIVE"}, nil
}

var _ ChainReader = (*fakeChain)(nil)
var _ OpenMarkers = (*fakeMarkers)(nil)
var _ AccountReader = fakeAccounts(nil)

type fixture struct {
	store   *countingStore
	chain   *fakeChain
	markers *fakeMarkers
	dir     string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	store := newStore()
	return &fixture{
		store:   store,
		chain:   &fakeChain{store: store, volSnap: map[string]string{}, snapSrc: map[string][]string{}},
		markers: newMarkers(),
		dir:     filepath.Join(t.TempDir(), "backup"),
	}
}

func (f *fixture) cluster() Cluster {
	return Cluster{Objects: f.store, Bucket: testBucket, Chain: f.chain, Markers: f.markers, Accounts: fakeAccounts{testAccount: "tenant-a"}}
}

func viperblockConfig(providers ...string) *config.ClusterConfig {
	cfg := &config.ClusterConfig{Nodes: map[string]config.Config{}}
	for i, p := range providers {
		cfg.Nodes["node"+string(rune('1'+i))] = config.Config{EBS: config.EBSConfig{Provider: p}}
	}
	return cfg
}

func (f *fixture) dump(t *testing.T, mut func(*DumpOptions)) (*DumpResult, error) {
	t.Helper()
	opts := DumpOptions{
		Dir:         f.dir,
		Config:      viperblockConfig("", config.EBSProviderViperblockd),
		ToolVersion: "test",
		Now:         func() time.Time { return time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC) },
	}
	if mut != nil {
		mut(&opts)
	}
	return Dump(context.Background(), f.cluster(), opts)
}

// seedVolume writes an available 1 GiB volume with a config, a map head,
// the base it names and the chunk the base names.
func (f *fixture) seedVolume(t *testing.T, id string) {
	t.Helper()
	f.seedVolumeRecord(t, ebsmetadata.Volume{VolumeID: id})
}

func (f *fixture) seedVolumeRecord(t *testing.T, v ebsmetadata.Volume) {
	t.Helper()
	id := v.VolumeID
	if v.VolumeType == "" {
		v.VolumeType = "gp3"
	}
	if v.CapacityGiB == 0 {
		v.CapacityGiB = 1
	}
	f.store.putVolume(t, v)
	f.store.put(t, id+"/config.json", configBody(id))
	f.seedMap(t, id)
}

// seedMap writes a map head of id, the base it names and the chunk the base
// names.
func (f *fixture) seedMap(t *testing.T, id string) {
	t.Helper()
	f.store.put(t, id+"/"+headA1, id+"/"+baseA1)
	f.store.put(t, id+"/"+baseA1, id+"/"+chunkA1)
	f.store.put(t, id+"/"+chunkA1, "chunk of "+id)
}

// commitHead writes a newer head of id whose base names chunks.
func (f *fixture) commitHead(t *testing.T, id string, n int, chunks ...string) {
	t.Helper()
	base := fmt.Sprintf("%s/map/base.00000000000000000011.%020d", id, n)
	f.store.put(t, base, strings.Join(chunks, "\n"))
	f.store.put(t, fmt.Sprintf("%s/map/head.00000000000000000011.%020d", id, n), base)
}

// requireLoadable checks that dir has a manifest and that every blob it
// names has the size and sum that it names.
func requireLoadable(t *testing.T, dir string) *Backup {
	t.Helper()
	b, err := ReadBackup(dir)
	require.NoError(t, err)
	for _, o := range b.Manifest.Objects {
		require.NoError(t, b.VerifyBlob(o))
	}
	return b
}

func objectKeys(b *Backup) map[string]Role {
	out := map[string]Role{}
	for _, o := range b.Manifest.Objects {
		out[o.Key] = o.Role
	}
	return out
}

// Verifies: Q-65.
func TestDump_RefusesAnotherProviderBeforeAnyReadOrWrite(t *testing.T) {
	for _, other := range []string{config.EBSProviderOCIBSD, config.EBSProviderQEMUNBD} {
		t.Run(other, func(t *testing.T) {
			f := newFixture(t)
			f.seedVolume(t, "vol-a")
			f.store.failGet = func(string) error { t.Error("the dump read an object"); return nil }

			_, err := f.dump(t, func(o *DumpOptions) { o.Config = viperblockConfig(config.EBSProviderViperblockd, other) })

			require.Error(t, err)
			assert.Contains(t, err.Error(), "node2 ("+other+")")
			_, statErr := os.Stat(f.dir)
			assert.ErrorIs(t, statErr, os.ErrNotExist, "the dump created the backup directory")
		})
	}
}

// Verifies: Q-65.
func TestDump_RefusesAVolumeThatIsNotFinishedOrHasNoHead(t *testing.T) {
	f := newFixture(t)
	f.seedVolume(t, "vol-ok")
	f.seedVolumeRecord(t, ebsmetadata.Volume{VolumeID: "vol-creating", State: "creating"})
	f.store.putVolume(t, ebsmetadata.Volume{VolumeID: "vol-v1"})
	f.store.put(t, "vol-v1/checkpoints/blocks.00000000.bin", "format-1 map")

	_, err := f.dump(t, nil)

	var refused *RefusedError
	require.ErrorAs(t, err, &refused)
	got := map[string][]string{}
	for _, v := range refused.Volumes {
		got[v.VolumeID] = v.Reasons
	}
	assert.Equal(t, map[string][]string{
		"vol-creating": {"state is creating"},
		"vol-v1":       {"it has no map head, so it is not a format-2 volume"},
	}, got)
	assert.Empty(t, f.store.bodyReads(), "the dump copied an object before it refused")
	assert.NoFileExists(t, filepath.Join(f.dir, ManifestName))
	assert.NoDirExists(t, filepath.Join(f.dir, BlobsDir))
}

// Verifies: Q-41, Q-65.
func TestDump_CopiesAnAttachedVolumeAtItsNewestHead(t *testing.T) {
	f := newFixture(t)
	f.seedVolumeRecord(t, ebsmetadata.Volume{
		VolumeID: "vol-a", State: "in-use", AttachedInstance: "i-1", DeviceName: "/dev/sdf",
		AttachedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), DeleteOnTermination: true, Tags: map[string]string{"k": "v"},
	})
	f.markers.set("vol-a", "vol-a")
	// Objects that the newest head does not name.
	f.store.put(t, "vol-a/map/delta.00000000000000000009.00000000000000000003", "superseded delta")
	f.store.put(t, "vol-a/chunks/chunk.00000000000000000007.00000000000000000002.bin", "superseded chunk")
	f.store.put(t, "vol-a/checkpoints/blocks.00000000.bin", "fence stub")
	f.store.put(t, "vol-a/snapshots.marker", "marker")

	_, err := f.dump(t, nil)
	require.NoError(t, err)

	b := requireLoadable(t, f.dir)
	recKey, _ := ebsmetadata.VolumeKey(testAccount, "vol-a")
	assert.Equal(t, map[string]Role{
		"vol-a/config.json": RoleSelected,
		"vol-a/" + headA1:   RoleSelected,
		"vol-a/" + baseA1:   RoleSelected,
		"vol-a/" + chunkA1:  RoleSelected,
		recKey:              RoleRecord,
	}, objectKeys(b))
	for _, o := range b.Manifest.Objects {
		if o.Key != recKey {
			continue
		}
		rec, err := readVolumeBlob(f.dir, o)
		require.NoError(t, err)
		assert.Equal(t, ebsmetadata.VolumeStateAvailable, rec.State)
		assert.Empty(t, rec.AttachedInstance)
		assert.Empty(t, rec.DeviceName)
		assert.True(t, rec.AttachedAt.IsZero())
		assert.False(t, rec.DeleteOnTermination)
		assert.Equal(t, map[string]string{"k": "v"}, rec.Tags, "other fields stay")
	}
}

// Verifies: Q-41.
func TestDump_ReadsTheHeadAgainWhenAChunkGoes(t *testing.T) {
	f := newFixture(t)
	f.seedVolume(t, "vol-a")
	newChunk := "vol-a/chunks/chunk.00000000000000000011.00000000000000000001.bin"
	f.store.onGet = func(key string) {
		if key == "vol-a/"+chunkA1 {
			f.store.onGet = nil
			f.store.put(t, newChunk, "new chunk")
			f.commitHead(t, "vol-a", 1, newChunk)
			_, _ = f.store.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(testBucket), Key: aws.String(key)})
		}
	}

	_, err := f.dump(t, nil)
	require.NoError(t, err)

	b := requireLoadable(t, f.dir)
	keys := objectKeys(b)
	assert.Contains(t, keys, newChunk)
	assert.Contains(t, keys, "vol-a/map/head.00000000000000000011.00000000000000000001")
	assert.NotContains(t, keys, "vol-a/"+chunkA1)
	assert.NotContains(t, keys, "vol-a/"+headA1)
	assert.Equal(t, 3, f.chain.headReads(), "the check, the first head read and one more")
	requireOnlyNamedBlobs(t, f.dir, b)
}

// Verifies: Q-41.
func TestDump_ReadsTheHeadAgainWhenTheBaseGoesBeforeTheFirstCopy(t *testing.T) {
	f := newFixture(t)
	f.seedVolume(t, "vol-a")
	// A compaction replaces the base and deletes the old one after the head read.
	compacted := false
	f.store.failGet = func(key string) error {
		if key != "vol-a/"+baseA1 {
			return nil
		}
		if !compacted {
			compacted = true
			f.commitHead(t, "vol-a", 1, "vol-a/"+chunkA1)
		}
		return noSuchKey(key)
	}

	_, err := f.dump(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, f.chain.headReads())
	keys := objectKeys(requireLoadable(t, f.dir))
	assert.Contains(t, keys, "vol-a/map/head.00000000000000000011.00000000000000000001")
	assert.Contains(t, keys, "vol-a/map/base.00000000000000000011.00000000000000000001")
	assert.Contains(t, keys, "vol-a/"+chunkA1)
	assert.NotContains(t, keys, "vol-a/"+baseA1)
	assert.NotContains(t, keys, "vol-a/"+headA1)
}

// Verifies: Q-65.
func TestDump_ReadsTheHeadAgainWhenTheSizeDoesNotMatchTheRecord(t *testing.T) {
	f := newFixture(t)
	f.seedVolume(t, "vol-a")
	f.store.put(t, "vol-a/config.json", `{"VolumeSize":2147483648}`)
	reads := 0
	f.store.onGet = func(key string) {
		if key == "vol-a/config.json" {
			if reads++; reads == 2 {
				f.store.put(t, key, configBody("vol-a"))
			}
		}
	}

	_, err := f.dump(t, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, reads)
}

// Verifies: Q-41.
func TestDump_FailureLeavesThePreviousBackupWhole(t *testing.T) {
	errStore := errors.New("store unavailable")
	cases := []struct {
		name    string
		inject  func(t *testing.T, f *fixture)
		wantErr error
		// heads is the head reads of the second dump: the check, then each try.
		heads int
	}{
		{name: "listing fails", inject: func(t *testing.T, f *fixture) { f.store.failList = errStore }, wantErr: errStore},
		{name: "a read fails", inject: func(t *testing.T, f *fixture) {
			f.store.failGet = func(key string) error {
				if strings.HasSuffix(key, ".bin") {
					return errStore
				}
				return nil
			}
		}, wantErr: errStore},
		{name: "a chunk stays deleted", inject: func(t *testing.T, f *fixture) {
			f.store.failGet = func(key string) error {
				if strings.HasSuffix(key, ".bin") {
					return noSuchKey(key)
				}
				return nil
			}
		}, wantErr: ErrChanged, heads: 1 + maxHeadReads},
		{name: "the size never matches the record", inject: func(t *testing.T, f *fixture) {
			f.store.put(t, "vol-a/config.json", `{"VolumeSize":2147483648}`)
		}, wantErr: ErrChanged, heads: 1 + maxHeadReads},
		{name: "the volume is being deleted", inject: func(t *testing.T, f *fixture) {
			f.store.onList = func(prefix string) {
				if prefix == "vol-a/" {
					f.store.putVolume(t, ebsmetadata.Volume{VolumeID: "vol-a", VolumeType: "gp3", CapacityGiB: 1, State: "deleting"})
				}
			}
		}, wantErr: ErrChanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.seedVolume(t, "vol-a")
			_, err := f.dump(t, nil)
			require.NoError(t, err)
			before, err := os.ReadFile(filepath.Join(f.dir, ManifestName))
			require.NoError(t, err)

			newChunk := "vol-a/chunks/chunk.00000000000000000011.00000000000000000001.bin"
			f.store.put(t, newChunk, "new chunk")
			f.commitHead(t, "vol-a", 1, newChunk)
			tc.inject(t, f)
			first := f.chain.headReads()
			_, err = f.dump(t, nil)

			require.Error(t, err)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			}
			if tc.heads > 0 {
				assert.Equal(t, tc.heads, f.chain.headReads()-first, "the dump stops after %d head reads", maxHeadReads)
			}
			after, err := os.ReadFile(filepath.Join(f.dir, ManifestName))
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after))
			requireLoadable(t, f.dir)
		})
	}
}

// Verifies: Q-66.
func TestDump_CopiesTheDependencyChain(t *testing.T) {
	f := newFixture(t)
	// vol-b is a clone of snap-a (taken from vol-a). vol-c is a clone of
	// snap-b, which was taken from vol-b and inherits a layer of vol-a.
	for _, id := range []string{"vol-a", "vol-b", "vol-c", "vol-other"} {
		f.seedVolume(t, id)
	}
	// Chunks that only a snapshot names: kept for a snapshot source.
	snapOnly := "chunks/chunk.00000000000000000008.00000000000000000001.bin"
	f.store.put(t, "vol-b/"+snapOnly, "chunk that snap-b reads")
	f.store.put(t, "vol-c/"+snapOnly, "chunk that nothing reads")
	for _, id := range []string{"snap-a", "snap-b"} {
		f.store.put(t, id+"/config.json", "config of "+id)
		f.store.put(t, id+"/checkpoints/blocks.00000000.bin", "map of "+id)
	}
	f.chain.volSnap["vol-b"] = "snap-a"
	f.chain.volSnap["vol-c"] = "snap-b"
	f.chain.snapSrc["snap-a"] = []string{"vol-a"}
	f.chain.snapSrc["snap-b"] = []string{"vol-b", "vol-a"}
	require.NoError(t, ebsmetadata.NewStore(f.store, testBucket).PutSnapshot(context.Background(), ebsmetadata.Snapshot{SnapshotID: "snap-b", VolumeID: "vol-b", OwnerID: testAccount}))
	require.NoError(t, ebsmetadata.NewStore(f.store, testBucket).PutAMI(context.Background(), ebsmetadata.AMI{ImageID: "ami-1", SnapshotID: "snap-b"}))

	res, err := f.dump(t, func(o *DumpOptions) {
		o.Filters = []s3dump.FilterRule{
			{Action: s3dump.FilterExclude, Pattern: "*"},
			{Action: s3dump.FilterInclude, Pattern: testAccount + "/vol-c"},
			{Action: s3dump.FilterInclude, Pattern: testAccount + "/vol-b"},
		}
	})
	require.NoError(t, err)

	b := requireLoadable(t, f.dir)
	volKey := func(id string) string { k, _ := ebsmetadata.VolumeKey(testAccount, id); return k }
	snapKey, _ := ebsmetadata.SnapshotKey(testAccount, "snap-b")
	want := map[string]Role{volKey("vol-b"): RoleRecord, volKey("vol-c"): RoleRecord, snapKey: RoleRecord, "vol-b/" + snapOnly: RoleSelected}
	for id, role := range map[string]Role{"vol-a": RoleDependency, "vol-b": RoleSelected, "vol-c": RoleSelected} {
		want[id+"/config.json"] = role
		want[id+"/"+headA1] = role
		want[id+"/"+baseA1] = role
		want[id+"/"+chunkA1] = role
	}
	for _, id := range []string{"snap-a", "snap-b"} {
		want[id+"/config.json"] = RoleDependency
		want[id+"/checkpoints/blocks.00000000.bin"] = RoleDependency
	}
	assert.Equal(t, want, objectKeys(b))
	assert.Equal(t, []Volume{
		{AccountID: testAccount, VolumeID: "vol-b", DependsOn: []string{"snap-a", "vol-a"}, Snapshots: []string{"snap-b"}},
		{AccountID: testAccount, VolumeID: "vol-c", DependsOn: []string{"snap-a", "snap-b", "vol-a", "vol-b"}, Snapshots: []string{}},
	}, b.Manifest.Volumes)
	assert.Equal(t, []Account{{AccountID: testAccount, AccountName: "tenant-a"}}, b.Manifest.Accounts)
	assert.Equal(t, Provider, b.Manifest.Provider)
	assert.Equal(t, uint64(9), b.Manifest.MaxEpoch)
	assert.Empty(t, b.Manifest.KeyFingerprint, "no selected volume is encrypted")
	assert.Equal(t, 2, res.Volumes)
	assert.Equal(t, len(want), res.Objects)
}

// Verifies: Q-41.
func TestDump_RecordsKeyFingerprintOnlyForEncryptedVolumes(t *testing.T) {
	f := newFixture(t)
	f.seedVolumeRecord(t, ebsmetadata.Volume{VolumeID: "vol-enc", Encrypted: true})

	_, err := f.dump(t, nil)
	require.ErrorContains(t, err, "no master key")

	_, err = f.dump(t, func(o *DumpOptions) { o.KeyFingerprint = "fp-1" })
	require.NoError(t, err)
	b := requireLoadable(t, f.dir)
	assert.Equal(t, "fp-1", b.Manifest.KeyFingerprint)
	assert.True(t, b.Manifest.Volumes[0].Encrypted)
}

// Verifies: Q-41.
func TestDump_SecondRunReadsOnlyChangedObjects(t *testing.T) {
	f := newFixture(t)
	f.seedVolume(t, "vol-a")
	_, err := f.dump(t, nil)
	require.NoError(t, err)

	f.store.resetReads()
	newChunk := "vol-a/chunks/chunk.00000000000000000011.00000000000000000002.bin"
	f.store.put(t, newChunk, "new chunk")
	f.commitHead(t, "vol-a", 1, "vol-a/"+chunkA1, newChunk)
	res, err := f.dump(t, nil)
	require.NoError(t, err)

	assert.Equal(t, map[string]int{
		"vol-a/map/head.00000000000000000011.00000000000000000001": 1,
		"vol-a/map/base.00000000000000000011.00000000000000000001": 1,
		"vol-a/config.json": 1,
		newChunk:            1,
	}, f.store.bodyReads(), "the unchanged chunk is not read again")
	assert.Equal(t, 3, res.Copied)
	second := requireLoadable(t, f.dir)
	assert.Equal(t, uint64(11), second.Manifest.MaxEpoch)
}

// Verifies: Q-41.
func TestDump_PrunesTheBlobsTheNewManifestDoesNotName(t *testing.T) {
	f := newFixture(t)
	f.seedVolume(t, "vol-a")
	_, err := f.dump(t, nil)
	require.NoError(t, err)
	old := requireLoadable(t, f.dir)
	var oldChunk Object
	for _, o := range old.Manifest.Objects {
		if o.Key == "vol-a/"+chunkA1 {
			oldChunk = o
		}
	}

	newChunk := "vol-a/chunks/chunk.00000000000000000011.00000000000000000001.bin"
	f.store.put(t, newChunk, "new chunk")
	f.commitHead(t, "vol-a", 1, newChunk)
	res, err := f.dump(t, nil)
	require.NoError(t, err)

	assert.Equal(t, 3, res.Unnamed, "the old head, base and chunk")
	assert.NoFileExists(t, old.BlobPath(oldChunk.SHA256))
	requireOnlyNamedBlobs(t, f.dir, requireLoadable(t, f.dir))
}

// Verifies: Q-41.
func TestDump_AFailedPruneReportsTheCommittedBackup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete from a read-only directory")
	}
	f := newFixture(t)
	f.seedVolume(t, "vol-a")
	f.seedVolume(t, "vol-b")
	_, err := f.dump(t, nil)
	require.NoError(t, err)

	blobs := filepath.Join(f.dir, BlobsDir)
	require.NoError(t, os.Chmod(blobs, 0o500))
	t.Cleanup(func() { _ = os.Chmod(blobs, 0o700) })
	res, err := f.dump(t, func(o *DumpOptions) {
		o.Filters = []s3dump.FilterRule{{Action: s3dump.FilterExclude, Pattern: testAccount + "/vol-b"}}
	})

	require.ErrorIs(t, err, ErrPruneIncomplete)
	require.NotNil(t, res, "the result of the committed backup")
	b := requireLoadable(t, f.dir)
	assert.NotContains(t, objectKeys(b), "vol-b/"+chunkA1, "the new manifest is committed")
}

// requireOnlyNamedBlobs checks that blobs/ holds only the blobs b names.
func requireOnlyNamedBlobs(t *testing.T, dir string, b *Backup) {
	t.Helper()
	named := map[string]bool{}
	for _, o := range b.Manifest.Objects {
		named[o.SHA256] = true
	}
	entries, err := os.ReadDir(filepath.Join(dir, BlobsDir))
	require.NoError(t, err)
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	assert.Len(t, got, len(named), "blobs/ holds a blob that the manifest does not name")
}

// Verifies: Q-41.
func TestDump_DryRunWritesNothing(t *testing.T) {
	f := newFixture(t)
	f.seedVolume(t, "vol-a")

	res, err := f.dump(t, func(o *DumpOptions) { o.DryRun = true })

	require.NoError(t, err)
	assert.Equal(t, 5, res.Objects)
	assert.Equal(t, 5, res.Copied)
	assert.Equal(t, res.Bytes, res.CopiedBytes)
	assert.NotContains(t, f.store.bodyReads(), "vol-a/"+chunkA1, "a dry run copies no chunk")
	assert.NoFileExists(t, filepath.Join(f.dir, ManifestName))
	assert.NoDirExists(t, filepath.Join(f.dir, BlobsDir))
}

// Verifies: Q-41.
func TestDump_SecondRunOnTheDirectoryIsBlocked(t *testing.T) {
	f := newFixture(t)
	f.seedVolume(t, "vol-a")
	_, err := f.dump(t, nil)
	require.NoError(t, err)
	f.store.put(t, "vol-a/"+chunkA1, "rewritten chunk")

	unlock, err := LockDir(f.dir)
	require.NoError(t, err)
	_, err = f.dump(t, nil)
	require.ErrorIs(t, err, ErrLocked)
	requireLoadable(t, f.dir)

	unlock()
	_, err = f.dump(t, nil)
	require.NoError(t, err)
}

// Verifies: Q-41.
func TestDump_NoMatchingVolume(t *testing.T) {
	f := newFixture(t)
	f.seedVolume(t, "vol-a")
	_, err := f.dump(t, func(o *DumpOptions) {
		o.Filters = []s3dump.FilterRule{{Action: s3dump.FilterExclude, Pattern: "*"}}
	})
	require.ErrorContains(t, err, "no volume matches")
}

// Verifies: ADR-0006:S4.
func TestReadBackup_RefusesOtherFormatAndBadSums(t *testing.T) {
	dir := t.TempDir()
	_, err := ReadBackup(dir)
	require.ErrorContains(t, err, "has no manifest.json")

	require.NoError(t, writeManifest(dir, &Manifest{FormatVersion: 2}))
	_, err = ReadBackup(dir)
	require.ErrorContains(t, err, "format version 2")

	require.NoError(t, writeManifest(dir, &Manifest{FormatVersion: FormatVersion, Objects: []Object{{Key: "k", SHA256: "../x"}}}))
	_, err = ReadBackup(dir)
	require.ErrorContains(t, err, "invalid sha256")
}

// Verifies: Q-41.
func TestVerifyBlob_FindsAChangedByte(t *testing.T) {
	f := newFixture(t)
	f.seedVolume(t, "vol-a")
	_, err := f.dump(t, nil)
	require.NoError(t, err)
	b := requireLoadable(t, f.dir)
	o := b.Manifest.Objects[0]
	data, err := os.ReadFile(b.BlobPath(o.SHA256))
	require.NoError(t, err)
	data[0] ^= 1
	require.NoError(t, os.WriteFile(b.BlobPath(o.SHA256), data, 0o600))

	assert.ErrorContains(t, b.VerifyBlob(o), "sha256")
}

// Verifies: Q-65.
func TestKeyEpoch(t *testing.T) {
	cases := []struct {
		key   string
		epoch uint64
		ok    bool
	}{
		{"vol-a/map/head.00000000000000000126.00000000000000000003", 126, true},
		{"vol-a/map/delta.00000000000000000005.00000000000000000001", 5, true},
		{"vol-a/map/base.00000000001000000000.00000000000000000001", 1000000000, true},
		{"vol-a/chunks/chunk.00000000000000000042.00000000000000000007.bin", 42, true},
		{"vol-a/chunks/chunk.00000012.bin", 0, true},
		{"vol-a/config.json", 0, false},
		{"vol-a/checkpoints/blocks.00000000.bin", 0, false},
		{"vol-a/map/head.x.1", 0, false},
		{"vol-a/map/head.5", 0, false},
		{"vol-a/chunks/chunk.5.x.bin", 0, false},
		{"vol-a/chunks/chunk.x.bin", 0, false},
		{"vol-a/chunks/chunk.5", 0, false},
		{"vol-a/map/head.99999999999999999999.1", 0, false},
		{"map/head.00000000000000000001.00000000000000000001", 0, false},
	}
	for _, tc := range cases {
		e, ok := KeyEpoch(tc.key)
		assert.Equal(t, tc.ok, ok, tc.key)
		assert.Equal(t, tc.epoch, e, tc.key)
	}
	assert.Equal(t, uint64(42), MaxEpoch([]Object{{Key: "vol-a/chunks/chunk.00000012.bin"}, {Key: "vol-a/chunks/chunk.42.1.bin"}, {Key: "vol-a/map/head.7.1"}}))
}
