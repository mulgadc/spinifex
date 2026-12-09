package volume

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lateSnapshotKV records a snapshot of the volume just after the first
// lookup, as a CreateSnapshot whose reference lands between DeleteVolume's
// read and its compare-and-set would.
type lateSnapshotKV struct {
	jetstream.KeyValue

	gets int
}

func (k *lateSnapshotKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	entry, err := k.KeyValue.Get(ctx, key)
	k.gets++
	if k.gets == 1 {
		if _, perr := k.Put(ctx, key, []byte(`["snap-late"]`)); perr != nil {
			return nil, perr
		}
	}
	return entry, err
}

func fenceTestService(t *testing.T) (*VolumeServiceImpl, jetstream.KeyValue) {
	t.Helper()
	svc := newTestVolumeServiceWithStore("ap-southeast-2a", objectstore.NewMemoryObjectStore())
	kv := setupTestVolumeKV(t)
	svc.snapshotKV = kv
	return svc, kv
}

func providerHolds(t *testing.T, svc *VolumeServiceImpl, volumeID string) bool {
	t.Helper()
	_, err := svc.provider.GetVolume(context.Background(), ebsprovider.GetVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID})
	return err == nil
}

// requireDeleteWaitsForTheLateSnapshot checks a delete that a snapshot raced:
// the volume stays deleting while the snapshot names it, the reaper keeps the
// provider's data, and once the snapshot is gone a sweep reclaims the volume.
func requireDeleteWaitsForTheLateSnapshot(t *testing.T, svc *VolumeServiceImpl, kv jetstream.KeyValue, volumeID string) {
	t.Helper()
	meta, err := svc.GetVolumeMetadata(testVolAccountID, volumeID)
	require.NoError(t, err)
	assert.Equalf(t, volumeStateDeleting, meta.State, "ADR-0003:S2: a recorded delete is never reverted (service_impl.go DeleteVolume)")

	reclaimed, err := svc.NewVolumeReclaimReaper().Sweep(context.Background())
	require.NoError(t, err)
	assert.Zerof(t, reclaimed, "ADR-0003:S2: the reaper keeps a volume a snapshot names (volume_reclaim_reaper.go Sweep)")
	assert.True(t, providerHolds(t, svc, volumeID))

	_, err = kv.Put(context.Background(), volumeID, []byte(`[]`))
	require.NoError(t, err)
	reclaimed, err = svc.NewVolumeReclaimReaper().Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, reclaimed, "the volume is reclaimed once no snapshot names it")
	assert.False(t, providerHolds(t, svc, volumeID))
}

// Verifies: ADR-0003:S2. A snapshot recorded between DeleteVolume's index check
// and its fence: the delete is already recorded, so it answers success, as AWS
// does, and the volume waits for the snapshot.
func TestS2_DeleteVolumeWithASnapshotRecordedDuringTheDeleteWaitsForIt(t *testing.T) {
	svc, kv := fenceTestService(t)
	svc.snapshotKV = &lateSnapshotKV{KeyValue: kv}
	seedVolume(t, svc, "vol-racing0000000", "available", "")

	_, err := svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-racing0000000")}, testVolAccountID)
	require.NoError(t, err)
	requireDeleteWaitsForTheLateSnapshot(t, svc, kv, "vol-racing0000000")
}

// Verifies: ADR-0003:S2. The reclaim reaper never deletes a volume that a
// snapshot still names, whatever let the deleting state be written.
func TestS2_VolumeReclaimKeepsAVolumeWithSnapshots(t *testing.T) {
	svc, kv := fenceTestService(t)
	seedVolume(t, svc, "vol-pinned0000000", volumeStateDeleting, "")
	_, err := kv.Put(context.Background(), "vol-pinned0000000", []byte(`["snap-pinned"]`))
	require.NoError(t, err)

	reclaimed, err := svc.NewVolumeReclaimReaper().Sweep(context.Background())
	require.NoError(t, err)
	assert.Zerof(t, reclaimed, "ADR-0003:S2: volume_reclaim_reaper.go Sweep must skip a volume that has snapshots")
	_, err = svc.GetVolumeMetadata(testVolAccountID, "vol-pinned0000000")
	require.NoErrorf(t, err, "ADR-0003:S2: the record stays while a snapshot names the volume")
	assert.True(t, providerHolds(t, svc, "vol-pinned0000000"))
}

// Verifies: ADR-0003:S2. An accepted delete fences the volume's index key,
// and the reclaim reaper removes the fence once the volume is gone.
func TestS2_DeleteVolumeFencesAndReclaimUnfences(t *testing.T) {
	svc, kv := fenceTestService(t)
	seedVolume(t, svc, "vol-fenced0000000", "available", "")

	_, err := svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-fenced0000000")}, testVolAccountID)
	require.NoError(t, err)
	entry, err := kv.Get(context.Background(), "vol-fenced0000000")
	require.NoErrorf(t, err, "ADR-0003:S2: an accepted delete fences the index before it records the state")
	assert.JSONEq(t, `["`+ebsmetadata.SnapshotIndexDeleteFence+`"]`, string(entry.Value()))

	reclaimed, err := svc.NewVolumeReclaimReaper().Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, reclaimed)
	_, err = kv.Get(context.Background(), "vol-fenced0000000")
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound, "the fence goes with the volume")
}

// Verifies: ADR-0003:S2. A delete that crashed after its fence and before its
// state write is completed by a retry, and by termination, which delegates.
func TestS2_DeleteVolumeRetryAfterAFenceCompletes(t *testing.T) {
	svc, kv := fenceTestService(t)
	seedVolume(t, svc, "vol-residue000000", "available", "")
	_, err := kv.Put(context.Background(), "vol-residue000000", []byte(`["`+ebsmetadata.SnapshotIndexDeleteFence+`"]`))
	require.NoError(t, err)

	_, err = svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-residue000000")}, testVolAccountID)
	require.NoError(t, err)
	meta, err := svc.GetVolumeMetadata(testVolAccountID, "vol-residue000000")
	require.NoError(t, err)
	assert.Equal(t, volumeStateDeleting, meta.State)
}

// Verifies: ADR-0003:S2. Termination meets a delete whose fence is written
// but whose state is not: it completes that delete through DeleteVolume.
func TestS2_TerminateCompletesADeleteInProgress(t *testing.T) {
	svc, kv := fenceTestService(t)
	seedVolume(t, svc, "vol-terminate0000", "in-use", "i-terminating0000")
	_, err := kv.Put(context.Background(), "vol-terminate0000", []byte(`["`+ebsmetadata.SnapshotIndexDeleteFence+`"]`))
	require.NoError(t, err)

	require.NoError(t, svc.DeleteVolumeOnTerminate(context.Background(), "vol-terminate0000", testVolAccountID, "i-terminating0000", ec2instance.OwedUnpublish{}))
	meta, err := svc.GetVolumeMetadata(testVolAccountID, "vol-terminate0000")
	require.NoError(t, err)
	assert.Equal(t, volumeStateDeleting, meta.State)
}

// Verifies: ADR-0003:S2. The same race on an existing, empty index key: the
// fence's Update loses on revision, is read again, and finds the snapshot.
func TestS2_DeleteVolumeWithASnapshotRecordedOnAnExistingKeyWaitsForIt(t *testing.T) {
	svc, kv := fenceTestService(t)
	_, err := kv.Put(context.Background(), "vol-existing00000", []byte(`[]`))
	require.NoError(t, err)
	svc.snapshotKV = &lateSnapshotKV{KeyValue: kv}
	seedVolume(t, svc, "vol-existing00000", "available", "")

	_, err = svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-existing00000")}, testVolAccountID)
	require.NoErrorf(t, err, "ADR-0003:S2: a lost compare-and-set is read again, not an internal error")
	requireDeleteWaitsForTheLateSnapshot(t, svc, kv, "vol-existing00000")
}
