package ebsdump

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/mulgadc/bluebottle/pkg/masterkey"
	"github.com/mulgadc/viperblock/viperblock"
	"github.com/mulgadc/viperblock/viperblock/backends/file"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs/viperblock/dirty"
)

// Verifies: Q-65.
func TestKVMarkers_ReadsLeaseAndDirtyEntries(t *testing.T) {
	_, nc, js := testutil.StartTestJetStream(t)
	ctx := context.Background()

	m, err := NewKVMarkers(ctx, nc)
	require.NoError(t, err)
	leased, err := m.Leased(ctx, "vol-a")
	require.NoError(t, err)
	assert.False(t, leased, "a cluster with no lease bucket holds no lease")

	leases, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: LeaseBucket})
	require.NoError(t, err)
	dirtyKV, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: dirty.DirtyBucket})
	require.NoError(t, err)
	_, err = leases.Put(ctx, "vol-leased", []byte(`{"owner":"node1"}`))
	require.NoError(t, err)
	_, err = dirtyKV.Put(ctx, "vol-dirty", []byte(`{"owner":"node1"}`))
	require.NoError(t, err)
	_, err = leases.Put(ctx, "vol-released", []byte(`{"owner":"node1"}`))
	require.NoError(t, err)
	require.NoError(t, leases.Delete(ctx, "vol-released"))

	m, err = NewKVMarkers(ctx, nc)
	require.NoError(t, err)
	for _, tc := range []struct {
		volume        string
		leased, dirty bool
	}{
		{"vol-leased", true, false},
		{"vol-dirty", false, true},
		{"vol-released", false, false},
		{"vol-none", false, false},
	} {
		leased, err := m.Leased(ctx, tc.volume)
		require.NoError(t, err)
		isDirty, err := m.Dirty(ctx, tc.volume)
		require.NoError(t, err)
		assert.Equal(t, tc.leased, leased, tc.volume)
		assert.Equal(t, tc.dirty, isDirty, tc.volume)
	}
	_, err = m.Leased(ctx, "vol.a")
	assert.ErrorContains(t, err, "cannot be a KV key")
}

// Verifies: Q-41.
func TestKVAccounts_ReadsTheExistingBucketOnly(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	ctx := context.Background()

	_, err := NewKVAccounts(ctx, js)
	require.ErrorContains(t, err, iamdomain.KVBucketAccounts)
	_, err = js.KeyValue(ctx, iamdomain.KVBucketAccounts)
	require.ErrorIs(t, err, jetstream.ErrBucketNotFound, "the reader created the accounts bucket")

	kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: iamdomain.KVBucketAccounts})
	require.NoError(t, err)
	data, err := json.Marshal(iamdomain.Account{AccountID: "000000000002", AccountName: "tenant-a", Status: iamdomain.AccountStatusActive})
	require.NoError(t, err)
	_, err = kv.Put(ctx, "000000000002", data)
	require.NoError(t, err)
	_, err = kv.Put(ctx, "000000000003", []byte("{not json"))
	require.NoError(t, err)

	a, err := NewKVAccounts(ctx, js)
	require.NoError(t, err)
	got, err := a.GetAccount("000000000002")
	require.NoError(t, err)
	assert.Equal(t, "tenant-a", got.AccountName)
	assert.Equal(t, iamdomain.AccountStatusActive, got.Status)
	_, err = a.GetAccount("000000000004")
	assert.ErrorContains(t, err, "has no record of account 000000000004")
	_, err = a.GetAccount("000000000003")
	assert.ErrorContains(t, err, "cannot be read")
	keys, err := kv.Keys(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"000000000002", "000000000003"}, keys, "the reader wrote to the accounts bucket")
}

// newFileVolume creates a volume on the file backend rooted at root,
// optionally as a clone of snapshotID, and writes one block.
func newFileVolume(t *testing.T, root, name, snapshotID string, key *masterkey.Key) *viperblock.VB {
	t.Helper()
	vb, err := viperblock.New(&viperblock.VB{
		VolumeName:        name,
		VolumeSize:        8 << 20,
		BaseDir:           filepath.Join(root, "local"),
		WALSyncInterval:   -1,
		Cache:             viperblock.Cache{Config: viperblock.CacheConfig{Size: 0}},
		MasterKey:         key,
		EncryptionEnabled: key != nil,
	}, "file", file.FileConfig{VolumeName: name, VolumeSize: 8 << 20, BaseDir: root})
	require.NoError(t, err)
	t.Cleanup(vb.Detach)
	require.NoError(t, vb.Backend.Init())
	require.NoError(t, vb.OpenWAL(&vb.WAL, fmt.Sprintf("%s/%s/wal/chunks/wal.%08d.bin", vb.WAL.BaseDir, name, 0)))
	require.NoError(t, vb.OpenWAL(&vb.BlockToObjectWAL, fmt.Sprintf("%s/%s/wal/blocks/blocks.%08d.bin", vb.BlockToObjectWAL.BaseDir, name, 0)))
	if snapshotID != "" {
		require.NoError(t, vb.OpenFromSnapshot(snapshotID))
	}
	block := make([]byte, vb.BlockSize)
	_, err = rand.Read(block)
	require.NoError(t, err)
	require.NoError(t, vb.Write(0, block))
	require.NoError(t, vb.Flush())
	require.NoError(t, vb.WriteWALToChunk(true))
	require.NoError(t, vb.SaveState())
	return vb
}

// Verifies: Q-66.
func TestViperblockChain_FollowsSnapshotsAndInheritedLayers(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%v", encrypted), func(t *testing.T) {
			var key *masterkey.Key
			if encrypted {
				raw := make([]byte, 32)
				_, err := rand.Read(raw)
				require.NoError(t, err)
				key, err = masterkey.New(raw)
				require.NoError(t, err)
			}
			root := t.TempDir()
			ctx := context.Background()

			base := newFileVolume(t, root, "vol-a", "", key)
			_, err := base.CreateSnapshot("snap-a")
			require.NoError(t, err)
			clone := newFileVolume(t, root, "vol-b", "snap-a", key)
			_, err = clone.CreateSnapshot("snap-b")
			require.NoError(t, err)

			chain := &ViperblockChain{
				Backend:   func(prefix string) (string, any) { return "file", file.FileConfig{VolumeName: prefix, BaseDir: root} },
				MasterKey: key,
			}
			snap, err := chain.VolumeSnapshot(ctx, "vol-b")
			require.NoError(t, err)
			assert.Equal(t, "snap-a", snap)
			snap, err = chain.VolumeSnapshot(ctx, "vol-a")
			require.NoError(t, err)
			assert.Empty(t, snap)

			sources, err := chain.SnapshotSources(ctx, "snap-a")
			require.NoError(t, err)
			assert.Equal(t, []string{"vol-a"}, sources)
			sources, err = chain.SnapshotSources(ctx, "snap-b")
			require.NoError(t, err)
			assert.Equal(t, []string{"vol-b", "vol-a"}, sources)

			_, err = chain.VolumeSnapshot(ctx, "vol-missing")
			assert.Error(t, err)
		})
	}
}

// Verifies: Q-41.
func TestViperblockChain_ReadsTheNewestHeadSet(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	chain := &ViperblockChain{
		Backend: func(prefix string) (string, any) { return "file", file.FileConfig{VolumeName: prefix, BaseDir: root} },
	}

	newFileVolume(t, root, "vol-v1", "", nil)
	_, _, err := chain.NewestHead(ctx, "vol-v1")
	require.ErrorIs(t, err, ErrNoMapHead, "a format-1 volume has no map head")

	vb, err := viperblock.New(&viperblock.VB{
		VolumeName:      "vol-a",
		VolumeSize:      8 << 20,
		BaseDir:         filepath.Join(root, "local"),
		WALSyncInterval: -1,
		Cache:           viperblock.Cache{Config: viperblock.CacheConfig{Size: 0}},
		LeaseEpoch:      5,
	}, "file", file.FileConfig{VolumeName: "vol-a", VolumeSize: 8 << 20, BaseDir: root})
	require.NoError(t, err)
	t.Cleanup(vb.Detach)
	require.NoError(t, vb.Backend.Init())
	require.NoError(t, vb.InitMapDeltaCtx(ctx, true))
	require.NoError(t, vb.SaveState())
	require.NoError(t, vb.OpenWAL(&vb.WAL, fmt.Sprintf("%s/vol-a/wal/chunks/wal.%08d.bin", vb.WAL.BaseDir, 0)))
	require.NoError(t, vb.OpenWAL(&vb.BlockToObjectWAL, fmt.Sprintf("%s/vol-a/wal/blocks/blocks.%08d.bin", vb.BlockToObjectWAL.BaseDir, 0)))
	for block := range uint64(2) {
		data := make([]byte, vb.BlockSize)
		_, err = rand.Read(data)
		require.NoError(t, err)
		require.NoError(t, vb.Write(block, data))
		require.NoError(t, vb.DrainToBackendCtx(ctx))
	}

	headKey, head, err := chain.NewestHead(ctx, "vol-a")
	require.NoError(t, err)
	mapKeys, err := chain.MapObjects("vol-a", headKey, head)
	require.NoError(t, err)
	objects := make([][]byte, 0, len(mapKeys))
	for _, k := range mapKeys {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(k)))
		require.NoError(t, err, "the head names %s", k)
		objects = append(objects, data)
	}
	chunks, err := chain.MapChunks("vol-a", headKey, head, objects)
	require.NoError(t, err)
	require.Len(t, chunks, 2, "one chunk for each drained block")
	for _, k := range chunks {
		assert.FileExists(t, filepath.Join(root, filepath.FromSlash(k)))
	}
}
