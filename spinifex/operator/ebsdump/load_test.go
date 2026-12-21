package ebsdump

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/viperblock/types"
	"github.com/mulgadc/viperblock/viperblock"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/snapshot"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/operator/s3dump"
	ebsviperblock "github.com/mulgadc/spinifex/spinifex/providers/ebs/viperblock"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

// loadStore records each write to the bucket and can run a hook on one.
type loadStore struct {
	*countingStore

	wmu     sync.Mutex
	writes  []string
	onWrite func(key string)
}

func (s *loadStore) wrote(key string) {
	s.wmu.Lock()
	s.writes = append(s.writes, key)
	hook := s.onWrite
	s.wmu.Unlock()
	if hook != nil {
		hook(key)
	}
}

func (s *loadStore) written() []string {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return append([]string(nil), s.writes...)
}

func (s *loadStore) PutObject(ctx context.Context, in *s3.PutObjectInput) (*s3.PutObjectOutput, error) {
	out, err := s.countingStore.PutObject(ctx, in)
	if err == nil {
		s.wrote(aws.StringValue(in.Key))
	}
	return out, err
}

func (s *loadStore) PutObjectIf(ctx context.Context, in *s3.PutObjectInput, cond objectstore.WriteCondition) (*s3.PutObjectOutput, error) {
	out, err := s.MemoryObjectStore.PutObjectIf(ctx, in, cond)
	if err == nil {
		s.wrote(aws.StringValue(in.Key))
	}
	return out, err
}

func (s *loadStore) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error) {
	out, err := s.countingStore.DeleteObject(ctx, in)
	if err == nil {
		s.wrote(aws.StringValue(in.Key))
	}
	return out, err
}

var _ objectstore.ConditionalPutter = (*loadStore)(nil)

type statusAccounts map[string]iamdomain.Account

func (a statusAccounts) GetAccount(id string) (*iamdomain.Account, error) {
	acc, ok := a[id]
	if !ok {
		return nil, errors.New("no such account")
	}
	return &acc, nil
}

var _ AccountReader = statusAccounts(nil)

// fakeHold is a lease hold whose loss a test controls.
type fakeHold struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	mu       sync.Mutex
	lost     error
	released bool
}

var _ Hold = (*fakeHold)(nil)

func (h *fakeHold) WriteContext() (context.Context, context.CancelFunc) {
	return context.WithCancel(h.ctx)
}

func (h *fakeHold) Release(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.released = true
	h.cancel(context.Canceled)
	return h.lost
}

func (h *fakeHold) lose(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lost = err
	h.cancel(err)
}

var errHoldLost = errors.New("the hold was lost")

type loadFixture struct {
	*fixture

	dst      *loadStore
	nc       *nats.Conn
	js       jetstream.JetStream
	index    jetstream.KeyValue
	accounts statusAccounts
	key      *masterkey.Key
	config   *config.ClusterConfig

	mu         sync.Mutex
	holds      map[string]*fakeHold
	beforeHold func(volumeID string)
	realHold   bool
}

// newLoadFixture dumps from f.store and loads into the same store, as a
// clobber does. Call onEmptyTarget to load into another store.
func newLoadFixture(t *testing.T) *loadFixture {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	ctx := context.Background()
	_, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: LeaseBucket, History: 1})
	require.NoError(t, err)
	index, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: snapshot.KVBucketVolumeSnapshots, History: 10})
	require.NoError(t, err)
	f := newFixture(t)
	return &loadFixture{
		fixture:  f,
		dst:      &loadStore{countingStore: f.store},
		nc:       nc,
		js:       js,
		index:    index,
		accounts: statusAccounts{testAccount: {AccountID: testAccount, AccountName: "tenant-a", Status: iamdomain.AccountStatusActive}},
		config:   viperblockConfig(config.EBSProviderViperblockd),
		holds:    map[string]*fakeHold{},
	}
}

func (lf *loadFixture) onEmptyTarget() {
	lf.dst = &loadStore{countingStore: newStore()}
}

func (lf *loadFixture) hold(ctx context.Context, volumeID string) (Hold, error) {
	if lf.beforeHold != nil {
		lf.beforeHold(volumeID)
	}
	if lf.realHold {
		return ebsviperblock.HoldVolumeLease(ctx, lf.nc, "spx-admin-ebs-load@test/1", volumeID)
	}
	hctx, cancel := context.WithCancelCause(ctx)
	h := &fakeHold{ctx: hctx, cancel: cancel}
	lf.mu.Lock()
	lf.holds[volumeID] = h
	lf.mu.Unlock()
	return h, nil
}

func (lf *loadFixture) heldVolume(id string) *fakeHold {
	lf.mu.Lock()
	defer lf.mu.Unlock()
	return lf.holds[id]
}

func (lf *loadFixture) load(t *testing.T, mut func(*LoadOptions)) (*LoadResult, error) {
	t.Helper()
	opts := LoadOptions{Dir: lf.dir, Config: lf.config, MasterKey: lf.key}
	if mut != nil {
		mut(&opts)
	}
	c := Cluster{Objects: lf.dst, Bucket: testBucket, Markers: lf.markers, Accounts: lf.accounts, JS: lf.js, Hold: lf.hold}
	return Load(context.Background(), c, opts)
}

func (lf *loadFixture) mustDump(t *testing.T) {
	t.Helper()
	_, err := lf.dump(t, func(o *DumpOptions) {
		if lf.key != nil {
			o.KeyFingerprint = lf.key.Fingerprint
		}
	})
	require.NoError(t, err)
}

func body(t *testing.T, s objectstore.ObjectStore, key string) string {
	t.Helper()
	resp, err := s.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(testBucket), Key: aws.String(key)})
	require.NoError(t, err, key)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(data)
}

func allObjects(t *testing.T, s objectstore.ObjectStore) map[string]string {
	t.Helper()
	objs, _, err := objectstore.ListAll(context.Background(), s, &s3.ListObjectsV2Input{Bucket: aws.String(testBucket)})
	require.NoError(t, err)
	out := map[string]string{}
	for _, o := range objs {
		out[aws.StringValue(o.Key)] = body(t, s, aws.StringValue(o.Key))
	}
	return out
}

func volumeRecord(t *testing.T, s objectstore.ObjectStore, id string) ebsmetadata.Volume {
	t.Helper()
	v, err := ebsmetadata.NewStore(s, testBucket).GetVolume(context.Background(), testAccount, id)
	require.NoError(t, err)
	return v
}

// seedClone writes vol-a, its snapshot snap-a with a record, and vol-b, a
// clone of snap-a.
func (lf *loadFixture) seedClone(t *testing.T) {
	t.Helper()
	lf.seedVolume(t, "vol-a")
	lf.seedVolume(t, "vol-b")
	lf.store.put(t, "snap-a/config.json", "config of snap-a")
	lf.store.put(t, "snap-a/checkpoints/blocks.00000000.bin", "map of snap-a")
	lf.chain.volSnap["vol-b"] = "snap-a"
	lf.chain.snapSrc["snap-a"] = []string{"vol-a"}
	require.NoError(t, ebsmetadata.NewStore(lf.store, testBucket).PutSnapshot(context.Background(),
		ebsmetadata.Snapshot{SnapshotID: "snap-a", VolumeID: "vol-a", OwnerID: testAccount}))
}

func (lf *loadFixture) nextLeaseRevision(t *testing.T) uint64 {
	t.Helper()
	kv, err := lf.js.KeyValue(context.Background(), LeaseBucket)
	require.NoError(t, err)
	rev, err := kv.Create(context.Background(), "vol-probe", []byte("{}"))
	require.NoError(t, err)
	require.NoError(t, kv.Delete(context.Background(), "vol-probe"))
	return rev
}

// Verifies: Q-41.
func TestLoad_RoundTripIntoAnEmptyCluster(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedClone(t)
	lf.mustDump(t)
	want := allObjects(t, lf.store)
	lf.onEmptyTarget()

	res, err := lf.load(t, nil)
	require.NoError(t, err)

	assert.Equal(t, want, allObjects(t, lf.dst), "the target must hold every object of the backup, byte for byte")
	assert.Equal(t, uint64(10), res.AdvanceTo)
	assert.Greater(t, lf.nextLeaseRevision(t), uint64(9), "a launch epoch must be above every epoch of the backup")
	for _, v := range res.Volumes {
		assert.False(t, v.Replaced, v.VolumeID)
		assert.False(t, v.RecordChanged, v.VolumeID)
	}
	assert.Empty(t, lf.holds, "a new volume needs no hold")
	entry, err := lf.index.Get(context.Background(), "vol-a")
	require.NoError(t, err, "a restored source volume must be in the snapshot index")
	var list []string
	require.NoError(t, json.Unmarshal(entry.Value(), &list))
	assert.Equal(t, []string{"snap-a"}, list)
}

// Verifies: ADR-0003:S7.
func TestLoad_DependencyPrefixIsAddOnly(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedClone(t)
	lf.mustDump(t)
	// The source volume wrote newer data after the dump, and one snapshot
	// object is gone from the target.
	lf.store.put(t, "vol-a/"+chunkA1, "newer chunk of vol-a")
	lf.store.put(t, "vol-a/chunks/chunk.00000000000000000012.00000000000000000003.bin", "new chunk of vol-a")
	_, err := lf.store.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(testBucket), Key: aws.String("snap-a/config.json")})
	require.NoError(t, err)

	res, err := lf.load(t, func(o *LoadOptions) {
		o.Filters = []s3dump.FilterRule{{Action: s3dump.FilterExclude, Pattern: "*"}, {Action: s3dump.FilterInclude, Pattern: testAccount + "/vol-b"}}
	})
	require.NoError(t, err)

	assert.Equal(t, "newer chunk of vol-a", body(t, lf.dst, "vol-a/"+chunkA1))
	assert.Equal(t, "new chunk of vol-a", body(t, lf.dst, "vol-a/chunks/chunk.00000000000000000012.00000000000000000003.bin"))
	assert.Equal(t, "config of snap-a", body(t, lf.dst, "snap-a/config.json"))
	assert.Equal(t, 1, res.DepUploaded)
	for _, key := range lf.dst.written() {
		assert.False(t, strings.HasPrefix(key, "vol-a/"), "load wrote %s under a dependency prefix", key)
	}
}

// Verifies: Q-66.
func TestLoad_ReportsADependencyVolumeWithNoRecord(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedClone(t)
	lf.mustDump(t)
	lf.onEmptyTarget()

	res, err := lf.load(t, func(o *LoadOptions) {
		o.Filters = []s3dump.FilterRule{{Action: s3dump.FilterExclude, Pattern: "*"}, {Action: s3dump.FilterInclude, Pattern: testAccount + "/vol-b"}}
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"vol-a"}, res.Orphans)
	_, err = lf.index.Get(context.Background(), "vol-a")
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound, "a snapshot whose source has no record needs no index entry")
}

// A source volume restored after its clone must still protect the snapshot
// that the clone reads, so DeleteVolume refuses it.
// Verifies: Q-66.
func TestLoad_SourceRestoredInALaterLoadIsIndexed(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedClone(t)
	lf.mustDump(t)
	lf.onEmptyTarget()
	only := func(id string) func(*LoadOptions) {
		return func(o *LoadOptions) {
			o.Filters = []s3dump.FilterRule{{Action: s3dump.FilterExclude, Pattern: "*"}, {Action: s3dump.FilterInclude, Pattern: testAccount + "/" + id}}
		}
	}

	_, err := lf.load(t, only("vol-b"))
	require.NoError(t, err)
	_, err = lf.index.Get(context.Background(), "vol-a")
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound)
	_, err = lf.load(t, only("vol-a"))
	require.NoError(t, err)

	entry, err := lf.index.Get(context.Background(), "vol-a")
	require.NoError(t, err, "the restored source volume must be in the snapshot index")
	var list []string
	require.NoError(t, json.Unmarshal(entry.Value(), &list))
	assert.Equal(t, []string{"snap-a"}, list)
}

// Verifies: Q-41.
func TestLoad_ClobberMakesThePrefixEqualToTheBackup(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedVolume(t, "vol-a")
	lf.mustDump(t)
	lf.store.put(t, "vol-a/"+chunkA1, "chunk written after the dump")
	lf.store.put(t, "vol-a/chunks/chunk.00000000000000000020.00000000000000000002.bin", "new chunk")
	lf.store.put(t, "vol-a/config.json", "config written after the dump")

	res, err := lf.load(t, nil)
	require.NoError(t, err)

	assert.Equal(t, "chunk of vol-a", body(t, lf.dst, "vol-a/"+chunkA1))
	assert.Equal(t, configBody("vol-a"), body(t, lf.dst, "vol-a/config.json"))
	_, err = lf.dst.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(testBucket), Key: aws.String("vol-a/chunks/chunk.00000000000000000020.00000000000000000002.bin")})
	assert.True(t, objectstore.IsNoSuchKeyError(err), "load must delete an object that the backup does not name")
	require.Len(t, res.Volumes, 1)
	assert.True(t, res.Volumes[0].Replaced)
	assert.Equal(t, 2, res.Volumes[0].Uploaded)
	assert.Equal(t, 1, res.Volumes[0].Deleted)
	recordKey, _ := ebsmetadata.VolumeKey(testAccount, "vol-a")
	assert.Equal(t, []string{
		"vol-a/" + chunkA1,
		"vol-a/chunks/chunk.00000000000000000020.00000000000000000002.bin",
		"vol-a/config.json",
		recordKey,
	}, lf.dst.written(), "config.json comes after every other object of the prefix")
	assert.True(t, lf.heldVolume("vol-a").released)
}

// Verifies: Q-65.
func TestLoad_RefusesAnotherProviderBeforeAnyReadOrWrite(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedVolume(t, "vol-a")
	lf.mustDump(t)

	lf.config = viperblockConfig(config.EBSProviderViperblockd, config.EBSProviderOCIBSD)
	lf.store.resetReads()
	_, err := lf.load(t, nil)
	require.ErrorContains(t, err, "node2 ("+config.EBSProviderOCIBSD+")")
	assert.Empty(t, lf.store.bodyReads())

	lf.config = viperblockConfig(config.EBSProviderViperblockd)
	b, err := ReadBackup(lf.dir)
	require.NoError(t, err)
	b.Manifest.Provider = config.EBSProviderQEMUNBD
	require.NoError(t, writeManifest(lf.dir, &b.Manifest))
	_, err = lf.load(t, nil)
	require.ErrorContains(t, err, "from provider")
	assert.Empty(t, lf.store.bodyReads())
	assert.Empty(t, lf.dst.written())
}

// Verifies: Q-65.
func TestLoad_RefusesEachExistingVolumeThatIsNotClosed(t *testing.T) {
	lf := newLoadFixture(t)
	for _, id := range []string{"vol-attached", "vol-leased", "vol-dirty", "vol-closed"} {
		lf.seedVolume(t, id)
	}
	lf.mustDump(t)
	lf.store.putVolume(t, ebsmetadata.Volume{VolumeID: "vol-attached", State: "in-use", AttachedInstance: "i-1"})
	lf.markers.set("vol-leased", "vol-dirty")

	_, err := lf.load(t, nil)

	var notClosed *NotClosedError
	require.ErrorAs(t, err, &notClosed)
	got := map[string][]string{}
	for _, v := range notClosed.Volumes {
		got[v.VolumeID] = v.Reasons
	}
	assert.Equal(t, map[string][]string{
		"vol-attached": {"state is in-use", "attached to i-1"},
		"vol-leased":   {"a node holds its lease"},
		"vol-dirty":    {"it has a dirty marker"},
	}, got)
	assert.Empty(t, lf.dst.written())
	assert.Equal(t, uint64(1), lf.nextLeaseRevision(t), "pass 1 must not advance the lease stream")
}

// Verifies: Q-65.
func TestLoad_RefusesAnAccountThatDoesNotMatch(t *testing.T) {
	cases := map[string]statusAccounts{
		"absent":     {},
		"suspended":  {testAccount: {AccountID: testAccount, AccountName: "tenant-a", Status: iamdomain.AccountStatusSuspended}},
		"other name": {testAccount: {AccountID: testAccount, AccountName: "tenant-b", Status: iamdomain.AccountStatusActive}},
	}
	for name, accounts := range cases {
		t.Run(name, func(t *testing.T) {
			lf := newLoadFixture(t)
			lf.seedVolume(t, "vol-a")
			lf.mustDump(t)
			lf.onEmptyTarget()
			lf.accounts = accounts

			_, err := lf.load(t, nil)
			require.ErrorContains(t, err, "account "+testAccount)
			assert.Empty(t, lf.dst.written())
		})
	}
}

// Verifies: Q-41.
func TestLoad_RefusesAChangedBlob(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedVolume(t, "vol-a")
	lf.mustDump(t)
	lf.onEmptyTarget()
	b := requireLoadable(t, lf.dir)
	o := b.Manifest.Objects[0]
	data, err := os.ReadFile(b.BlobPath(o.SHA256))
	require.NoError(t, err)
	data[0] ^= 1
	require.NoError(t, os.WriteFile(b.BlobPath(o.SHA256), data, 0o600))

	_, err = lf.load(t, nil)
	require.ErrorContains(t, err, "sha256")
	assert.Empty(t, lf.dst.written())
}

// Verifies: Q-65.
func TestLoad_RefusesABackedUpRecordThatIsNotClosed(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedVolume(t, "vol-a")
	lf.mustDump(t)
	lf.onEmptyTarget()
	b := requireLoadable(t, lf.dir)
	key, err := ebsmetadata.VolumeKey(testAccount, "vol-a")
	require.NoError(t, err)
	data, err := ebsmetadata.MarshalVolume(ebsmetadata.Volume{VolumeID: "vol-a", TenantID: testAccount, State: "in-use", AttachedInstance: "i-1"})
	require.NoError(t, err)
	sum, size, err := writeBlob(lf.dir, strings.NewReader(string(data)))
	require.NoError(t, err)
	for i, o := range b.Manifest.Objects {
		if o.Key == key {
			b.Manifest.Objects[i].SHA256, b.Manifest.Objects[i].Size = sum, size
		}
	}
	require.NoError(t, writeManifest(lf.dir, &b.Manifest))

	_, err = lf.load(t, nil)

	require.ErrorContains(t, err, "vol-a")
	assert.ErrorContains(t, err, "attached to i-1")
	assert.Empty(t, lf.dst.written())
}

// A damaged snapshot record outside the selected dependencies does not stop
// a filtered load.
// Verifies: Q-41.
func TestLoad_FilteredLoadSkipsAnUnrelatedSnapshotRecord(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedClone(t)
	lf.mustDump(t)
	lf.onEmptyTarget()
	b := requireLoadable(t, lf.dir)
	key, err := ebsmetadata.SnapshotKey(testAccount, "snap-a")
	require.NoError(t, err)
	for _, o := range b.Manifest.Objects {
		if o.Key == key {
			require.NoError(t, os.Remove(b.BlobPath(o.SHA256)))
		}
	}

	_, err = lf.load(t, func(o *LoadOptions) {
		o.Filters = []s3dump.FilterRule{{Action: s3dump.FilterExclude, Pattern: "*"}, {Action: s3dump.FilterInclude, Pattern: testAccount + "/vol-a"}}
	})
	require.NoError(t, err)
	assert.Equal(t, "chunk of vol-a", body(t, lf.dst, "vol-a/"+chunkA1))

	_, err = lf.load(t, nil)
	require.ErrorContains(t, err, key, "a load that needs the snapshot record must refuse its damaged blob")
}

// Verifies: Q-65.
func TestLoad_RefusesAnEncryptedVolumeWithAnotherKey(t *testing.T) {
	lf := newLoadFixture(t)
	lf.key = newMasterKey(t)
	lf.store.putVolume(t, ebsmetadata.Volume{VolumeID: "vol-enc", Encrypted: true, CapacityGiB: 1})
	lf.store.put(t, "vol-enc/config.json", configBody("vol-enc"))
	lf.seedMap(t, "vol-enc")
	lf.mustDump(t)
	lf.onEmptyTarget()

	lf.key = newMasterKey(t)
	_, err := lf.load(t, nil)
	require.ErrorContains(t, err, "encrypted with master key")
	lf.key = nil
	_, err = lf.load(t, nil)
	require.ErrorContains(t, err, "no master key")
	assert.Empty(t, lf.dst.written())
}

// Verifies: Q-66, ADR-0003:S7.
func TestLoad_RefusesAReplaceThatWouldDeleteSnapshotData(t *testing.T) {
	cases := map[string]func(lf *loadFixture){
		"snapshot taken after the dump": func(lf *loadFixture) {
			_, err := lf.index.Put(context.Background(), "vol-a", []byte(`["snap-new"]`))
			require.NoError(t, err)
		},
		"index unreadable": func(lf *loadFixture) {
			_, err := lf.index.Put(context.Background(), "vol-a", []byte(`{not json`))
			require.NoError(t, err)
		},
		"snapshot completes between the checks and the hold": func(lf *loadFixture) {
			lf.beforeHold = func(string) {
				_, err := lf.index.Put(context.Background(), "vol-a", []byte(`["snap-new"]`))
				if err != nil {
					panic(err)
				}
			}
		},
	}
	for name, inject := range cases {
		t.Run(name, func(t *testing.T) {
			lf := newLoadFixture(t)
			lf.seedVolume(t, "vol-a")
			lf.mustDump(t)
			lf.store.put(t, "vol-a/"+chunkA1, "chunk that the new snapshot reads")
			inject(lf)

			_, err := lf.load(t, nil)

			require.ErrorContains(t, err, "vol-a")
			assert.Empty(t, lf.dst.written(), "load wrote an object")
			assert.Equal(t, "chunk that the new snapshot reads", body(t, lf.dst, "vol-a/"+chunkA1))
			if h := lf.heldVolume("vol-a"); h != nil {
				assert.True(t, h.released, "a failed check must release the hold")
			}
		})
	}
}

// Verifies: Q-66.
func TestLoad_SnapshotInTheBackupAllowsTheReplace(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedClone(t)
	lf.mustDump(t)
	_, err := lf.index.Put(context.Background(), "vol-a", []byte(`["snap-a"]`))
	require.NoError(t, err)

	_, err = lf.load(t, nil)
	require.NoError(t, err)
}

// Verifies: Q-65.
func TestLoad_AttachBeforeTheHoldStopsBeforeAnyWrite(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedVolume(t, "vol-a")
	lf.mustDump(t)
	lf.beforeHold = func(string) {
		lf.store.putVolume(t, ebsmetadata.Volume{VolumeID: "vol-a", State: "in-use", AttachedInstance: "i-1"})
	}

	_, err := lf.load(t, nil)

	require.ErrorIs(t, err, ErrChanged)
	assert.Empty(t, lf.dst.written())
	assert.True(t, lf.heldVolume("vol-a").released)
	assert.Equal(t, "i-1", volumeRecord(t, lf.dst, "vol-a").AttachedInstance)
}

// Verifies: Q-65.
func TestLoad_AttachAfterTheHoldKeepsTheRecord(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedVolume(t, "vol-a")
	lf.mustDump(t)
	lf.store.put(t, "vol-a/"+chunkA1, "chunk written after the dump")
	var once sync.Once
	lf.dst.onWrite = func(key string) {
		once.Do(func() {
			lf.store.putVolume(t, ebsmetadata.Volume{VolumeID: "vol-a", State: "in-use", AttachedInstance: "i-1"})
		})
	}

	res, err := lf.load(t, nil)

	require.NoError(t, err)
	require.Len(t, res.Volumes, 1)
	assert.True(t, res.Volumes[0].RecordChanged)
	assert.Equal(t, "i-1", volumeRecord(t, lf.dst, "vol-a").AttachedInstance, "load must not overwrite a record changed during the load")
	assert.Equal(t, "chunk of vol-a", body(t, lf.dst, "vol-a/"+chunkA1))
}

// Verifies: Q-65.
func TestLoad_LostHoldStopsTheWrites(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedVolume(t, "vol-a")
	lf.mustDump(t)
	lf.store.put(t, "vol-a/"+chunkA1, "chunk written after the dump")
	lf.store.put(t, "vol-a/"+headA1, "head written after the dump")
	lf.store.put(t, "vol-a/config.json", "config written after the dump")
	lf.dst.onWrite = func(string) { lf.heldVolume("vol-a").lose(errHoldLost) }

	res, err := lf.load(t, nil)

	require.ErrorIs(t, err, errHoldLost)
	assert.Len(t, lf.dst.written(), 1, "load wrote after it lost the hold")
	require.Len(t, res.Volumes, 1)
	assert.ErrorIs(t, res.Volumes[0].HoldLost, errHoldLost)
	assert.Equal(t, "config written after the dump", body(t, lf.dst, "vol-a/config.json"))
}

// Verifies: Q-65.
func TestLoad_AdvancesTheLeaseStreamBeforeItHoldsALease(t *testing.T) {
	lf := newLoadFixture(t)
	lf.realHold = true
	const epoch = 1_000_000_000
	highHead := "map/head.00000000001000000000.00000000000000000003"
	lf.seedVolume(t, "vol-a")
	lf.store.put(t, "vol-a/"+highHead, "vol-a/"+baseA1)
	lf.mustDump(t)
	lf.store.put(t, "vol-a/"+chunkA1, "chunk written after the dump")

	res, err := lf.load(t, nil)

	require.NoError(t, err)
	assert.Equal(t, uint64(epoch+1), res.AdvanceTo)
	assert.True(t, res.Volumes[0].Replaced)
	assert.NoError(t, res.Volumes[0].HoldLost)
	assert.Greater(t, lf.nextLeaseRevision(t), uint64(epoch))
	assert.Equal(t, "chunk of vol-a", body(t, lf.dst, "vol-a/"+chunkA1))
}

// Verifies: Q-65.
func TestLoad_RefusesToAdvanceWhileAVolumeIsOpen(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedVolume(t, "vol-a")
	lf.mustDump(t)
	lf.onEmptyTarget()
	kv, err := lf.js.KeyValue(context.Background(), LeaseBucket)
	require.NoError(t, err)
	_, err = kv.Create(context.Background(), "vol-open", []byte("{}"))
	require.NoError(t, err)

	_, err = lf.load(t, nil)

	require.ErrorContains(t, err, "no open volume")
	assert.Empty(t, lf.dst.written())
	_, err = kv.Get(context.Background(), "vol-open")
	assert.NoError(t, err, "the open volume must keep its lease")
}

// Verifies: ADR-0003:S7.
func TestLoad_DryRunWritesNothing(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedVolume(t, "vol-a")
	lf.mustDump(t)
	lf.store.put(t, "vol-a/"+chunkA1, "chunk written after the dump")
	lf.store.put(t, "vol-a/chunks/chunk.00000000000000000020.00000000000000000002.bin", "new chunk")

	res, err := lf.load(t, func(o *LoadOptions) { o.DryRun = true })

	require.NoError(t, err)
	assert.Equal(t, uint64(10), res.AdvanceTo)
	require.Len(t, res.Volumes, 1)
	assert.Equal(t, LoadedVolume{AccountID: testAccount, VolumeID: "vol-a", Replaced: true, Uploaded: 1, UploadedBytes: int64(len("chunk of vol-a")), Deleted: 1}, res.Volumes[0])
	assert.Empty(t, lf.dst.written())
	assert.Empty(t, lf.holds)
	assert.Equal(t, uint64(1), lf.nextLeaseRevision(t))
}

// Verifies: Q-41.
func TestLoad_IsBlockedWhileTheDirectoryIsLocked(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedVolume(t, "vol-a")
	lf.mustDump(t)
	unlock, err := LockDir(lf.dir)
	require.NoError(t, err)
	defer unlock()

	_, err = lf.load(t, nil)
	require.ErrorIs(t, err, ErrLocked)
	assert.Empty(t, lf.dst.written())
}

func newMasterKey(t *testing.T) *masterkey.Key {
	t.Helper()
	raw := make([]byte, 32)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	key, err := masterkey.New(raw)
	require.NoError(t, err)
	return key
}

func stateOf(t *testing.T, blob string) viperblock.VBState {
	t.Helper()
	var s viperblock.VBState
	require.NoError(t, json.Unmarshal(viperblock.StateBody([]byte(blob)), &s))
	return s
}

// Verifies: Q-65.
func TestLoad_ClobberOfAnEncryptedVolumeKeepsTheCounters(t *testing.T) {
	lf := newLoadFixture(t)
	lf.key = newMasterKey(t)
	vb := newFileVolume(t, filepath.Join(t.TempDir(), "vb"), "vol-enc", "", lf.key)
	older, err := vb.Backend.Read(types.FileTypeConfig, 0, 0, 0)
	require.NoError(t, err)
	lf.store.putVolume(t, ebsmetadata.Volume{VolumeID: "vol-enc", Encrypted: true, CapacityGiB: 1})
	lf.store.put(t, "vol-enc/config.json", string(older))
	lf.seedMap(t, "vol-enc")
	lf.mustDump(t)

	// The volume writes again after the dump.
	block := make([]byte, vb.BlockSize)
	require.NoError(t, vb.Write(1, block))
	require.NoError(t, vb.Flush())
	require.NoError(t, vb.WriteWALToChunk(true))
	require.NoError(t, vb.SaveState())
	newer, err := vb.Backend.Read(types.FileTypeConfig, 0, 0, 0)
	require.NoError(t, err)
	lf.store.put(t, "vol-enc/config.json", string(newer))

	_, err = lf.load(t, nil)
	require.NoError(t, err)

	got, n := stateOf(t, body(t, lf.dst, "vol-enc/config.json")), stateOf(t, string(newer))
	assert.GreaterOrEqual(t, got.SeqNumHighWater, n.SeqNumHighWater)
	assert.Greater(t, got.StateSeqNum, n.StateSeqNum)
	assert.Equal(t, stateOf(t, string(older)).VolumeUUID, got.VolumeUUID)
}

// A target config.json that does not authenticate stops the load before it
// writes any object, also under the dependency prefixes.
// Verifies: Q-65.
func TestLoad_TamperedTargetConfigStopsBeforeAnyWrite(t *testing.T) {
	lf := newLoadFixture(t)
	lf.key = newMasterKey(t)
	lf.seedClone(t)
	vb := newFileVolume(t, filepath.Join(t.TempDir(), "vb"), "vol-b", "", lf.key)
	sealed, err := vb.Backend.Read(types.FileTypeConfig, 0, 0, 0)
	require.NoError(t, err)
	lf.store.putVolume(t, ebsmetadata.Volume{VolumeID: "vol-b", Encrypted: true, CapacityGiB: 1})
	lf.store.put(t, "vol-b/config.json", string(sealed))
	lf.mustDump(t)
	// Each of these changes needs a write that load must not do.
	_, err = lf.store.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(testBucket), Key: aws.String("snap-a/config.json")})
	require.NoError(t, err)
	lf.store.put(t, "vol-b/"+chunkA1, "chunk written after the dump")
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 1
	lf.store.put(t, "vol-b/config.json", string(tampered))
	before := allObjects(t, lf.dst)

	_, err = lf.load(t, nil)

	require.ErrorContains(t, err, "vol-b: merge config.json")
	assert.Empty(t, lf.dst.written(), "load wrote an object")
	assert.Equal(t, before, allObjects(t, lf.dst))
	assert.True(t, lf.heldVolume("vol-b").released)
}

// A failed snapshot index write stops the load before it publishes any
// volume or snapshot record.
// Verifies: Q-66.
func TestLoad_FailedIndexWriteStopsBeforeAnyRecord(t *testing.T) {
	lf := newLoadFixture(t)
	lf.seedClone(t)
	lf.mustDump(t)
	lf.onEmptyTarget()
	var once sync.Once
	lf.dst.onWrite = func(string) {
		once.Do(func() {
			require.NoError(t, lf.js.DeleteKeyValue(context.Background(), snapshot.KVBucketVolumeSnapshots))
		})
	}

	_, err := lf.load(t, nil)

	require.ErrorContains(t, err, "snapshot index")
	written := lf.dst.written()
	require.NotEmpty(t, written)
	for _, id := range []string{"vol-a", "vol-b"} {
		key, err := ebsmetadata.VolumeKey(testAccount, id)
		require.NoError(t, err)
		assert.NotContains(t, written, key)
	}
	snapKey, err := ebsmetadata.SnapshotKey(testAccount, "snap-a")
	require.NoError(t, err)
	assert.NotContains(t, written, snapKey)
}
