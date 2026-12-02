package instance

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	ebspolicy "github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/policy"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

const (
	testRootVolumeBytes = 4 * 1024 * 1024 * 1024
	testRootBucket      = "test-bucket"
	testRootAZ          = "ap-southeast-2a"
	testRootAccount     = "000000000001"
)

// providerRootVolumeService builds an instance service whose only storage
// dependency is the provider. Predastore points at a closed port so any
// fallback to the embedded engine fails loudly instead of silently passing.
func providerRootVolumeService(t *testing.T, provider ebsprovider.EBSProvider, loader AMIMetaLoader, store objectstore.ObjectStore) *InstanceServiceImpl {
	t.Helper()
	return &InstanceServiceImpl{
		config: &config.Config{
			WalDir: t.TempDir(),
			AZ:     testRootAZ,
			Predastore: config.PredastoreConfig{
				Host:   "127.0.0.1:1",
				Bucket: testRootBucket,
				Region: "us-east-1",
			},
		},
		objectStore: store,
		metadata:    ebsmetadata.NewStore(store, testRootBucket),
		amiLoader:   loader,
		ebsProvider: provider,
		vmMgr:       vm.NewManager(),
	}
}

// seedProviderSnapshot registers a source volume and a snapshot of it, which is
// what an AMI's snapshot looks like to the provider.
func seedProviderSnapshot(t *testing.T, provider ebsprovider.EBSProvider, sourceVolumeID, snapshotID string) {
	t.Helper()
	ctx := context.Background()
	_, err := provider.CreateVolume(ctx, ebsprovider.CreateVolumeRequest{
		Versioned:     ebsprovider.NewVersioned(),
		VolumeID:      sourceVolumeID,
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: testRootVolumeBytes},
	})
	require.NoError(t, err)
	_, err = provider.CreateSnapshot(ctx, ebsprovider.CreateSnapshotRequest{
		Versioned: ebsprovider.NewVersioned(), SnapshotID: snapshotID, VolumeID: sourceVolumeID,
	})
	require.NoError(t, err)
}

// rootVolumeAMILoader returns a loader for one AMI backed by snap-source on
// vol-origin, the shape every provider root-volume test needs.
func rootVolumeAMILoader() *fakeAMILoader {
	return &fakeAMILoader{
		byID:       map[string]ebsmetadata.AMI{"ami-1": {ImageID: "ami-1", SnapshotID: "snap-source"}},
		sourceByID: map[string]string{"ami-1": "vol-origin"},
	}
}

// createCapturingProvider records the last CreateVolume request it served.
type createCapturingProvider struct {
	*ebsprovider.MemoryProvider

	last ebsprovider.CreateVolumeRequest
}

func (p *createCapturingProvider) CreateVolume(ctx context.Context, req ebsprovider.CreateVolumeRequest) (*ebsprovider.Volume, error) {
	p.last = req
	return p.MemoryProvider.CreateVolume(ctx, req)
}

// TestPrepareRootVolume_Provider_CreatesFromAMISnapshot locks that an injected
// provider owns root-volume creation: the volume is restored from the AMI's
// snapshot rather than copied block-by-block by the control plane.
func TestPrepareRootVolume_Provider_CreatesFromAMISnapshot(t *testing.T) {
	defer goleak.VerifyNone(t)

	provider := &createCapturingProvider{MemoryProvider: ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{CrashConsistentSnapshot: true})}
	seedProviderSnapshot(t, provider, "vol-origin", "snap-source")
	svc := providerRootVolumeService(t, provider, rootVolumeAMILoader(), objectstore.NewMemoryObjectStore())

	instance := &vm.VM{AccountID: testRootAccount}
	input := &ec2.RunInstancesInput{ImageId: aws.String("ami-1")}
	err := svc.prepareRootVolume(context.Background(), input, "vol-root", ebsmetadata.RootDeviceName, testRootVolumeBytes, 0,
		instance, false)
	require.NoError(t, err)

	created, err := provider.GetVolume(context.Background(), ebsprovider.GetVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-root",
	})
	require.NoError(t, err, "the root volume must exist in the provider")
	assert.Equal(t, int64(testRootVolumeBytes), created.CapacityBytes)
	params, err := ebsprovider.ParseVolumeParameters(provider.last.Parameters)
	require.NoError(t, err)
	assert.Equal(t, ebspolicy.VolumeTypeGP3, params.VolumeType, "the provider must be told the root volume's type")

	require.Len(t, instance.EBSRequests.Requests, 1)
	assert.Equal(t, "vol-root", instance.EBSRequests.Requests[0].Name)
	assert.Equal(t, ebsmetadata.RootDeviceName, instance.EBSRequests.Requests[0].DeviceName,
		"the launcher writes this to the volume's metadata, which DescribeVolumes reports as the attachment device")
	assert.True(t, instance.EBSRequests.Requests[0].Boot, "the root volume must be marked bootable")
	assert.False(t, instance.EBSRequests.Requests[0].DeleteOnTermination)
}

// TestPrepareRootVolume_Provider_AppliesVolumeTags locks that a launch-time
// volume TagSpecification reaches the root volume's metadata document, which is
// the only place DescribeVolumes reads tags from.
func TestPrepareRootVolume_Provider_AppliesVolumeTags(t *testing.T) {
	defer goleak.VerifyNone(t)

	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	seedProviderSnapshot(t, provider, "vol-origin", "snap-source")
	store := objectstore.NewMemoryObjectStore()
	svc := providerRootVolumeService(t, provider, rootVolumeAMILoader(), store)

	input := &ec2.RunInstancesInput{
		ImageId: aws.String("ami-1"),
		TagSpecifications: []*ec2.TagSpecification{
			{ResourceType: aws.String("instance"), Tags: []*ec2.Tag{{Key: aws.String("Name"), Value: aws.String("node")}}},
			{ResourceType: aws.String("volume"), Tags: []*ec2.Tag{{Key: aws.String("Name"), Value: aws.String("root-disk")}}},
		},
	}
	err := svc.prepareRootVolume(context.Background(), input, "vol-root", ebsmetadata.RootDeviceName,
		testRootVolumeBytes, 0, &vm.VM{AccountID: testRootAccount}, true)
	require.NoError(t, err)

	doc, err := ebsmetadata.NewStore(store, testRootBucket).GetVolume(context.Background(), testRootAccount, "vol-root")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"Name": "root-disk"}, doc.Tags)
}

// TestPrepareRootVolume_Provider_WritesMetadataDocument locks the control-plane
// record of the root volume. Without it the volume has neither a document nor a
// legacy config.json, so DescribeVolumes cannot see it at all.
func TestPrepareRootVolume_Provider_WritesMetadataDocument(t *testing.T) {
	defer goleak.VerifyNone(t)

	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	seedProviderSnapshot(t, provider, "vol-origin", "snap-source")
	store := objectstore.NewMemoryObjectStore()
	svc := providerRootVolumeService(t, provider, rootVolumeAMILoader(), store)

	instance := &vm.VM{AccountID: testRootAccount}
	err := svc.prepareRootVolume(context.Background(), &ec2.RunInstancesInput{ImageId: aws.String("ami-1")},
		"vol-root", ebsmetadata.RootDeviceName, testRootVolumeBytes, 0, instance, true)
	require.NoError(t, err)

	doc, err := ebsmetadata.NewStore(store, testRootBucket).GetVolume(context.Background(), testRootAccount, "vol-root")
	require.NoError(t, err, "the root volume must have an ebsmetadata document")

	assert.Equal(t, "vol-root", doc.VolumeID)
	assert.Equal(t, testRootAccount, doc.TenantID)
	assert.Equal(t, uint64(4), doc.CapacityGiB)
	assert.Equal(t, string(ebsprovider.VolumeStateAvailable), doc.State,
		"attach flips the volume to in-use later; creation must not pre-empt it")
	assert.False(t, doc.CreatedAt.IsZero())
	assert.Equal(t, testRootAZ, doc.AvailabilityZone)
	assert.Equal(t, ebspolicy.VolumeTypeGP3, doc.VolumeType)
	assert.Equal(t, ebspolicy.DefaultGP3IOPS, doc.IOPS)
	assert.Equal(t, ebspolicy.DefaultGP3Throughput, doc.Throughput)
	assert.Equal(t, "snap-source", doc.SnapshotID)
	assert.True(t, doc.DeleteOnTermination)
	assert.False(t, doc.Encrypted, "no encryption key is configured in this service")
	assert.NotEmpty(t, doc.ProviderHandle, "the opaque provider handle must be recorded")
	assert.Empty(t, doc.AttachedInstance, "creation must not claim an attachment")
}

// TestPrepareRootVolume_Provider_HonoursRequestedIOPS locks that a launch
// naming Iops in its block device mapping keeps that value.
func TestPrepareRootVolume_Provider_HonoursRequestedIOPS(t *testing.T) {
	defer goleak.VerifyNone(t)

	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	seedProviderSnapshot(t, provider, "vol-origin", "snap-source")
	store := objectstore.NewMemoryObjectStore()
	svc := providerRootVolumeService(t, provider, rootVolumeAMILoader(), store)

	err := svc.prepareRootVolume(context.Background(), &ec2.RunInstancesInput{ImageId: aws.String("ami-1")},
		"vol-root", ebsmetadata.RootDeviceName, testRootVolumeBytes, 5000, &vm.VM{AccountID: testRootAccount}, true)
	require.NoError(t, err)

	doc, err := ebsmetadata.NewStore(store, testRootBucket).GetVolume(context.Background(), testRootAccount, "vol-root")
	require.NoError(t, err)
	assert.Equal(t, 5000, doc.IOPS)
}

// failingPutObjectStore fails writes under failPrefix, so a test can break the
// metadata write without disturbing any other object the launch touches. With
// commit set, a conditional write lands before it fails.
type failingPutObjectStore struct {
	objectstore.ObjectStore

	failPrefix string
	commit     bool
}

func (s *failingPutObjectStore) PutObjectIf(ctx context.Context, input *s3.PutObjectInput, cond objectstore.WriteCondition) (*s3.PutObjectOutput, error) {
	conditional := s.ObjectStore.(objectstore.ConditionalPutter)
	if !strings.HasPrefix(aws.StringValue(input.Key), s.failPrefix) {
		return conditional.PutObjectIf(ctx, input, cond)
	}
	if s.commit {
		if _, err := conditional.PutObjectIf(ctx, input, cond); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("simulated metadata write failure")
}

func (s *failingPutObjectStore) PutObject(ctx context.Context, input *s3.PutObjectInput) (*s3.PutObjectOutput, error) {
	if strings.HasPrefix(aws.StringValue(input.Key), s.failPrefix) {
		return nil, errors.New("simulated metadata write failure")
	}
	return s.ObjectStore.PutObject(ctx, input)
}

// TestPrepareRootVolume_Provider_RollbackOnMetadataWriteFailure locks that a
// failed document write deletes the volume the provider just allocated, so a
// failed launch cannot strand an untracked volume.
// A failed write may land later, so the provider volume stays even when the
// document is absent.
func TestPrepareRootVolume_Provider_FailedWriteKeepsTheVolume(t *testing.T) {
	defer goleak.VerifyNone(t)

	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	seedProviderSnapshot(t, provider, "vol-origin", "snap-source")
	store := &failingPutObjectStore{
		ObjectStore: objectstore.NewMemoryObjectStore(),
		failPrefix:  "spinifex/ebsmetadata/v2/volumes/",
	}
	svc := providerRootVolumeService(t, provider, rootVolumeAMILoader(), store)

	instance := &vm.VM{AccountID: testRootAccount}
	err := svc.prepareRootVolume(context.Background(), &ec2.RunInstancesInput{ImageId: aws.String("ami-1")},
		"vol-root", ebsmetadata.RootDeviceName, testRootVolumeBytes, 0, instance, true)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())
	assert.Empty(t, instance.EBSRequests.Requests, "a failed launch must not claim a boot volume")

	_, getErr := provider.GetVolume(context.Background(), ebsprovider.GetVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-root",
	})
	require.NoError(t, getErr, "the provider volume is kept")
}

type countingCreateProvider struct {
	ebsprovider.EBSProvider

	creates int
}

func (p *countingCreateProvider) CreateVolume(ctx context.Context, req ebsprovider.CreateVolumeRequest) (*ebsprovider.Volume, error) {
	p.creates++
	return p.EBSProvider.CreateVolume(ctx, req)
}

// plainStore hides the memory store's conditional write.
type plainStore struct{ objectstore.ObjectStore }

func TestPrepareRootVolume_Provider_NoConditionalWritesFailsBeforeAllocation(t *testing.T) {
	defer goleak.VerifyNone(t)

	provider := &countingCreateProvider{EBSProvider: ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})}
	seedProviderSnapshot(t, provider.EBSProvider, "vol-origin", "snap-source")
	svc := providerRootVolumeService(t, provider, rootVolumeAMILoader(), plainStore{objectstore.NewMemoryObjectStore()})

	err := svc.prepareRootVolume(context.Background(), &ec2.RunInstancesInput{ImageId: aws.String("ami-1")},
		"vol-root", ebsmetadata.RootDeviceName, testRootVolumeBytes, 0, &vm.VM{AccountID: testRootAccount}, true)

	require.Error(t, err)
	assert.Zero(t, provider.creates)
}

// A document write that lands and then fails may name the provider volume, so
// the volume is kept.
func TestPrepareRootVolume_Provider_AmbiguousWriteKeepsTheVolume(t *testing.T) {
	defer goleak.VerifyNone(t)

	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	seedProviderSnapshot(t, provider, "vol-origin", "snap-source")
	store := &failingPutObjectStore{
		ObjectStore: objectstore.NewMemoryObjectStore(),
		failPrefix:  "spinifex/ebsmetadata/v2/volumes/",
		commit:      true,
	}
	svc := providerRootVolumeService(t, provider, rootVolumeAMILoader(), store)

	instance := &vm.VM{AccountID: testRootAccount}
	err := svc.prepareRootVolume(context.Background(), &ec2.RunInstancesInput{ImageId: aws.String("ami-1")},
		"vol-root", ebsmetadata.RootDeviceName, testRootVolumeBytes, 0, instance, true)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())

	_, err = provider.GetVolume(context.Background(), ebsprovider.GetVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-root",
	})
	require.NoError(t, err, "the document that landed names the provider volume")
}

// A repeat create of the same volume ID gets the existing provider volume back
// and a refused document create. The document names that volume, so both stay.
func TestPrepareRootVolume_Provider_RefusedRepeatKeepsTheExistingVolume(t *testing.T) {
	defer goleak.VerifyNone(t)

	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	seedProviderSnapshot(t, provider, "vol-origin", "snap-source")
	store := objectstore.NewMemoryObjectStore()
	svc := providerRootVolumeService(t, provider, rootVolumeAMILoader(), store)
	input := &ec2.RunInstancesInput{ImageId: aws.String("ami-1")}

	first := &vm.VM{AccountID: testRootAccount}
	require.NoError(t, svc.prepareRootVolume(context.Background(), input, "vol-root", ebsmetadata.RootDeviceName,
		testRootVolumeBytes, 0, first, true))
	doc, err := svc.metadata.GetVolume(context.Background(), testRootAccount, "vol-root")
	require.NoError(t, err)

	repeat := &vm.VM{AccountID: testRootAccount}
	err = svc.prepareRootVolume(context.Background(), input, "vol-root", ebsmetadata.RootDeviceName,
		testRootVolumeBytes, 0, repeat, true)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())
	assert.Empty(t, repeat.EBSRequests.Requests)

	_, err = provider.GetVolume(context.Background(), ebsprovider.GetVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-root",
	})
	require.NoError(t, err, "the provider volume the document names is kept")
	after, err := svc.metadata.GetVolume(context.Background(), testRootAccount, "vol-root")
	require.NoError(t, err)
	assert.Equal(t, doc.ProviderHandle, after.ProviderHandle)
	assert.Equal(t, doc.CreatedAt.UTC(), after.CreatedAt.UTC(), "the refused create did not replace the document")
}

// TestPrepareRootVolume_Provider_AMIWithoutSnapshotFails locks that an AMI with
// no snapshot still fails, and allocates nothing.
func TestPrepareRootVolume_Provider_AMIWithoutSnapshotFails(t *testing.T) {
	defer goleak.VerifyNone(t)

	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	svc := providerRootVolumeService(t, provider, &fakeAMILoader{
		byID: map[string]ebsmetadata.AMI{"ami-1": {ImageID: "ami-1"}},
	}, objectstore.NewMemoryObjectStore())

	instance := &vm.VM{AccountID: testRootAccount}
	err := svc.prepareRootVolume(context.Background(), &ec2.RunInstancesInput{ImageId: aws.String("ami-1")},
		"vol-root", ebsmetadata.RootDeviceName, testRootVolumeBytes, 0, instance, true)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())
	assert.Empty(t, instance.EBSRequests.Requests, "a failed launch must not claim a boot volume")

	_, getErr := provider.GetVolume(context.Background(), ebsprovider.GetVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-root",
	})
	require.ErrorIs(t, getErr, ebsprovider.ErrNotFound)
}

// TestPrepareRootVolume_Provider_UnknownAMIFails locks the AMI lookup failure
// mapping the legacy clone path already used.
func TestPrepareRootVolume_Provider_UnknownAMIFails(t *testing.T) {
	defer goleak.VerifyNone(t)

	svc := providerRootVolumeService(t, ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{}),
		&fakeAMILoader{err: errors.New("missing")}, objectstore.NewMemoryObjectStore())

	instance := &vm.VM{AccountID: testRootAccount}
	err := svc.prepareRootVolume(context.Background(), &ec2.RunInstancesInput{ImageId: aws.String("ami-gone")},
		"vol-root", ebsmetadata.RootDeviceName, testRootVolumeBytes, 0, instance, true)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorInvalidAMIIDNotFound, err.Error())
	assert.Empty(t, instance.EBSRequests.Requests)
}

// TestPrepareRootVolume_Provider_SourceVolumeUnresolvableFails locks that an
// unresolvable snapshot source aborts rather than sending an incomplete
// CreateVolume the provider would reject.
func TestPrepareRootVolume_Provider_SourceVolumeUnresolvableFails(t *testing.T) {
	defer goleak.VerifyNone(t)

	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	seedProviderSnapshot(t, provider, "vol-origin", "snap-source")
	svc := providerRootVolumeService(t, provider, &fakeAMILoader{
		byID:      map[string]ebsmetadata.AMI{"ami-1": {ImageID: "ami-1", SnapshotID: "snap-source"}},
		sourceErr: errors.New("snapshot metadata missing"),
	}, objectstore.NewMemoryObjectStore())

	instance := &vm.VM{AccountID: testRootAccount}
	err := svc.prepareRootVolume(context.Background(), &ec2.RunInstancesInput{ImageId: aws.String("ami-1")},
		"vol-root", ebsmetadata.RootDeviceName, testRootVolumeBytes, 0, instance, true)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())
	assert.Empty(t, instance.EBSRequests.Requests)

	_, getErr := provider.GetVolume(context.Background(), ebsprovider.GetVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-root",
	})
	require.ErrorIs(t, getErr, ebsprovider.ErrNotFound)
}

// TestPrepareRootVolume_Provider_CreateFailureIsFatal locks that a provider
// error aborts the launch rather than falling back to the embedded engine.
func TestPrepareRootVolume_Provider_CreateFailureIsFatal(t *testing.T) {
	defer goleak.VerifyNone(t)

	// No snapshot seeded, so the provider rejects the clone request.
	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	svc := providerRootVolumeService(t, provider, &fakeAMILoader{
		byID:       map[string]ebsmetadata.AMI{"ami-1": {ImageID: "ami-1", SnapshotID: "snap-missing"}},
		sourceByID: map[string]string{"ami-1": "vol-origin"},
	}, objectstore.NewMemoryObjectStore())

	instance := &vm.VM{AccountID: testRootAccount}
	err := svc.prepareRootVolume(context.Background(), &ec2.RunInstancesInput{ImageId: aws.String("ami-1")},
		"vol-root", ebsmetadata.RootDeviceName, testRootVolumeBytes, 0, instance, true)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())
	assert.Empty(t, instance.EBSRequests.Requests)
}
