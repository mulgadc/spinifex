package image

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ec2snapshot "github.com/mulgadc/spinifex/spinifex/domains/ec2/snapshot"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const providerSnapshotAZ = "ap-southeast-2a"

// setupProviderSnapshotImageService builds an image service whose only
// storage dependency for the snapshot paths is the provider. Predastore
// points at a closed port so any accidental fall-through to the embedded
// engine fails loudly (connection refused) instead of silently passing.
func setupProviderSnapshotImageService(t *testing.T) (*ImageServiceImpl, *objectstore.MemoryObjectStore, ebsprovider.EBSProvider) {
	t.Helper()
	store := objectstore.NewMemoryObjectStore()
	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	cfg := &config.Config{
		WalDir: t.TempDir(),
		AZ:     providerSnapshotAZ,
		Predastore: config.PredastoreConfig{
			Host:   "127.0.0.1:1",
			Bucket: testBucket,
			Region: "us-east-1",
		},
	}
	svc := NewImageServiceImplWithConfig(cfg, store, nil)
	useProvider(svc, provider)
	return svc, store, provider
}

// useProvider makes p svc's provider and wires a snapshot service over svc's
// store and p, as the daemon wires its own, for CreateImage to snapshot through.
func useProvider(svc *ImageServiceImpl, p ebsprovider.EBSProvider) *ec2snapshot.SnapshotServiceImpl {
	svc.SetEBSProvider(p)
	snapshots := ec2snapshot.NewSnapshotServiceImplWithStore(svc.config, svc.store, nil)
	snapshots.SetEBSProvider(p)
	svc.SetSnapshotCreator(snapshots)
	svc.SetImageClaims(snapshots)
	return snapshots
}

// createImageOf runs CreateImage of a stopped instance whose root volume is
// volumeID, and returns its AMI's snapshot ID when one was recorded.
func createImageOf(t *testing.T, svc *ImageServiceImpl, volumeID, name string) (string, error) {
	t.Helper()
	out, err := svc.CreateImageFromInstance(CreateImageParams{
		Input:        &ec2.CreateImageInput{InstanceId: aws.String("i-" + name), Name: aws.String(name)},
		RootVolumeID: volumeID,
	}, testAccountID)
	amis, listErr := svc.MetadataStore().ListAMIs(context.Background())
	require.NoError(t, listErr)
	for _, ami := range amis {
		if ami.Name == name {
			return ami.SnapshotID, err
		}
	}
	if err == nil {
		t.Fatalf("CreateImage %s returned %s but recorded no AMI", name, aws.StringValue(out.ImageId))
	}
	return "", err
}

// seedProviderVolume creates a provider-backed volume plus its ebsmetadata
// document, wiring the document's ProviderHandle to the volume's real handle
// so the fixture cannot drift from what the provider actually issued.
func seedProviderVolume(t *testing.T, svc *ImageServiceImpl, provider ebsprovider.EBSProvider, volumeID string, sizeGiB uint64) ebsmetadata.Volume {
	t.Helper()
	ctx := context.Background()
	sizeBytes := int64(sizeGiB) * 1024 * 1024 * 1024
	created, err := provider.CreateVolume(ctx, ebsprovider.CreateVolumeRequest{
		Versioned:     ebsprovider.NewVersioned(),
		VolumeID:      volumeID,
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: sizeBytes},
	})
	require.NoError(t, err)

	doc := ebsmetadata.Volume{
		VolumeID:         volumeID,
		TenantID:         testAccountID,
		CapacityGiB:      sizeGiB,
		State:            "available",
		CreatedAt:        time.Now(),
		AvailabilityZone: providerSnapshotAZ,
		VolumeType:       "gp3",
		ProviderHandle:   created.Handle,
	}
	require.NoError(t, svc.MetadataStore().CreateVolume(ctx, doc))
	return doc
}

// rewriteVolume replaces a seeded volume document with doc.
func rewriteVolume(t *testing.T, svc *ImageServiceImpl, doc ebsmetadata.Volume) {
	t.Helper()
	_, err := svc.MetadataStore().UpdateVolume(context.Background(), doc.TenantID, doc.VolumeID, func(v *ebsmetadata.Volume) error {
		*v = doc
		return nil
	})
	require.NoError(t, err)
}

// TestGetVolumeMetadata_Provider_ResolvesProviderCreatedVolume is the
// regression guard for the whole change: a provider-created volume has no
// {volumeID}/config.json, so reading the legacy key made every CreateImage
// from such a volume fail with NoSuchKey, the same bug AttachVolume had
// before its volume-config read was fixed.
func TestGetVolumeMetadata_Provider_ResolvesProviderCreatedVolume(t *testing.T) {
	svc, _, provider := setupProviderSnapshotImageService(t)
	doc := seedProviderVolume(t, svc, provider, "vol-provider001", 10)

	meta, err := svc.getVolumeMetadata(context.Background(), testAccountID, doc.VolumeID)
	require.NoError(t, err, "a provider-created volume with no config.json must resolve")
	assert.Equal(t, doc.VolumeID, meta.VolumeID)
	assert.Equal(t, testAccountID, meta.TenantID)
	assert.Equal(t, uint64(10), meta.CapacityGiB)
	assert.Equal(t, "available", meta.State)
	assert.Equal(t, providerSnapshotAZ, meta.AvailabilityZone)
}

// TestGetVolumeMetadata_Provider_UnknownVolumeIsNotFound locks that a missing
// ebsmetadata document maps to InvalidVolume.NotFound, not a generic error.
func TestGetVolumeMetadata_Provider_UnknownVolumeIsNotFound(t *testing.T) {
	svc, _, _ := setupProviderSnapshotImageService(t)

	_, err := svc.getVolumeMetadata(context.Background(), testAccountID, "vol-does-not-exist")
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidVolumeNotFound, err.Error())
}

// TestCreateImageFromInstance_Provider_CreatesThroughProvider locks that a
// root-volume snapshot under a provider is created via provider.CreateSnapshot
// and never falls through to building an embedded engine — the Predastore host
// is a closed port, so any fallback would fail with connection refused.
func TestCreateImageFromInstance_Provider_CreatesThroughProvider(t *testing.T) {
	svc, _, provider := setupProviderSnapshotImageService(t)
	doc := seedProviderVolume(t, svc, provider, "vol-stopped001", 8)

	snapshotID, err := createImageOf(t, svc, doc.VolumeID, "stopped001")
	require.NoError(t, err, "the provider path must not fall through to the embedded engine against the closed Predastore port")

	// CreateSnapshot is idempotent on (SnapshotID, VolumeID): re-issuing it
	// returns the existing snapshot rather than creating a second one, which
	// confirms the snapshot genuinely exists in the provider (sourced from
	// the right volume) instead of the call having silently no-opped.
	snap, err := provider.CreateSnapshot(context.Background(), ebsprovider.CreateSnapshotRequest{
		Versioned: ebsprovider.NewVersioned(), SnapshotID: snapshotID, VolumeID: doc.VolumeID,
	})
	require.NoError(t, err)
	assert.Equal(t, doc.VolumeID, snap.SourceVolumeID)
}

// TestCreateImageFromInstance_Provider_PassesProviderHandleAsVolumeHandle locks
// that the ebsmetadata document's ProviderHandle is threaded through as
// CreateSnapshotRequest.VolumeHandle. A wrong handle must be rejected by the
// provider (MemoryProvider treats an empty VolumeHandle as "skip the check",
// so only a mismatched non-empty value proves the real value is forwarded).
func TestCreateImageFromInstance_Provider_PassesProviderHandleAsVolumeHandle(t *testing.T) {
	svc, _, provider := setupProviderSnapshotImageService(t)
	doc := seedProviderVolume(t, svc, provider, "vol-running001", 8)

	_, err := createImageOf(t, svc, doc.VolumeID, "running001")
	require.NoError(t, err, "the correct provider handle must let CreateSnapshot succeed")

	doc.ProviderHandle = "wrong-handle"
	rewriteVolume(t, svc, doc)

	_, err = createImageOf(t, svc, doc.VolumeID, "running002")
	require.Error(t, err, "a mismatched provider handle must be rejected, proving the value came from the document")
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())
}

// TestCreateImageFromInstance_Provider_UsesEbsMetadataVolumeSize is the
// end-to-end case: under a provider, CreateImageFromInstance's AMI.VolumeSizeGiB
// must come from the ebsmetadata document, not a legacy config.json (which a
// provider-created volume never has).
func TestCreateImageFromInstance_Provider_UsesEbsMetadataVolumeSize(t *testing.T) {
	svc, _, provider := setupProviderSnapshotImageService(t)
	doc := seedProviderVolume(t, svc, provider, "vol-e2e001", 20)

	out, err := svc.CreateImageFromInstance(CreateImageParams{
		Input: &ec2.CreateImageInput{
			InstanceId: aws.String("i-e2e001"),
			Name:       aws.String("provider-ami"),
		},
		RootVolumeID: doc.VolumeID,
		IsRunning:    false,
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, out.ImageId)

	ami, err := svc.MetadataStore().GetAMI(context.Background(), aws.StringValue(out.ImageId))
	require.NoError(t, err)
	assert.Equal(t, uint64(20), ami.VolumeSizeGiB, "the AMI's volume size must come from the ebsmetadata document")
}

// An image of a running disk is no longer the imported artifact, so it must
// not inherit the source AMI's digest even though it inherits other fields.
func TestCreateImageFromInstance_DoesNotInheritSourceDigest(t *testing.T) {
	svc, _, provider := setupProviderSnapshotImageService(t)
	doc := seedProviderVolume(t, svc, provider, "vol-digest001", 8)
	require.NoError(t, svc.MetadataStore().PutAMI(context.Background(), ebsmetadata.AMI{
		ImageID:         "ami-src-digest",
		Name:            "imported",
		ImageOwnerAlias: "system",
		BootMode:        "uefi",
		SourceDigest: &ebsmetadata.ImageDigest{
			Algorithm: "sha256", Value: "abc123", Verification: ebsmetadata.DigestOperator, Filename: "img.raw",
		},
	}))

	out, err := svc.CreateImageFromInstance(CreateImageParams{
		Input: &ec2.CreateImageInput{
			InstanceId: aws.String("i-digest001"),
			Name:       aws.String("from-instance"),
		},
		RootVolumeID:  doc.VolumeID,
		SourceImageID: "ami-src-digest",
		IsRunning:     false,
	}, testAccountID)
	require.NoError(t, err)

	ami, err := svc.MetadataStore().GetAMI(context.Background(), aws.StringValue(out.ImageId))
	require.NoError(t, err)
	assert.Equal(t, "uefi", ami.BootMode, "the source AMI must have been read")
	assert.Nil(t, ami.SourceDigest)
}

// AWS takes an image's EnaSupport from the instance it was made from, and every
// instance here reports it, so the source AMI's value is not inherited.
func TestCreateImageFromInstance_SetsEnaSupportFromInstance(t *testing.T) {
	svc, _, provider := setupProviderSnapshotImageService(t)
	doc := seedProviderVolume(t, svc, provider, "vol-ena001", 8)
	require.NoError(t, svc.MetadataStore().PutAMI(context.Background(), ebsmetadata.AMI{
		ImageID:         "ami-src-ena",
		Name:            "no-ena",
		ImageOwnerAlias: testAccountID,
		EnaSupport:      aws.Bool(false),
	}))

	out, err := svc.CreateImageFromInstance(CreateImageParams{
		Input: &ec2.CreateImageInput{
			InstanceId: aws.String("i-ena001"),
			Name:       aws.String("from-no-ena"),
		},
		RootVolumeID:  doc.VolumeID,
		SourceImageID: "ami-src-ena",
		IsRunning:     false,
	}, testAccountID)
	require.NoError(t, err)

	ami, err := svc.MetadataStore().GetAMI(context.Background(), aws.StringValue(out.ImageId))
	require.NoError(t, err)
	require.NotNil(t, ami.EnaSupport)
	assert.True(t, *ami.EnaSupport)
}

// AWS records the instance an image was made from and carries the source
// image's IMDS support onto it.
func TestCreateImageFromInstance_RecordsSourceInstanceAndImdsSupport(t *testing.T) {
	svc, _, provider := setupProviderSnapshotImageService(t)
	doc := seedProviderVolume(t, svc, provider, "vol-imds001", 8)
	doc.IOPS, doc.Throughput = 6000, 500
	rewriteVolume(t, svc, doc)
	require.NoError(t, svc.MetadataStore().PutAMI(context.Background(), ebsmetadata.AMI{
		ImageID:         "ami-src-imds",
		Name:            "imdsv2",
		ImageOwnerAlias: "system",
		ImdsSupport:     "v2.0",
	}))

	out, err := svc.CreateImageFromInstance(CreateImageParams{
		Input:         &ec2.CreateImageInput{InstanceId: aws.String("i-imds001"), Name: aws.String("from-imdsv2")},
		RootVolumeID:  doc.VolumeID,
		SourceImageID: "ami-src-imds",
	}, testAccountID)
	require.NoError(t, err)

	ami, err := svc.MetadataStore().GetAMI(context.Background(), aws.StringValue(out.ImageId))
	require.NoError(t, err)
	assert.Equal(t, "i-imds001", ami.SourceInstanceID)
	assert.Equal(t, "v2.0", ami.ImdsSupport)
	assert.Equal(t, 6000, ami.RootIOPS)
	assert.Equal(t, 500, ami.RootThroughput)
}

// createUnavailableProvider refuses every CreateSnapshot as retry-later.
type createUnavailableProvider struct {
	ebsprovider.EBSProvider
}

func (p *createUnavailableProvider) CreateSnapshot(context.Context, ebsprovider.CreateSnapshotRequest) (*ebsprovider.Snapshot, error) {
	return nil, &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeUnavailable, Message: "held by node-2"}
}

// TestCreateImageFromInstance_Provider_UnavailableLeavesThePendingSnapshot
// locks that a CreateImage snapshot whose call and repeat both go unanswered
// returns InternalError and leaves its document pending for the reaper.
func TestCreateImageFromInstance_Provider_UnavailableLeavesThePendingSnapshot(t *testing.T) {
	svc, _, provider := setupProviderSnapshotImageService(t)
	doc := seedProviderVolume(t, svc, provider, "vol-stopped-busy", 8)
	useProvider(svc, &createUnavailableProvider{EBSProvider: provider})

	snapshotID, err := createImageOf(t, svc, doc.VolumeID, "stopped-busy")
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())
	snap, err := svc.metadata.GetSnapshot(context.Background(), testAccountID, snapshotID)
	require.NoError(t, err)
	assert.Equal(t, "pending", snap.State)
	assert.True(t, snap.AmbiguousCreate)
}

// createInUseProvider refuses every CreateSnapshot as volume in use.
type createInUseProvider struct {
	ebsprovider.EBSProvider
}

func (p *createInUseProvider) CreateSnapshot(context.Context, ebsprovider.CreateSnapshotRequest) (*ebsprovider.Snapshot, error) {
	return nil, &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeVolumeInUse, Message: "published"}
}

// TestCreateImageFromInstance_Provider_VolumeInUseIsIncorrectState locks that
// the CreateImage snapshot tells the caller to detach a volume the provider refuses as in use.
func TestCreateImageFromInstance_Provider_VolumeInUseIsIncorrectState(t *testing.T) {
	svc, _, provider := setupProviderSnapshotImageService(t)
	doc := seedProviderVolume(t, svc, provider, "vol-attached-inuse", 8)
	useProvider(svc, &createInUseProvider{EBSProvider: provider})

	_, err := createImageOf(t, svc, doc.VolumeID, "attached-inuse")

	code, message, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok, "unregistered error: %v", err)
	assert.Equal(t, awserrors.ErrorIncorrectState, code)
	assert.Contains(t, message, doc.VolumeID)
	assert.Contains(t, message, "Detach")
}

// countingSnapshotProvider counts the CreateSnapshot calls it forwards.
type countingSnapshotProvider struct {
	ebsprovider.EBSProvider

	creates atomic.Int32
}

func (p *countingSnapshotProvider) CreateSnapshot(ctx context.Context, req ebsprovider.CreateSnapshotRequest) (*ebsprovider.Snapshot, error) {
	p.creates.Add(1)
	return p.EBSProvider.CreateSnapshot(ctx, req)
}

// An image of a running instance is snapshotted by the provider, which drains
// a buffered volume itself, so CreateImage neither dials the drain socket nor
// asks the instance's host to drain.
func TestCreateImageFromInstance_RunningInstanceLeavesTheDrainToTheProvider(t *testing.T) {
	const instanceID = "i-running-drain"
	svc, _, provider := setupProviderSnapshotImageService(t)
	_, nc := testutil.StartTestNATS(t)
	svc.natsConn = nc
	svc.config.DataDir = testutil.SocketTempDir(t)
	counting := &countingSnapshotProvider{EBSProvider: provider}
	useProvider(svc, counting)

	doc := seedProviderVolume(t, svc, provider, "vol-running-drain", 8)
	doc.State, doc.AttachedInstance, doc.AttachedAt = "in-use", instanceID, time.Now().UTC()
	rewriteVolume(t, svc, doc)
	drains := testutil.StartDrainSocket(t, svc.config.DataDir, doc.VolumeID, "OK\n")
	var commands atomic.Int32
	sub, err := nc.Subscribe(ec2v1.InstanceCommandSubject(instanceID), func(msg *nats.Msg) {
		commands.Add(1)
		_ = msg.Respond([]byte(`{"Code":"InternalError","Message":"no drain socket"}`))
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	out, err := svc.CreateImageFromInstance(CreateImageParams{
		Input:        &ec2.CreateImageInput{InstanceId: aws.String(instanceID), Name: aws.String("running-ami")},
		RootVolumeID: doc.VolumeID,
		IsRunning:    true,
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, out.ImageId)

	assert.Equal(t, int32(1), counting.creates.Load(), "the provider must take the snapshot")
	assert.Zero(t, drains(), "CreateImage must not dial the drain socket")
	assert.Zero(t, commands.Load(), "CreateImage must not ask the instance's host to drain")
}
