package image_test

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ebsmetadata "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ec2instance "github.com/mulgadc/spinifex/spinifex/domains/ec2/instance"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	ebsprovider "github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newCopyImageServices wires the image service to the index-backed snapshot
// service, as the daemon does.
func newCopyImageServices(t *testing.T) storageServices {
	t.Helper()
	s := newStorageServices(t)
	s.images.SetSnapshotCreator(s.snapshots)
	s.images.SetImageClaims(s.snapshots)
	return s
}

func (s storageServices) copyImage(t *testing.T, sourceImageID, name string) (imageID, snapshotID string) {
	t.Helper()
	ctx := context.Background()
	out, err := s.images.CopyImage(ctx, &ec2.CopyImageInput{SourceImageId: aws.String(sourceImageID), Name: aws.String(name)}, ctAccountID)
	require.NoError(t, err)
	meta, err := s.images.GetAMIConfig(ctx, aws.StringValue(out.ImageId))
	require.NoError(t, err)
	return aws.StringValue(out.ImageId), meta.SnapshotID
}

func (s storageServices) retire(t *testing.T, imageID string) {
	t.Helper()
	ctx := context.Background()
	meta, err := s.images.GetAMIConfig(ctx, imageID)
	require.NoError(t, err)
	_, err = s.images.DeregisterImage(ctx, &ec2.DeregisterImageInput{ImageId: aws.String(imageID)}, ctAccountID)
	require.NoError(t, err)
	_, err = s.snapshots.DeleteSnapshot(ctx, &ec2.DeleteSnapshotInput{SnapshotId: aws.String(meta.SnapshotID)}, ctAccountID)
	require.NoError(t, err)
}

// Verifies: ADR-0003:S7. A copied AMI reads its source volume's blocks, so
// once the source AMI and snapshot are gone, terminating the source instance
// still keeps that volume; deleting the copy's own snapshot then releases it.
func TestS7_TerminateKeepsTheVolumeACopiedImageReads(t *testing.T) {
	s := newCopyImageServices(t)
	ctx := context.Background()

	s.seedVolume(t, "vol-copiedroot000")
	sourceID := s.createImage(t, "vol-copiedroot000", "s7-source")
	copyID, _ := s.copyImage(t, sourceID, "s7-copy")
	s.retire(t, sourceID)

	err := s.volumes.DeleteVolumeOnTerminate(ctx, "vol-copiedroot000", ctAccountID, "i-copiedroot0000", ec2instance.OwedUnpublish{})
	assert.Truef(t, awserrors.IsErrorCode(err, awserrors.ErrorVolumeInUse),
		"ADR-0003:S7: the terminate delete is refused while a copied image reads the volume, got %v", err)
	_, err = s.volumes.NewVolumeReclaimReaper().Sweep(ctx)
	require.NoError(t, err)
	_, err = s.provider.GetVolume(ctx, ebsprovider.GetVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-copiedroot000"})
	require.NoErrorf(t, err, "ADR-0003:S7: the provider keeps the blocks the copied image reads")

	s.retire(t, copyID)
	require.NoError(t, s.deleteVolume("vol-copiedroot000"), "the copy's DeleteSnapshot removes the copy's own reference")
}

// CopyImage of an image whose volume DeleteVolume has fenced is refused and
// leaves no snapshot behind.
func TestCopyImage_RefusedWhileItsSourceVolumeIsDeleting(t *testing.T) {
	s := newCopyImageServices(t)
	ctx := context.Background()

	s.seedVolume(t, "vol-fencedcopy000")
	sourceID := s.createImage(t, "vol-fencedcopy000", "fenced-source")
	_, err := s.refs.Put(ctx, "vol-fencedcopy000", []byte(`["`+ebsmetadata.SnapshotIndexDeleteFence+`"]`))
	require.NoError(t, err)

	_, err = s.images.CopyImage(ctx, &ec2.CopyImageInput{SourceImageId: aws.String(sourceID), Name: aws.String("fenced-copy")}, ctAccountID)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorIncorrectState), "got %v", err)
	snaps, err := s.snapshots.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{}, ctAccountID)
	require.NoError(t, err)
	assert.Len(t, snaps.Snapshots, 1, "only the source image's snapshot exists")
}
