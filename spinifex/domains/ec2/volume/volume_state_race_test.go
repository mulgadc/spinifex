package volume

//test:in-package — the races are driven through the unexported metadata store,
// which is where the two writers meet.

import (
	"context"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// afterReadStore runs a hook once, after the next read of key and before that
// read is returned, so the reader acts on a document another writer has
// already replaced.
type afterReadStore struct {
	objectstore.ObjectStore

	mu   sync.Mutex
	key  string
	hook func()
}

var _ objectstore.ObjectStore = (*afterReadStore)(nil)

func (s *afterReadStore) armAfterRead(key string, hook func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.key, s.hook = key, hook
}

func (s *afterReadStore) GetObject(ctx context.Context, input *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	out, err := s.ObjectStore.GetObject(ctx, input)
	s.mu.Lock()
	hook := s.hook
	if hook != nil && aws.StringValue(input.Key) == s.key {
		s.hook = nil
	} else {
		hook = nil
	}
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return out, err
}

func newRaceVolumeService(t *testing.T) (*VolumeServiceImpl, *afterReadStore) {
	t.Helper()
	mem := objectstore.NewMemoryObjectStore()
	store := &afterReadStore{ObjectStore: mem}
	svc := newTestVolumeServiceWithStore("ap-southeast-2a", mem)
	svc.metadata = ebsmetadata.NewStore(store, svc.bucketName)
	svc.snapshotKV = setupTestVolumeKV(t)
	return svc, store
}

// Verifies: Q-65 ("an attached volume cannot be deleted"). An attach that
// lands between DeleteVolume's check and its write must win or refuse the
// delete; the delete must never clear the attachment and leave the volume to
// the reclaim reaper.
func TestQ65_DeleteDoesNotClearAnAttachmentMadeAfterItsCheck(t *testing.T) {
	svc, store := newRaceVolumeService(t)
	seedVolume(t, svc, "vol-raceattach001", "available", "")

	var attachErr error
	store.armAfterRead(metadataKey(t, "vol-raceattach001"), func() {
		attachErr = attachForTest(svc, testVolAccountID, "vol-raceattach001", "i-attacher0000001", "/dev/sdf")
	})

	_, deleteErr := svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-raceattach001")}, testVolAccountID)
	require.NoError(t, attachErr, "the attach ran first and was acknowledged")

	if assert.Errorf(t, deleteErr, "Q-65: DeleteVolume accepted a volume an acknowledged attach holds (service_impl.go DeleteVolume: the state check and the deleting write are not one compare-and-set)") {
		assert.True(t, awserrors.IsErrorCode(deleteErr, awserrors.ErrorVolumeInUse), "got %v", deleteErr)
	}

	meta, err := svc.GetVolumeMetadata(testVolAccountID, "vol-raceattach001")
	require.NoError(t, err)
	assert.Equalf(t, "in-use", meta.State, "Q-65: the delete overwrote the attachment (service_impl.go UpdateVolumeState: blind write)")
	assert.Equal(t, "i-attacher0000001", meta.AttachedInstance)

	reclaimed, err := svc.NewVolumeReclaimReaper().Sweep(context.Background())
	require.NoError(t, err)
	assert.Zerof(t, reclaimed, "ADR-0003:S7: the reclaim reaper deleted a volume an acknowledged attach holds (volume_reclaim_reaper.go Sweep: trusts a deleting state the race wrote)")
}

// Verifies: Q-65 ("accepted deletion retains a durable cleanup obligation").
// A terminate-time detach retried by the teardown reaper must not turn a
// deleting volume back into an available one.
func TestQ65_DetachOnTerminateKeepsTheDeleteObligation(t *testing.T) {
	svc, _ := newRaceVolumeService(t)
	seedVolume(t, svc, "vol-racedetach001", "available", "")

	_, err := svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-racedetach001")}, testVolAccountID)
	require.NoError(t, err)

	_ = svc.DetachVolumeOnTerminate(context.Background(), "vol-racedetach001", testVolAccountID, "i-anyinstance0001", ec2instance.OwedUnpublish{})

	meta, err := svc.GetVolumeMetadata(testVolAccountID, "vol-racedetach001")
	require.NoError(t, err)
	assert.Equalf(t, volumeStateDeleting, meta.State,
		"Q-65: a detach cancelled an accepted delete (service_impl.go DetachVolumeOnTerminate: writes available over deleting)")
}

// Verifies: Q-65. AWS refuses DetachVolume on a volume that is not in-use with
// IncorrectState; a forced detach of a deleting volume must not cancel the delete.
func TestQ65_ForceDetachRefusesADeletingVolume(t *testing.T) {
	svc, _ := newRaceVolumeService(t)
	seedVolume(t, svc, "vol-raceforce0001", "available", "")

	_, err := svc.DeleteVolume(context.Background(), &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-raceforce0001")}, testVolAccountID)
	require.NoError(t, err)

	_, err = svc.ForceDetachVolume(context.Background(), &ec2.DetachVolumeInput{
		VolumeId: aws.String("vol-raceforce0001"), Force: aws.Bool(true),
	}, testVolAccountID)
	require.Errorf(t, err, "Q-65: ForceDetachVolume accepted a deleting volume (service_impl.go ForceDetachVolume: no state check before the write)")
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorIncorrectState), "got %v", err)

	meta, err := svc.GetVolumeMetadata(testVolAccountID, "vol-raceforce0001")
	require.NoError(t, err)
	assert.Equal(t, volumeStateDeleting, meta.State)
}

// Verifies: Q-65 ("transitions are idempotent and truthful"). A terminate-time
// detach retried after the volume moved to another instance must not clear the
// newer attachment.
func TestQ65_DetachOnTerminateDoesNotClearANewerAttachment(t *testing.T) {
	svc, _ := newRaceVolumeService(t)
	seedVolume(t, svc, "vol-racenewer0001", "in-use", "i-newowner0000001")

	_ = svc.DetachVolumeOnTerminate(context.Background(), "vol-racenewer0001", testVolAccountID, "i-oldowner0000001", ec2instance.OwedUnpublish{InstanceID: "i-oldowner0000001"})

	meta, err := svc.GetVolumeMetadata(testVolAccountID, "vol-racenewer0001")
	require.NoError(t, err)
	assert.Equalf(t, "i-newowner0000001", meta.AttachedInstance,
		"Q-65: the old instance's detach cleared the new attachment (service_impl.go DetachVolumeOnTerminate: no check of the attached instance)")
	assert.Equal(t, "in-use", meta.State)
}

func (s *afterReadStore) PutObjectIf(ctx context.Context, input *s3.PutObjectInput, cond objectstore.WriteCondition) (*s3.PutObjectOutput, error) {
	return s.ObjectStore.(objectstore.ConditionalPutter).PutObjectIf(ctx, input, cond)
}
