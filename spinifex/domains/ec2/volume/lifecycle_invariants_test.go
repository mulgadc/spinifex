package volume

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testVolAccountID = "123456789012"

// recordingObjectStore records and optionally rejects object writes in tests.
type recordingObjectStore struct {
	objectstore.ObjectStore

	putKeys  []string
	putError map[string]error
}

var _ objectstore.ObjectStore = (*recordingObjectStore)(nil)

// PutObject records the destination before delegating the write.
func (s *recordingObjectStore) PutObject(ctx context.Context, input *s3.PutObjectInput) (*s3.PutObjectOutput, error) {
	key := aws.StringValue(input.Key)
	s.putKeys = append(s.putKeys, key)
	if err := s.putError[key]; err != nil {
		return nil, err
	}
	return s.ObjectStore.PutObject(ctx, input)
}

// seedVolume writes the control-plane document the service reads, and gives the
// provider the matching volume. CreateVolume cannot be used in unit tests — it
// needs the cluster's encryption key file.
func seedVolume(t *testing.T, svc *VolumeServiceImpl, volID, state, attachedInstance string) {
	t.Helper()
	seedTestProviderVolume(t, svc, volID, 8)
	require.NoError(t, svc.metadata.CreateVolume(context.Background(), ebsmetadata.Volume{
		VolumeID:         volID,
		TenantID:         testVolAccountID,
		CapacityGiB:      8,
		State:            state,
		AttachedInstance: attachedInstance,
		AvailabilityZone: "ap-southeast-2a",
		VolumeType:       "gp3",
	}))
}

// metadataKey is the object key the control-plane document for volumeID lives at.
func metadataKey(t *testing.T, volumeID string) string {
	t.Helper()
	key, err := ebsmetadata.VolumeKey(testVolAccountID, volumeID)
	require.NoError(t, err)
	return key
}

// TestRLC1_VolumeDeleteNotFoundOnAbsent enforces the Common Resource Lifecycle
// Contract rule #1 (AWS-faithful delete, per-service): the EC2 DeleteVolume API
// returns InvalidVolume.NotFound for an absent volume, not success. Idempotent
// convergence belongs to destroy orchestration, which tolerates NotFound via
// awserrors.IsNotFound; the public API stays AWS compatible. The attached /
// has-snapshots live-reference guards are unaffected.
func TestRLC1_VolumeDeleteNotFoundOnAbsent(t *testing.T) {
	svc := newTestVolumeService("ap-southeast-2a")

	_, err := svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{
		VolumeId: aws.String("vol-absent00000000"),
	}, "123456789012")

	require.Errorf(t, err, "DeleteVolume on an absent volume must return %s, not success (RLC rule #1 AWS-faithful delete): destroy orchestration tolerates NotFound, the API must not", awserrors.ErrorInvalidVolumeNotFound)
	assert.ErrorContains(t, err, awserrors.ErrorInvalidVolumeNotFound, "DeleteVolume on an absent volume must return the canonical InvalidVolume.NotFound (RLC rule #1)")
}

// TestRLC3_VolumeDeleteRequiresDetach enforces the Common Resource Lifecycle
// Contract rule #3 (live-reference guard): an attached volume is a live
// reference and must not be deleted out from under its instance — DeleteVolume
// returns VolumeInUse until it is detached.
func TestRLC3_VolumeDeleteRequiresDetach(t *testing.T) {
	store := objectstore.NewMemoryObjectStore()
	svc := newTestVolumeServiceWithStore("ap-southeast-2a", store)
	seedVolume(t, svc, "vol-attached00000", "in-use", "i-live0000000000")

	_, err := svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-attached00000")}, testVolAccountID)
	assert.ErrorContainsf(t, err, awserrors.ErrorVolumeInUse,
		"ADR-0003:S2 behaviour; historic PROP-LIFECYCLE-005 §2 mechanism: deleting an attached volume must return VolumeInUse (detach-before-delete, rule #3)")
}

// TestS2_VolumeDeleteRecordsTheObligationBeforeRemovingTheRecord enforces
// ADR-0003:S2's delete contract: "Delete first creates a durable obligation and
// prevents new dependants ... The active record is removed only when all
// required cleanup is durably complete."
//
// A delete that removes the record as part of the request cannot satisfy this,
// because the cleanup it depends on costs one round trip per object and so has
// no bound a request can carry. On prod a 100 GiB volume's delete overran its
// 30 s budget, the tenant was told it failed, and the teardown that had been
// started was left with no record accountable for it.
func TestS2_VolumeDeleteRecordsTheObligationBeforeRemovingTheRecord(t *testing.T) {
	store := objectstore.NewMemoryObjectStore()
	svc := newTestVolumeServiceWithStore("ap-southeast-2a", store)
	svc.snapshotKV = setupTestVolumeKV(t)
	seedVolume(t, svc, "vol-obligation000", "available", "")

	_, err := svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-obligation000")}, testVolAccountID)
	require.NoError(t, err)

	owed, err := svc.GetVolumeMetadata(testVolAccountID, "vol-obligation000")
	require.NoErrorf(t, err, "ADR-0003:S2: the active record must survive the request so the obligation stays readable (service_impl.go DeleteVolume: record the state, do not remove the document)")
	assert.Equalf(t, volumeStateDeleting, owed.State,
		"ADR-0003:S2: delete must first create a durable obligation (service_impl.go DeleteVolume: write State=%q before returning)", volumeStateDeleting)

	// The obligation is what callers see, so describe must report it rather than
	// the available state the volume no longer has. The attach refusal reads the
	// same field (runtime/daemon/daemon_handlers_volume.go: State != "available").
	described, err := svc.DescribeVolumes(context.Background(), &ec2.DescribeVolumesInput{
		VolumeIds: []*string{aws.String("vol-obligation000")},
	}, testVolAccountID)
	require.NoError(t, err)
	require.Len(t, described.Volumes, 1)
	assert.Equalf(t, volumeStateDeleting, aws.StringValue(described.Volumes[0].State),
		"ADR-0003:S2: a delete must prevent new dependants, and %q is the state every dependant path gates on", volumeStateDeleting)

	// A second delete adds nothing rather than racing the first teardown.
	_, err = svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-obligation000")}, testVolAccountID)
	require.NoErrorf(t, err, "ADR-0003:S2: the obligation is durable, so a repeated delete is answered from it (service_impl.go DeleteVolume: return early on State==%q)", volumeStateDeleting)

	reclaimed, err := svc.NewVolumeReclaimReaper().Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, reclaimed)
	_, err = svc.GetVolumeMetadata(testVolAccountID, "vol-obligation000")
	require.Errorf(t, err, "ADR-0003:S2: the active record is removed once cleanup is durably complete (volume_reclaim_reaper.go Sweep: delete the document last)")
}

// TestVolumeTagMirror_WritesOnlyControlPlaneDocument locks the single-writer
// invariant: tag mutations must never rewrite config.json or route an encrypted
// volume through the ebs.config keyholder queue.
func TestVolumeTagMirror_WritesOnlyControlPlaneDocument(t *testing.T) {
	memoryStore := objectstore.NewMemoryObjectStore()
	svc := newTestVolumeServiceWithStore("ap-southeast-2a", memoryStore)
	svc.natsConn = startTestNATS(t)
	volumeID := "vol-enc-tag-writer"
	seedEncryptedConfig(t, memoryStore, volumeID)
	seedVolumeDocument(t, memoryStore, ebsmetadata.Volume{
		VolumeID: volumeID, TenantID: testVolAccountID, CapacityGiB: 10, State: "available",
	})
	require.NoError(t, attachForTest(svc, testVolAccountID, volumeID, "i-live0000000000", "/dev/nbd0"))
	before := getStoredConfig(t, memoryStore, volumeID)
	store := &recordingObjectStore{ObjectStore: memoryStore}
	svc.store = store
	svc.metadata = ebsmetadata.NewStore(store, "test-bucket")

	var configRequests atomic.Int32
	sub, err := svc.natsConn.Subscribe("ebs.config", func(msg *nats.Msg) {
		configRequests.Add(1)
		_ = msg.Respond([]byte(`{"Success":true}`))
	})
	require.NoError(t, err)
	require.NoError(t, svc.natsConn.Flush())
	defer sub.Unsubscribe()

	require.NoError(t, svc.ApplyRecordTags(&ec2.CreateTagsInput{
		Resources: []*string{aws.String(volumeID)},
		Tags:      []*ec2.Tag{{Key: aws.String("owner"), Value: aws.String("control-plane")}},
	}, testVolAccountID))
	require.NoError(t, svc.RemoveRecordTags(&ec2.DeleteTagsInput{
		Resources: []*string{aws.String(volumeID)},
		Tags:      []*ec2.Tag{{Key: aws.String("owner"), Value: aws.String("control-plane")}},
	}, testVolAccountID))

	key := metadataKey(t, volumeID)
	assert.Equal(t, []string{key, key}, store.putKeys,
		"tag mutations must write only the control-plane document")
	assert.Equal(t, int32(0), configRequests.Load(),
		"tag mutations must never issue an ebs.config request")
	assert.Equal(t, before, getStoredConfig(t, memoryStore, volumeID),
		"tag mutations must leave the sealed config.json untouched")
}

// TestVolumeTagMirror_ReturnsDocumentWriteFailure prevents tag persistence
// errors from becoming false-successful CreateTags responses.
func TestVolumeTagMirror_ReturnsDocumentWriteFailure(t *testing.T) {
	memoryStore := objectstore.NewMemoryObjectStore()
	svc := newTestVolumeServiceWithStore("ap-southeast-2a", memoryStore)
	volumeID := "vol-tag-write-error"
	seedVolume(t, svc, volumeID, "in-use", "i-live0000000000")
	failing := &recordingObjectStore{
		ObjectStore: memoryStore,
		putError: map[string]error{
			metadataKey(t, volumeID): errors.New("tags store unavailable"),
		},
	}
	svc.store = failing
	svc.metadata = ebsmetadata.NewStore(failing, "test-bucket")

	err := svc.ApplyRecordTags(&ec2.CreateTagsInput{
		Resources: []*string{aws.String(volumeID)},
		Tags:      []*ec2.Tag{{Key: aws.String("owner"), Value: aws.String("control-plane")}},
	}, testVolAccountID)
	require.ErrorContains(t, err, "tags store unavailable")
}

// TestRLC5_VolumeGCMarksLeakedVolumeNeverDeletes exercises ADR-0003:S2 (behaviour; mechanism from historic PROP-LIFECYCLE-005 §3) — the one
// principled exception to the GC backstop's reap-actual−desired default. A
// volume left attached to a definitively-gone instance is data: the GC must
// MARK it orphaned + alarm and NEVER delete it. A future maintainer must not be
// able to "fix" this into destroying volume data.
func TestRLC5_VolumeGCMarksLeakedVolumeNeverDeletes(t *testing.T) {
	store := objectstore.NewMemoryObjectStore()
	svc := newTestVolumeServiceWithStore("ap-southeast-2a", store)
	seedVolume(t, svc, "vol-leaked0000000", "in-use", "i-gone0000000000")
	seedVolume(t, svc, "vol-live000000000", "in-use", "i-running00000000")
	require.NoError(t, svc.ApplyRecordTags(&ec2.CreateTagsInput{
		Resources: []*string{aws.String("vol-leaked0000000")},
		Tags:      []*ec2.Tag{{Key: aws.String("customer"), Value: aws.String("preserved")}},
	}, testVolAccountID))

	reaper := svc.NewVolumeLeakReaper(func() (map[string]bool, error) {
		return map[string]bool{"i-gone0000000000": true}, nil
	})

	marked, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, marked, "ADR-0003:S2 behaviour; historic PROP-LIFECYCLE-005 §3 mechanism: the GC must surface exactly the leaked volume")

	leaked, err := svc.GetVolumeMetadata(testVolAccountID, "vol-leaked0000000")
	require.NoErrorf(t, err, "ADR-0003:S2 behaviour; historic PROP-LIFECYCLE-005 §3 mechanism: the GC must NOT delete the leaked volume — it carries data; it may only mark + alarm")
	assert.NotEmpty(t, leaked.Tags[orphanTagKey],
		"ADR-0003:S2 behaviour; historic PROP-LIFECYCLE-005 §3 mechanism: a leaked volume must be marked orphaned")
	assert.Equal(t, "preserved", leaked.Tags["customer"],
		"orphan marking must preserve the volume's existing tags")

	// A volume attached to an instance NOT in the leaked set must be untouched —
	// node-local detection never false-marks another node's live-instance volume.
	live, err := svc.GetVolumeMetadata(testVolAccountID, "vol-live000000000")
	require.NoError(t, err)
	assert.Empty(t, live.Tags[orphanTagKey],
		"a volume on a live instance must never be marked orphaned")

	// Idempotent: a second sweep re-marks nothing and still deletes nothing.
	marked, err = reaper.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, marked, "an already-marked orphan must not be re-marked")
	_, err = svc.GetVolumeMetadata(testVolAccountID, "vol-leaked0000000")
	require.NoError(t, err, "ADR-0003:S2 behaviour; historic PROP-LIFECYCLE-005 §3 mechanism: the volume must still exist after repeated sweeps")
}

func (s *recordingObjectStore) PutObjectIf(ctx context.Context, input *s3.PutObjectInput, cond objectstore.WriteCondition) (*s3.PutObjectOutput, error) {
	key := aws.StringValue(input.Key)
	s.putKeys = append(s.putKeys, key)
	if err := s.putError[key]; err != nil {
		return nil, err
	}
	return s.ObjectStore.(objectstore.ConditionalPutter).PutObjectIf(ctx, input, cond)
}
