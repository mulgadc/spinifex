package viperblock

//test:in-package — the cases seed and read the unexported dirty and lease stores.

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// detachedOp runs one detached operation on node-3.
type detachedOp struct {
	name     string
	snapshot bool
	run      func(t *testing.T, c detachedOpCluster, volumeID string) error
}

var detachedOps = []detachedOp{
	{
		name: "CreateSnapshot",
		run: func(t *testing.T, c detachedOpCluster, volumeID string) error {
			_, err := c.third.CreateSnapshot(t.Context(), ebsprovider.CreateSnapshotRequest{
				Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, SnapshotID: "snap-" + volumeID,
			})
			return err
		},
	},
	{
		name: "ExpandVolume",
		run: func(t *testing.T, c detachedOpCluster, volumeID string) error {
			_, err := c.third.ExpandVolume(t.Context(), ebsprovider.ExpandVolumeRequest{
				Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID,
				CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 2 << 30},
			})
			return err
		},
	},
	{
		name:     "CopySnapshot",
		snapshot: true,
		run: func(t *testing.T, c detachedOpCluster, volumeID string) error {
			_, err := c.third.CopySnapshot(t.Context(), ebsprovider.CopySnapshotRequest{
				Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID,
				SourceSnapshotID: "snap-src-" + volumeID, DestinationSnapshotID: "snap-dst-" + volumeID,
			})
			return err
		},
	},
}

// detachedVolume creates volumeID and, for a copy, its source snapshot. The
// cluster serves both, so node-3 has not touched the volume.
func (c detachedOpCluster) detachedVolume(t *testing.T, volumeID string, snapshot bool) {
	t.Helper()
	_, err := c.cluster.CreateVolume(t.Context(), ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID,
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 1 << 30},
	})
	require.NoError(t, err)
	if snapshot {
		_, err = c.cluster.CreateSnapshot(t.Context(), ebsprovider.CreateSnapshotRequest{
			Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, SnapshotID: "snap-src-" + volumeID,
		})
		require.NoError(t, err)
	}
}

// marker returns the KV entry of volumeID's dirty marker, or nil if none.
func (c detachedOpCluster) marker(t *testing.T, volumeID string) jetstream.KeyValueEntry {
	t.Helper()
	entry, err := c.node3.dirty.kv.Get(t.Context(), volumeID)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil
	}
	require.NoError(t, err)
	return entry
}

// A detached operation writes no guest blocks, so it must not replace a marker
// it finds: one naming its own node may be a fenced guest's or a concurrent
// publish's, and one naming a node that is gone is for the next mount to report.
func TestDetachedVolumeOperation_LeavesAMarkerItFindsUnchanged(t *testing.T) {
	t.Parallel()

	c := newDetachedOpCluster(t)
	prefix := runPrefix()
	ghost, err := newVolumeDirty(t.Context(), c.nc, "node-9")
	require.NoError(t, err)

	for i, op := range detachedOps {
		t.Run(op.name+"/this node at the lease generation", func(t *testing.T) {
			t.Parallel()
			volumeID := prefix + "vol-keepown" + string(rune('a'+i))
			c.detachedVolume(t, volumeID, op.snapshot)

			lease, err := c.node3.acquireVolumeLease(t.Context(), volumeID)
			require.NoError(t, err)
			before := c.marker(t, volumeID)
			require.NotNil(t, before, "the lease on node-3 writes its marker")

			require.NoError(t, op.run(t, c, volumeID))

			after := c.marker(t, volumeID)
			require.NotNil(t, after, "%s deleted the marker of an open on its own node", op.name)
			assert.Equal(t, before.Revision(), after.Revision(), "%s rewrote the marker of an open on its own node", op.name)

			c.node3.clearVolumeDirty(t.Context(), volumeID, lease.generation)
			c.node3.releaseVolumeLease(t.Context(), lease)
		})

		t.Run(op.name+"/a node with no heartbeat", func(t *testing.T) {
			t.Parallel()
			volumeID := prefix + "vol-keepgone" + string(rune('a'+i))
			c.detachedVolume(t, volumeID, op.snapshot)
			require.NoError(t, ghost.mark(t.Context(), volumeID, 1, "seal volume: predastore unreachable"))
			before := c.marker(t, volumeID)
			c.heartbeat(t)

			require.NoError(t, op.run(t, c, volumeID), "node-9 is not live, so its marker does not refuse")

			after := c.marker(t, volumeID)
			require.NotNil(t, after, "%s deleted another node's marker", op.name)
			assert.Equal(t, before.Revision(), after.Revision(), "%s took over another node's marker", op.name)
		})

		t.Run(op.name+"/a live node", func(t *testing.T) {
			t.Parallel()
			volumeID := prefix + "vol-keeplive" + string(rune('a'+i))
			c.detachedVolume(t, volumeID, op.snapshot)
			owner, err := newVolumeDirty(t.Context(), c.nc, "node-1")
			require.NoError(t, err)
			require.NoError(t, owner.mark(t.Context(), volumeID, 1, "seal volume: predastore unreachable"))
			before := c.marker(t, volumeID)
			c.heartbeat(t)

			require.Error(t, op.run(t, c, volumeID), "node-1 is live and holds unsealed writes")

			after := c.marker(t, volumeID)
			require.NotNil(t, after)
			assert.Equal(t, before.Revision(), after.Revision(), "a refused %s changed the marker", op.name)
		})
	}
}

// A repeated CreateSnapshot is answered from the stored snapshot before any
// engine opens, and that exit must leave no marker either.
func TestDetachedSnapshot_AStoredSnapshotReplayLeavesNoMarker(t *testing.T) {
	t.Parallel()

	c := newDetachedOpCluster(t)
	volumeID := runPrefix() + "vol-replay"
	snapshotID := "snap-src-" + volumeID
	c.attachedThenDetached(t, volumeID, snapshotID)
	require.Nil(t, c.marker(t, volumeID), "a clean unpublish leaves no marker")

	snap, err := c.third.CreateSnapshot(t.Context(), ebsprovider.CreateSnapshotRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, SnapshotID: snapshotID,
	})
	require.NoError(t, err)
	require.Equal(t, snapshotID, snap.ID)

	assert.Nil(t, c.marker(t, volumeID), "a stored-snapshot replay wrote a marker")
}

// A publish on the serving node while a detached expand holds its engine shares
// the expand's lease generation. Its marker must outlive the expand.
func TestDetachedExpand_APublishDuringTheExpandKeepsItsMarker(t *testing.T) {
	t.Parallel()

	held := make(chan string, 1)
	resume := make(chan struct{})
	c := newDetachedOpCluster(t, func(node *Config) {
		node.expandOpen = func(volumeID string) {
			held <- volumeID
			<-resume
		}
	})
	volumeID := runPrefix() + "vol-expandpublish"
	c.detachedVolume(t, volumeID, false)

	expanded := make(chan error, 1)
	go func() {
		_, err := c.third.ExpandVolume(t.Context(), ebsprovider.ExpandVolumeRequest{
			Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID,
			CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 2 << 30},
		})
		expanded <- err
	}()
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(resume) }) })
	select {
	case got := <-held:
		require.Equal(t, volumeID, got)
	case err := <-expanded:
		t.Fatalf("the expand returned before it held its engine: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("the expand never held its engine")
	}
	_, err := c.third.PublishVolume(t.Context(), ebsprovider.PublishVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, NodeID: "node-3",
	})
	release.Do(func() { close(resume) })
	require.NoError(t, err, "the publish during the expand")
	require.NoError(t, <-expanded)

	entry := c.marker(t, volumeID)
	require.NotNil(t, entry, "the expand deleted the marker of the publish it overlapped")

	_, err = c.third.UnpublishVolume(t.Context(), ebsprovider.UnpublishVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, NodeID: "node-3",
	})
	require.NoError(t, err)
	assert.Nil(t, c.marker(t, volumeID), "the publish's own seal clears its marker")
}

// An attach sent on the expand's reply must not meet the expand's lease, so the
// lease is gone before the reply is.
func TestDetachedExpand_ReleasesTheLeaseBeforeItReplies(t *testing.T) {
	t.Parallel()

	c := newDetachedOpCluster(t)
	volumeID := runPrefix() + "vol-expandrelease"
	c.detachedVolume(t, volumeID, false)

	_, err := c.third.ExpandVolume(t.Context(), ebsprovider.ExpandVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID,
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 2 << 30},
	})
	require.NoError(t, err)

	_, err = c.node3.leases.kv.Get(t.Context(), volumeID)
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound, "the expand replied while it still held the lease")
}
