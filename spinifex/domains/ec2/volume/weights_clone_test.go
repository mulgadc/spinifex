package volume_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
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
	cloneAZ     = "ap-southeast-2a"
	cloneBucket = "test-bucket"
	cloneParent = "bedrock-endpoint/test@1#model"
)

var platform = awsidentifiers.GlobalAccountID

// faultyStore fails conditional writes whose key contains failKey and deletes
// whose key contains failDeleteKey.
type faultyStore struct {
	*objectstore.MemoryObjectStore

	failKey       string
	failDeleteKey string
	err           error
}

func (f *faultyStore) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error) {
	if f.failDeleteKey != "" && strings.Contains(aws.StringValue(in.Key), f.failDeleteKey) {
		return nil, f.err
	}
	return f.MemoryObjectStore.DeleteObject(ctx, in)
}

func (f *faultyStore) PutObjectIf(ctx context.Context, in *s3.PutObjectInput, cond objectstore.WriteCondition) (*s3.PutObjectOutput, error) {
	if f.failKey != "" && strings.Contains(aws.StringValue(in.Key), f.failKey) {
		return nil, f.err
	}
	return f.MemoryObjectStore.PutObjectIf(ctx, in, cond)
}

// resultProvider replaces each CreateVolume result after the inner provider ran.
type resultProvider struct {
	ebsprovider.EBSProvider

	mutate func(*ebsprovider.Volume) *ebsprovider.Volume
	handle string
}

func (p *resultProvider) CreateVolume(ctx context.Context, req ebsprovider.CreateVolumeRequest) (*ebsprovider.Volume, error) {
	created, err := p.EBSProvider.CreateVolume(ctx, req)
	if err != nil {
		return nil, err
	}
	p.handle = created.Handle
	return p.mutate(created), nil
}

type cloneFixture struct {
	cfg    *config.Config
	store  *faultyStore
	inner  *ebsprovider.MemoryProvider
	svc    *volume.VolumeServiceImpl
	mu     sync.Mutex
	acks   []string
	ackErr error
	// entries records what each provider CreateVolume call found on entry.
	entries []providerEntry
}

type providerEntry struct {
	volumeID string
	acked    bool
	intent   ebsmetadata.CloneIntent
	err      error
}

// observedProvider records each CreateVolume call before it reaches next.
type observedProvider struct {
	ebsprovider.EBSProvider

	f *cloneFixture
}

func (p *observedProvider) CreateVolume(ctx context.Context, req ebsprovider.CreateVolumeRequest) (*ebsprovider.Volume, error) {
	intent, err := p.f.meta().GetCloneIntent(ctx, platform, req.VolumeID)
	p.f.mu.Lock()
	p.f.entries = append(p.f.entries, providerEntry{
		volumeID: req.VolumeID, acked: slices.Contains(p.f.acks, req.VolumeID), intent: intent, err: err,
	})
	p.f.mu.Unlock()
	return p.EBSProvider.CreateVolume(ctx, req)
}

// newCloneFixture holds a completed snapshot of vol-origin, both in the
// provider and in the platform account's metadata.
func newCloneFixture(t *testing.T) *cloneFixture {
	t.Helper()
	f := &cloneFixture{
		cfg:   &config.Config{AZ: cloneAZ, Predastore: config.PredastoreConfig{Bucket: cloneBucket}},
		store: &faultyStore{MemoryObjectStore: objectstore.NewMemoryObjectStore()},
		inner: ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{VolumeEnumeration: true}),
	}
	ctx := t.Context()
	_, err := f.inner.CreateVolume(ctx, ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-origin", AvailabilityZone: cloneAZ,
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 8 << 30},
	})
	require.NoError(t, err)
	_, err = f.inner.CreateSnapshot(ctx, ebsprovider.CreateSnapshotRequest{
		Versioned: ebsprovider.NewVersioned(), SnapshotID: "snap-weights", VolumeID: "vol-origin",
	})
	require.NoError(t, err)
	require.NoError(t, ebsmetadata.NewStore(f.store, cloneBucket).PutSnapshot(ctx, ebsmetadata.Snapshot{
		SnapshotID: "snap-weights", VolumeID: "vol-origin", VolumeSize: 8, OwnerID: platform,
		State: ebsmetadata.SnapshotStateCompleted,
	}))
	f.svc = f.open(f.inner)
	return f
}

func (f *cloneFixture) open(provider ebsprovider.EBSProvider) *volume.VolumeServiceImpl {
	svc := volume.NewVolumeServiceImplWithStore(f.cfg, f.store, nil)
	svc.SetEBSProvider(&observedProvider{EBSProvider: provider, f: f})
	return svc
}

func (f *cloneFixture) ack(_ context.Context, volumeID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acks = append(f.acks, volumeID)
	return f.ackErr
}

func (f *cloneFixture) clone(t *testing.T, accountID string) (*ec2.Volume, error) {
	t.Helper()
	return f.svc.CreateWeightsCloneAcknowledged(t.Context(), &ec2.CreateVolumeInput{
		AvailabilityZone: aws.String(cloneAZ), SnapshotId: aws.String("snap-weights"), VolumeType: aws.String("gp3"),
		TagSpecifications: []*ec2.TagSpecification{{ResourceType: aws.String("volume"), Tags: []*ec2.Tag{
			{Key: aws.String("managed-by"), Value: aws.String("bedrock")},
		}}},
	}, accountID, cloneParent, f.ack)
}

func (f *cloneFixture) providerIDs(t *testing.T) []string {
	t.Helper()
	resp, err := f.inner.ListVolumes(t.Context(), ebsprovider.ListVolumesRequest{Versioned: ebsprovider.NewVersioned()})
	require.NoError(t, err)
	var ids []string
	for _, v := range resp.Volumes {
		if v.ID != "vol-origin" {
			ids = append(ids, v.ID)
		}
	}
	return ids
}

func (f *cloneFixture) meta() *ebsmetadata.Store {
	return ebsmetadata.NewStore(f.store, cloneBucket)
}

func assertNoVolumeDocument(t *testing.T, f *cloneFixture, volumeID string) {
	t.Helper()
	_, err := f.meta().GetVolume(t.Context(), platform, volumeID)
	assert.True(t, ebsmetadata.IsAbsent(err), "no volume document for %s: %v", volumeID, err)
	described, err := f.open(f.inner).DescribeVolumes(t.Context(), &ec2.DescribeVolumesInput{}, platform)
	require.NoError(t, err)
	assert.Empty(t, described.Volumes, "no volume is visible")
}

// assertIntent reopens the owner's store and reads the exact accepted tuple.
func assertIntent(t *testing.T, f *cloneFixture, volumeID string) {
	t.Helper()
	intent, err := f.meta().GetCloneIntent(t.Context(), platform, volumeID)
	require.NoError(t, err, "the clone intent survives the failure")
	assert.Equal(t, platform, intent.AccountID)
	assert.Equal(t, volumeID, intent.VolumeID)
	assert.Equal(t, cloneParent, intent.Parent)
	assert.Equal(t, cloneAZ, intent.AvailabilityZone)
	assert.Equal(t, "snap-weights", intent.SnapshotID)
	assert.Equal(t, "vol-origin", intent.SourceVolumeID)
	assert.EqualValues(t, 8, intent.CapacityGiB)
	assert.Equal(t, "gp3", intent.VolumeType)
	assert.JSONEq(t, `{"volume_type":"gp3"}`, string(intent.Parameters))
	assert.Equal(t, config.EBSProviderViperblockd, intent.ProviderBinding)
	assert.False(t, intent.Encrypted)
	assert.Equal(t, "bedrock", intent.Tags["managed-by"])
}

func TestCreateWeightsClone_ConfirmsAndPublishesAvailable(t *testing.T) {
	t.Parallel()
	f := newCloneFixture(t)

	got, err := f.clone(t, platform)
	require.NoError(t, err)
	id := aws.StringValue(got.VolumeId)
	assert.Equal(t, []string{id}, f.acks, "the parent acknowledged the exact ID")
	require.Len(t, f.entries, 1, "one provider request")
	entry := f.entries[0]
	assert.Equal(t, id, entry.volumeID)
	assert.True(t, entry.acked, "the parent acknowledgment precedes the provider request")
	require.NoError(t, entry.err, "the clone intent is durable before the provider request")
	assert.Equal(t, cloneParent, entry.intent.Parent)
	assert.Equal(t, "snap-weights", entry.intent.SnapshotID)
	assert.Equal(t, []string{id}, f.providerIDs(t))
	doc, err := f.meta().GetVolume(t.Context(), platform, id)
	require.NoError(t, err)
	assert.Equal(t, "available", doc.State)
	assert.Equal(t, "snap-weights", doc.SnapshotID)
	assert.NotEmpty(t, doc.ProviderHandle)
	_, err = f.meta().GetCloneIntent(t.Context(), platform, id)
	assert.True(t, ebsmetadata.IsAbsent(err), "the confirmed clone's intent is removed: %v", err)
}

// A confirmed clone whose intent removal fails still succeeds. The intent is
// kept, so its source snapshot stays in use until reclaim removes it.
func TestCreateWeightsClone_FailedIntentRemovalKeepsIntent(t *testing.T) {
	t.Parallel()
	f := newCloneFixture(t)
	f.store.failDeleteKey = "/clone-intents/"
	f.store.err = errors.New("intent delete outcome unknown")

	got, err := f.clone(t, platform)
	require.NoError(t, err)
	id := aws.StringValue(got.VolumeId)
	assert.Equal(t, "available", aws.StringValue(got.State))
	doc, err := f.meta().GetVolume(t.Context(), platform, id)
	require.NoError(t, err)
	assert.Equal(t, "available", doc.State)
	assertIntent(t, f, id)
}

// The provider allocates and then fails. A reopened owner reads the exact
// intent, the provider holds the allocation, and no volume is published.
func TestCreateWeightsClone_AfterAllocationFaultKeepsIntent(t *testing.T) {
	t.Parallel()
	f := newCloneFixture(t)
	hp := hostile.New(f.inner, hostile.Config{Seed: 1, ErrorAfterWorkRate: 1})
	f.svc = f.open(hp)

	got, err := f.clone(t, platform)
	require.ErrorIs(t, err, volume.ErrWeightsCloneUncertain)
	assert.Nil(t, got)
	require.Len(t, f.acks, 1)
	id := f.acks[0]
	injections := hp.Injections()
	require.Len(t, injections, 1)
	assert.Equal(t, hostile.FaultErrorAfterWork, injections[0].Fault)
	require.Len(t, f.entries, 1, "one provider request")
	assert.True(t, f.entries[0].acked)
	require.NoError(t, f.entries[0].err, "the clone intent is durable before the provider request")
	assert.Equal(t, []string{id}, f.providerIDs(t), "the provider holds exactly the acknowledged ID")

	assertIntent(t, f, id)
	assertNoVolumeDocument(t, f, id)
}

func TestCreateWeightsClone_RefusedAcknowledgmentMakesNoAllocation(t *testing.T) {
	t.Parallel()
	f := newCloneFixture(t)
	f.ackErr = errors.New("claim write outcome unknown")

	_, err := f.clone(t, platform)
	require.ErrorIs(t, err, f.ackErr)
	require.Len(t, f.acks, 1)
	assert.Empty(t, f.entries, "no provider request")
	assert.Empty(t, f.providerIDs(t), "no allocation")
	_, err = f.meta().GetCloneIntent(t.Context(), platform, f.acks[0])
	assert.True(t, ebsmetadata.IsAbsent(err), "no intent: %v", err)
}

func TestCreateWeightsClone_IntentWriteFailureMakesNoAllocation(t *testing.T) {
	t.Parallel()
	f := newCloneFixture(t)
	f.store.failKey, f.store.err = "/clone-intents/", errors.New("store unreachable")

	_, err := f.clone(t, platform)
	require.Error(t, err)
	assert.NotErrorIs(t, err, volume.ErrWeightsCloneUncertain)
	require.Len(t, f.acks, 1, "the parent acknowledged first")
	assert.Empty(t, f.entries, "no provider request without a confirmed intent")
	assert.Empty(t, f.providerIDs(t), "no allocation")
	assertNoVolumeDocument(t, f, f.acks[0])
}

func TestCreateWeightsClone_UnconfirmedDocumentKeepsIntent(t *testing.T) {
	t.Parallel()
	f := newCloneFixture(t)
	f.store.failKey, f.store.err = "/volumes/", errors.New("store unreachable")

	_, err := f.clone(t, platform)
	require.ErrorIs(t, err, volume.ErrWeightsCloneUncertain)
	require.Len(t, f.acks, 1)
	assert.Equal(t, f.acks, f.providerIDs(t))
	assertIntent(t, f, f.acks[0])
}

func TestCreateWeightsClone_MalformedResultKeepsIntent(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*ebsprovider.Volume) *ebsprovider.Volume{
		"not available": func(v *ebsprovider.Volume) *ebsprovider.Volume { v.State = ebsprovider.VolumeStateCreating; return v },
		"no handle":     func(v *ebsprovider.Volume) *ebsprovider.Volume { v.Handle = ""; return v },
		"other ID":      func(v *ebsprovider.Volume) *ebsprovider.Volume { v.ID = "vol-other"; return v },
		"other size":    func(v *ebsprovider.Volume) *ebsprovider.Volume { v.CapacityBytes++; return v },
		"other AZ":      func(v *ebsprovider.Volume) *ebsprovider.Volume { v.AvailabilityZone = "us-east-1a"; return v },
		"nil":           func(*ebsprovider.Volume) *ebsprovider.Volume { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCloneFixture(t)
			rp := &resultProvider{EBSProvider: f.inner, mutate: mutate}
			f.svc = f.open(rp)

			got, err := f.clone(t, platform)
			require.ErrorIs(t, err, volume.ErrWeightsCloneUncertain)
			require.NotEmpty(t, rp.handle)
			assert.NotContains(t, err.Error(), rp.handle, "the opaque handle stays out of the error")
			assert.Nil(t, got)
			require.Len(t, f.acks, 1)
			assertIntent(t, f, f.acks[0])
			assertNoVolumeDocument(t, f, f.acks[0])
		})
	}
}

func TestCreateWeightsClone_RefusesOtherAccountsBeforeAcknowledgment(t *testing.T) {
	t.Parallel()
	f := newCloneFixture(t)

	_, err := f.clone(t, "000000000001")
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorUnauthorizedOperation, err.Error())
	assert.Empty(t, f.acks)
	assert.Empty(t, f.entries, "no provider request")
	assert.Empty(t, f.providerIDs(t))
}

// The public create path writes no clone intent.
func TestCreateVolume_WritesNoCloneIntent(t *testing.T) {
	t.Parallel()
	f := newCloneFixture(t)

	got, err := f.svc.CreateVolume(t.Context(), &ec2.CreateVolumeInput{
		AvailabilityZone: aws.String(cloneAZ), SnapshotId: aws.String("snap-weights"),
	}, platform)
	require.NoError(t, err)
	id := aws.StringValue(got.VolumeId)
	_, err = f.meta().GetVolume(t.Context(), platform, id)
	require.NoError(t, err)
	_, err = f.meta().GetCloneIntent(t.Context(), platform, id)
	assert.True(t, ebsmetadata.IsAbsent(err), "no intent: %v", err)
}
