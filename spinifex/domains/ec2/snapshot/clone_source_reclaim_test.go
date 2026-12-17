package snapshot_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/volume"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	cloneIntentKeys = "/clone-intents/"
	tenant          = "000000000001"
)

var errStoreFault = errors.New("synthetic object store fault")

// faultStore fails deletes and listings whose key or prefix holds a set
// substring, while every other request reaches the memory store.
type faultStore struct {
	*objectstore.MemoryObjectStore

	mu         sync.Mutex
	failDelete string
	failList   string
}

func (s *faultStore) set(failDelete, failList string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failDelete, s.failList = failDelete, failList
}

func (s *faultStore) fails(key string, pick func() string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub := pick()
	return sub != "" && strings.Contains(key, sub)
}

func (s *faultStore) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error) {
	if s.fails(aws.StringValue(in.Key), func() string { return s.failDelete }) {
		return nil, errStoreFault
	}
	return s.MemoryObjectStore.DeleteObject(ctx, in)
}

func (s *faultStore) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	if s.fails(aws.StringValue(in.Prefix), func() string { return s.failList }) {
		return nil, errStoreFault
	}
	return s.MemoryObjectStore.ListObjectsV2(ctx, in)
}

// volumes opens a volume service with a snapshot index, so DeleteVolume and
// the reclaim reaper can fence the volume.
func (f *sourceFixture) volumes(t *testing.T) *volume.VolumeServiceImpl {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	kv, err := testutil.NewJetStream(t, nc).CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "spinifex-volume-snapshots"})
	require.NoError(t, err)
	svc := volume.NewVolumeServiceImplWithStore(f.cfg, f.store, nil, kv)
	svc.SetEBSProvider(f.provider)
	return svc
}

func cloneWeights(t *testing.T, vols *volume.VolumeServiceImpl, source string) (string, error) {
	t.Helper()
	var acked string
	_, err := vols.CreateWeightsCloneAcknowledged(t.Context(), &ec2.CreateVolumeInput{
		AvailabilityZone: aws.String(cloneSourceAZ), SnapshotId: aws.String(source),
	}, platform, "bedrock-endpoint/test@1#model", func(_ context.Context, id string) error { acked = id; return nil })
	return acked, err
}

func deleteVolume(t *testing.T, vols *volume.VolumeServiceImpl, volumeID string) {
	t.Helper()
	_, err := vols.DeleteVolume(t.Context(), &ec2.DeleteVolumeInput{VolumeId: aws.String(volumeID)}, platform)
	require.NoError(t, err)
}

func requireInUse(t *testing.T, err error, msg string) {
	t.Helper()
	require.Error(t, err, msg)
	assert.Equal(t, awserrors.ErrorInvalidSnapshotInUse, awserrors.ValidErrorCodeFromError(err), msg)
}

func requireDeleted(t *testing.T, f *sourceFixture, snapshotID string) {
	t.Helper()
	assert.Equal(t, []string{snapshotID}, f.provider.deleted(), "one provider delete of the snapshot")
	_, err := f.meta().GetSnapshot(t.Context(), platform, snapshotID)
	assert.True(t, ebsmetadata.IsAbsent(err), "the snapshot document is gone: %v", err)
}

// An intent left beside a confirmed volume does not hold the source by itself:
// the volume document answers while it is live, and a deleting one does not.
func TestDeleteSnapshot_CloneIntentBesideConfirmedVolume(t *testing.T) {
	t.Parallel()
	f := newSourceFixture()
	source := f.platformSnapshot(t, "vol-weights-src")
	vols := f.volumes(t)

	f.store.set(cloneIntentKeys, "")
	id, err := cloneWeights(t, vols, source)
	require.NoError(t, err, "a failed intent removal does not fail a confirmed clone")
	f.store.set("", "")
	_, err = f.meta().GetCloneIntent(t.Context(), platform, id)
	require.NoError(t, err, "fixture: the intent is left beside the volume")

	err = deleteAsPlatform(t, f.snapshots(), source)
	requireInUse(t, err, "the confirmed clone holds the source")
	assert.Contains(t, err.Error(), id, "the live volume document names the dependant")

	deleteVolume(t, vols, id)
	require.NoError(t, deleteAsPlatform(t, f.snapshots(), source))
	requireDeleted(t, f, source)
}

// A confirmed clone whose intent removal failed holds its source until the
// reclaim reaper has torn it down and removed the intent with its record.
func TestDeleteSnapshot_ReclaimClearsLeftCloneIntent(t *testing.T) {
	t.Parallel()
	f := newSourceFixture()
	source := f.platformSnapshot(t, "vol-weights-src")
	vols := f.volumes(t)

	f.store.set(cloneIntentKeys, "")
	id, err := cloneWeights(t, vols, source)
	require.NoError(t, err)
	deleteVolume(t, vols, id)

	reaper := vols.NewVolumeReclaimReaper()
	reclaimed, err := reaper.Sweep(t.Context())
	require.NoError(t, err)
	assert.Zero(t, reclaimed, "a failed intent removal keeps the volume record")
	doc, err := f.meta().GetVolume(t.Context(), platform, id)
	require.NoError(t, err, "the volume record stays for the next sweep")
	assert.Equal(t, "deleting", doc.State)
	_, err = f.meta().GetCloneIntent(t.Context(), platform, id)
	require.NoError(t, err, "the intent stays while its removal fails")

	f.store.set("", "")
	reclaimed, err = reaper.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, reclaimed)
	_, err = f.meta().GetCloneIntent(t.Context(), platform, id)
	assert.True(t, ebsmetadata.IsAbsent(err), "reclaim removed the intent: %v", err)
	_, err = f.meta().GetVolume(t.Context(), platform, id)
	assert.True(t, ebsmetadata.IsAbsent(err), "reclaim removed the volume record: %v", err)

	require.NoError(t, deleteAsPlatform(t, f.snapshots(), source))
	requireDeleted(t, f, source)
}

// A clone intent or intent listing that cannot be read refuses every platform
// snapshot delete and sends nothing to the provider.
func TestDeleteSnapshot_UnreadableCloneIntentRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fault func(t *testing.T, f *sourceFixture)
	}{
		{name: "corrupt intent", fault: func(t *testing.T, f *sourceFixture) {
			key, err := ebsmetadata.CloneIntentKey(platform, "vol-corrupt")
			require.NoError(t, err)
			_, err = f.store.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: aws.String(cloneSourceBucket), Key: aws.String(key), Body: strings.NewReader("{not json"),
			})
			require.NoError(t, err)
		}},
		{name: "intent without snapshot", fault: func(t *testing.T, f *sourceFixture) {
			require.NoError(t, f.meta().CreateCloneIntent(t.Context(), ebsmetadata.CloneIntent{AccountID: platform, VolumeID: "vol-blank"}))
		}},
		{name: "listing fails", fault: func(_ *testing.T, f *sourceFixture) { f.store.set("", cloneIntentKeys) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSourceFixture()
			unrelated := f.platformSnapshot(t, "vol-unrelated-src")
			tc.fault(t, f)

			err := deleteAsPlatform(t, f.snapshots(), unrelated)
			require.Error(t, err)
			assert.Equal(t, awserrors.ErrorServerInternal, awserrors.ValidErrorCodeFromError(err))
			assert.Empty(t, f.provider.deleted(), "no provider snapshot delete")
			_, err = f.meta().GetSnapshot(t.Context(), platform, unrelated)
			assert.NoError(t, err, "the snapshot document is retained")
		})
	}
}

// Only platform deletes read clone intents: a tenant snapshot stays deletable
// beside an unreadable platform intent listing.
func TestDeleteSnapshot_TenantDeleteIgnoresCloneIntents(t *testing.T) {
	t.Parallel()
	f := newSourceFixture()
	ctx := t.Context()
	require.NoError(t, f.meta().CreateVolume(ctx, ebsmetadata.Volume{
		VolumeID: "vol-tenant", TenantID: tenant, CapacityGiB: 8, AvailabilityZone: cloneSourceAZ, State: "available",
	}))
	_, err := f.inner.CreateVolume(ctx, ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-tenant", AvailabilityZone: cloneSourceAZ,
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 8 << 30},
	})
	require.NoError(t, err)
	snapSvc := f.snapshots()
	snap, err := snapSvc.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-tenant")}, tenant)
	require.NoError(t, err)
	f.store.set("", cloneIntentKeys)

	_, err = snapSvc.DeleteSnapshot(ctx, &ec2.DeleteSnapshotInput{SnapshotId: snap.SnapshotId}, tenant)
	require.NoError(t, err)
	assert.Equal(t, []string{aws.StringValue(snap.SnapshotId)}, f.provider.deleted())
}

// An ordinary CreateVolume clone writes no intent: its document holds the
// source, and once it is reclaimed the source is deletable.
func TestDeleteSnapshot_OrdinaryCloneUnaffected(t *testing.T) {
	t.Parallel()
	f := newSourceFixture()
	source := f.platformSnapshot(t, "vol-weights-src")
	vols := f.volumes(t)

	got, err := vols.CreateVolume(t.Context(), &ec2.CreateVolumeInput{
		AvailabilityZone: aws.String(cloneSourceAZ), SnapshotId: aws.String(source),
	}, platform)
	require.NoError(t, err)
	id := aws.StringValue(got.VolumeId)
	intents, unreadable, err := f.meta().ListCloneIntentsPartial(t.Context(), platform)
	require.NoError(t, err)
	assert.Empty(t, intents, "an ordinary clone writes no intent")
	assert.Empty(t, unreadable)

	err = deleteAsPlatform(t, f.snapshots(), source)
	requireInUse(t, err, "the ordinary clone holds the source")
	assert.Contains(t, err.Error(), id)

	deleteVolume(t, vols, id)
	reclaimed, err := vols.NewVolumeReclaimReaper().Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, reclaimed)
	require.NoError(t, deleteAsPlatform(t, f.snapshots(), source))
	requireDeleted(t, f, source)
}
