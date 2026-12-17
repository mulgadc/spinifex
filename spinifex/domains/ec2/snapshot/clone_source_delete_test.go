package snapshot_test

import (
	"context"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/snapshot"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/volume"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs/hostile"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	cloneSourceAZ     = "ap-southeast-2a"
	cloneSourceBucket = "test-bucket"
)

var platform = awsidentifiers.GlobalAccountID

// deleteCounter records every provider snapshot delete before passing it on.
type deleteCounter struct {
	ebsprovider.EBSProvider

	mu      sync.Mutex
	deletes []string
}

func (d *deleteCounter) DeleteSnapshot(ctx context.Context, req ebsprovider.DeleteSnapshotRequest) error {
	d.mu.Lock()
	d.deletes = append(d.deletes, req.SnapshotID)
	d.mu.Unlock()
	return d.EBSProvider.DeleteSnapshot(ctx, req)
}

func (d *deleteCounter) deleted() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.deletes...)
}

type sourceFixture struct {
	cfg      *config.Config
	store    *faultStore
	inner    *ebsprovider.MemoryProvider
	provider *deleteCounter
}

func newSourceFixture() *sourceFixture {
	inner := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{VolumeEnumeration: true})
	return &sourceFixture{
		cfg:      &config.Config{AZ: cloneSourceAZ, Predastore: config.PredastoreConfig{Bucket: cloneSourceBucket}},
		store:    &faultStore{MemoryObjectStore: objectstore.NewMemoryObjectStore()},
		inner:    inner,
		provider: &deleteCounter{EBSProvider: inner},
	}
}

func (f *sourceFixture) snapshots() *snapshot.SnapshotServiceImpl {
	svc := snapshot.NewSnapshotServiceImplWithStore(f.cfg, f.store, nil)
	svc.SetEBSProvider(f.provider)
	return svc
}

func (f *sourceFixture) meta() *ebsmetadata.Store {
	return ebsmetadata.NewStore(f.store, cloneSourceBucket)
}

// platformSnapshot snapshots a new platform volume and returns its ID.
func (f *sourceFixture) platformSnapshot(t *testing.T, volumeID string) string {
	t.Helper()
	ctx := t.Context()
	_, err := f.inner.CreateVolume(ctx, ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, AvailabilityZone: cloneSourceAZ,
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 8 << 30},
	})
	require.NoError(t, err)
	require.NoError(t, f.meta().CreateVolume(ctx, ebsmetadata.Volume{
		VolumeID: volumeID, TenantID: platform, CapacityGiB: 8, AvailabilityZone: cloneSourceAZ, State: "available",
	}))
	snap, err := f.snapshots().CreateSnapshot(ctx, &ec2.CreateSnapshotInput{VolumeId: aws.String(volumeID)}, platform)
	require.NoError(t, err)
	return aws.StringValue(snap.SnapshotId)
}

func deleteAsPlatform(t *testing.T, svc *snapshot.SnapshotServiceImpl, snapshotID string) error {
	t.Helper()
	_, err := svc.DeleteSnapshot(t.Context(), &ec2.DeleteSnapshotInput{SnapshotId: aws.String(snapshotID)}, platform)
	return err
}

// A weights clone lost after allocation leaves only its clone intent naming the
// source snapshot, so deleting that source is refused and deletes nothing.
// Verifies: ADR-0003:S7.
func TestS7_DeleteSnapshotRefusesUncertainCloneSource(t *testing.T) {
	t.Parallel()
	f := newSourceFixture()
	source := f.platformSnapshot(t, "vol-weights-src")

	vols := volume.NewVolumeServiceImplWithStore(f.cfg, f.store, nil)
	vols.SetEBSProvider(hostile.New(f.provider, hostile.Config{Seed: 1, ErrorAfterWorkRate: 1}))
	var acked string
	_, err := vols.CreateWeightsCloneAcknowledged(t.Context(), &ec2.CreateVolumeInput{
		AvailabilityZone: aws.String(cloneSourceAZ), SnapshotId: aws.String(source),
	}, platform, "bedrock-endpoint/test@1#model", func(_ context.Context, id string) error { acked = id; return nil })
	require.ErrorIs(t, err, volume.ErrWeightsCloneUncertain, "fixture: the clone outcome is uncertain")
	require.NotEmpty(t, acked)

	intent, err := f.meta().GetCloneIntent(t.Context(), platform, acked)
	require.NoError(t, err, "fixture: the accepted clone intent is durable")
	assert.Equal(t, source, intent.SnapshotID, "the intent names the source snapshot")
	_, err = f.meta().GetVolume(t.Context(), platform, acked)
	assert.True(t, ebsmetadata.IsAbsent(err), "no ordinary volume document exists: %v", err)

	err = deleteAsPlatform(t, f.snapshots(), source)
	if assert.Error(t, err, "ADR-0003:S7: the source of an uncertain clone is in use") {
		assert.Equal(t, awserrors.ErrorInvalidSnapshotInUse, awserrors.ValidErrorCodeFromError(err))
	}
	assert.Empty(t, f.provider.deleted(), "ADR-0003:S7: no provider snapshot delete")
	kept, err := f.meta().GetSnapshot(t.Context(), platform, source)
	if assert.NoError(t, err, "ADR-0003:S7: the source metadata is retained") {
		assert.Equal(t, source, kept.SnapshotID)
	}
}

// An unrelated platform snapshot stays deletable beside an uncertain clone.
func TestDeleteSnapshot_UnrelatedSnapshotDeletableBesideUncertainClone(t *testing.T) {
	t.Parallel()
	f := newSourceFixture()
	source := f.platformSnapshot(t, "vol-weights-src")
	unrelated := f.platformSnapshot(t, "vol-unrelated-src")

	vols := volume.NewVolumeServiceImplWithStore(f.cfg, f.store, nil)
	vols.SetEBSProvider(hostile.New(f.provider, hostile.Config{Seed: 1, ErrorAfterWorkRate: 1}))
	_, err := vols.CreateWeightsCloneAcknowledged(t.Context(), &ec2.CreateVolumeInput{
		AvailabilityZone: aws.String(cloneSourceAZ), SnapshotId: aws.String(source),
	}, platform, "bedrock-endpoint/test@1#model", func(context.Context, string) error { return nil })
	require.ErrorIs(t, err, volume.ErrWeightsCloneUncertain)

	require.NoError(t, deleteAsPlatform(t, f.snapshots(), unrelated))
	assert.Equal(t, []string{unrelated}, f.provider.deleted())
	_, err = f.meta().GetSnapshot(t.Context(), platform, unrelated)
	assert.True(t, ebsmetadata.IsAbsent(err) || objectstore.IsNoSuchKeyError(err), "the unrelated snapshot document is gone: %v", err)
}
