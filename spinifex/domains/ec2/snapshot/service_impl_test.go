package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAccountID = "111122223333"
const otherAccountID = "444455556666"

// setupTestSnapshotService creates a snapshot service with in-memory storage,
// an in-memory EBS provider, and the same legacy volume read fallback the
// composition root wires, so pre-migration config.json fixtures resolve here.
func setupTestSnapshotService(t *testing.T) (*SnapshotServiceImpl, *objectstore.MemoryObjectStore) {
	store := objectstore.NewMemoryObjectStore()
	cfg := &config.Config{
		Predastore: config.PredastoreConfig{
			Bucket:    "test-bucket",
			AccessKey: "test-owner-123",
		},
	}

	svc := NewSnapshotServiceImplWithStore(cfg, store, nil)
	svc.SetEBSProvider(ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{}))
	return svc, store
}

// createTestVolume seeds a volume on both sides: the provider holds the blocks
// a snapshot copies, the document is what the control plane resolves.
func createTestVolume(t *testing.T, svc *SnapshotServiceImpl, store *objectstore.MemoryObjectStore, volumeID string, sizeGiB int) {
	t.Helper()
	createTestVolumeForAccount(t, svc, store, volumeID, sizeGiB, testAccountID)
}

// createTestVolumeForAccount is createTestVolume for a volume owned by an
// account other than the default one.
func createTestVolumeForAccount(t *testing.T, svc *SnapshotServiceImpl, store *objectstore.MemoryObjectStore, volumeID string, sizeGiB int, accountID string) {
	t.Helper()
	seedProviderVolume(t, svc, volumeID, sizeGiB)
	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID:         volumeID,
		TenantID:         accountID,
		CapacityGiB:      uint64(sizeGiB),
		AvailabilityZone: "us-east-1a",
	})
}

// seedVolumeDocument writes the control-plane document for a volume.
func seedVolumeDocument(t *testing.T, store objectstore.ObjectStore, volume ebsmetadata.Volume) {
	t.Helper()
	// The owning account is a key segment, so a fixture that does not care
	// which account owns it still has to have one.
	if volume.TenantID == "" {
		volume.TenantID = testAccountID
	}
	// A seed replaces any document already there, as the fixtures reseed.
	key, err := ebsmetadata.VolumeKey(volume.TenantID, volume.VolumeID)
	require.NoError(t, err)
	data, err := ebsmetadata.MarshalVolume(volume)
	require.NoError(t, err)
	_, err = store.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"), Key: aws.String(key), Body: bytes.NewReader(data),
	})
	require.NoError(t, err)
}

// seedSnapshotDocument writes the control-plane document for a snapshot,
// keyed under its own OwnerID.
func seedSnapshotDocument(t *testing.T, store objectstore.ObjectStore, snapshot ebsmetadata.Snapshot) {
	t.Helper()
	if snapshot.OwnerID == "" {
		snapshot.OwnerID = testAccountID
	}
	require.NoError(t, ebsmetadata.NewStore(store, "test-bucket").PutSnapshot(context.Background(), snapshot))
}

// seedProviderVolume gives the service's provider a volume to snapshot. A
// control-plane document alone is not a volume: the provider owns the blocks,
// and CreateSnapshot fails against one it has never allocated.
func seedProviderVolume(t *testing.T, svc *SnapshotServiceImpl, volumeID string, sizeGiB int) {
	t.Helper()
	if svc == nil || svc.provider == nil {
		return
	}
	_, err := svc.provider.CreateVolume(context.Background(), ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID,
		CapacityRange:    ebsprovider.CapacityRange{RequiredBytes: int64(sizeGiB) * 1024 * 1024 * 1024},
		AvailabilityZone: "us-east-1a",
	})
	require.NoError(t, err)
}

// TestCreateSnapshot tests creating a snapshot from a volume.
func TestCreateSnapshot(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	// Create a test volume first
	volumeID := "vol-test123"
	createTestVolume(t, svc, store, volumeID, 100)

	// Create snapshot
	result, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId:    aws.String(volumeID),
		Description: aws.String("Test snapshot"),
		TagSpecifications: []*ec2.TagSpecification{
			{
				ResourceType: aws.String("snapshot"),
				Tags: []*ec2.Tag{
					{Key: aws.String("Name"), Value: aws.String("test-snap")},
				},
			},
		},
	}, testAccountID)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, strings.HasPrefix(*result.SnapshotId, "snap-"))
	assert.Equal(t, volumeID, *result.VolumeId)
	assert.Equal(t, int64(100), *result.VolumeSize)
	assert.Equal(t, "completed", *result.State)
	assert.Equal(t, "100%", *result.Progress)
	assert.Equal(t, "Test snapshot", *result.Description)
	assert.Equal(t, testAccountID, *result.OwnerId)

	// Verify tags
	assert.Len(t, result.Tags, 1)
	assert.Equal(t, "Name", *result.Tags[0].Key)
	assert.Equal(t, "test-snap", *result.Tags[0].Value)
}

// TestCreateSnapshot_MissingVolumeId tests creating a snapshot without volume ID.
func TestCreateSnapshot_MissingVolumeId(t *testing.T) {
	t.Parallel()

	svc, _ := setupTestSnapshotService(t)

	_, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameterValue)
}

// TestCreateSnapshot_VolumeZeroSize tests that creating a snapshot from a volume with zero SizeGiB fails.
func TestCreateSnapshot_VolumeZeroSize(t *testing.T) {
	t.Parallel()

	svc, _ := setupTestSnapshotService(t)

	require.NoError(t, svc.metadata.CreateVolume(context.Background(), ebsmetadata.Volume{
		VolumeID: "vol-zerosize", TenantID: testAccountID, CapacityGiB: 0,
		State: "available", AvailabilityZone: "us-east-1a",
	}))

	_, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-zerosize"),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorServerInternal)
}

// createEncryptedTestVolume seeds an encrypted volume. Encryption is a fact
// the document records; the provider's own at-rest envelope is its business.
func createEncryptedTestVolume(t *testing.T, svc *SnapshotServiceImpl, store *objectstore.MemoryObjectStore, volumeID string, sizeGiB int) {
	t.Helper()
	seedProviderVolume(t, svc, volumeID, sizeGiB)
	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID:         volumeID,
		CapacityGiB:      uint64(sizeGiB),
		AvailabilityZone: "us-east-1a",
		Encrypted:        true,
	})
}

// TestCreateSnapshot_EncryptedVolume verifies an encrypted volume snapshots
// successfully and carries its Encrypted flag onto the snapshot.
func TestCreateSnapshot_EncryptedVolume(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	volumeID := "vol-enc-snap"
	createEncryptedTestVolume(t, svc, store, volumeID, 100)

	result, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String(volumeID),
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, int64(100), *result.VolumeSize)
	assert.True(t, *result.Encrypted)
}

// TestSnapshotInUseByVolumes_EncryptedVolume verifies the membership scan sees
// an encrypted clone's source SnapshotID, without which an in-use snapshot
// could be deleted out from under the volume built on it.
func TestSnapshotInUseByVolumes_EncryptedVolume(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID: "vol-fromsnap", CapacityGiB: 50, SnapshotID: "snap-src", Encrypted: true,
	})

	inUse, volumeID, err := svc.snapshotInUseByVolumes(context.Background(), "snap-src", testAccountID)
	require.NoError(t, err)
	assert.True(t, inUse)
	assert.Equal(t, "vol-fromsnap", volumeID, "encrypted volume's SnapshotID must be visible through the envelope")
}

// TestCreateSnapshot_VolumeNotFound tests creating a snapshot from non-existent volume.
func TestCreateSnapshot_VolumeNotFound(t *testing.T) {
	t.Parallel()

	svc, _ := setupTestSnapshotService(t)

	_, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-nonexistent"),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidVolumeNotFound)
}

// Only a volume document that is not there is InvalidVolume.NotFound. A read
// that fails says nothing about the volume.
func TestCreateSnapshot_FailedVolumeReadIsNotNotFound(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	seedVolumeDocument(t, store, ebsmetadata.Volume{VolumeID: "vol-unreadable", CapacityGiB: 10, State: "available"})
	failing := &faultStore{ObjectStore: store, putsBefore: -1, failVolumeGet: true}
	svc.metadata = ebsmetadata.NewStore(failing, "test-bucket")

	_, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-unreadable")}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorServerInternal)

	svc.metadata = ebsmetadata.NewStore(store, "test-bucket")
	_, err = svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-absent")}, testAccountID)
	assert.EqualError(t, err, awserrors.ErrorInvalidVolumeNotFound)
}

// TestDescribeSnapshots tests listing all snapshots.
func TestDescribeSnapshots(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	// Create test volumes
	createTestVolume(t, svc, store, "vol-1", 50)
	createTestVolume(t, svc, store, "vol-2", 100)

	// Create multiple snapshots
	snap1, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId:    aws.String("vol-1"),
		Description: aws.String("Snapshot 1"),
	}, testAccountID)
	require.NoError(t, err)

	snap2, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId:    aws.String("vol-2"),
		Description: aws.String("Snapshot 2"),
	}, testAccountID)
	require.NoError(t, err)

	// Describe all snapshots
	result, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Len(t, result.Snapshots, 2)

	// Verify snapshot IDs are present
	snapshotIDs := make(map[string]bool)
	for _, snap := range result.Snapshots {
		snapshotIDs[*snap.SnapshotId] = true
	}
	assert.True(t, snapshotIDs[*snap1.SnapshotId])
	assert.True(t, snapshotIDs[*snap2.SnapshotId])
}

func TestDescribeSnapshotsStrict_RejectsPartialMetadataResults(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	key, err := ebsmetadata.SnapshotKey(testAccountID, "snap-corrupt")
	require.NoError(t, err)
	_, err = store.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String("test-bucket"),
		Key:    aws.String(key),
		Body:   strings.NewReader("not-json"),
	})
	require.NoError(t, err)

	// The customer-facing list retains its historical best-effort behavior.
	out, err := svc.DescribeSnapshots(t.Context(), &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.Snapshots)

	// Reconciliation cannot interpret that partial result as authoritative
	// absence, so its internal lookup surfaces the metadata failure.
	_, err = svc.DescribeSnapshotsStrict(t.Context(), &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.Error(t, err)
	assert.ErrorIs(t, err, ebsmetadata.ErrCorruptDocument)
}

// TestDescribeSnapshots_ByID tests listing specific snapshots by ID.
func TestDescribeSnapshots_ByID(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	// Create test volume
	createTestVolume(t, svc, store, "vol-1", 50)

	// Create multiple snapshots
	snap1, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-1"),
	}, testAccountID)
	require.NoError(t, err)

	_, err = svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-1"),
	}, testAccountID)
	require.NoError(t, err)

	// Describe only the first snapshot
	result, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		SnapshotIds: []*string{snap1.SnapshotId},
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Len(t, result.Snapshots, 1)
	assert.Equal(t, *snap1.SnapshotId, *result.Snapshots[0].SnapshotId)
}

// TestDescribeSnapshots_NotFound asserts that naming a specific, nonexistent
// snapshot ID errors, matching real AWS: naming a missing resource is a
// failure, unlike a --filters query that simply matches nothing (see
// TestDescribeSnapshots_FilterNoResults).
func TestDescribeSnapshots_NotFound(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestVolume(t, svc, store, "vol-1", 50)

	snap1, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-1"),
	}, testAccountID)
	require.NoError(t, err)

	_, err = svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		SnapshotIds: []*string{snap1.SnapshotId, aws.String("snap-0000000000000000")},
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "InvalidSnapshot.NotFound")
}

// TestDescribeSnapshots_Empty tests listing snapshots when none exist.
func TestDescribeSnapshots_Empty(t *testing.T) {
	t.Parallel()

	svc, _ := setupTestSnapshotService(t)

	result, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Empty(t, result.Snapshots)
}

// TestDescribeSnapshots_ImportedAMISnapshotVisible locks that a snapshot
// whose document is written directly -- the way a provider-backed AMI import
// registers its snapshot, without ever calling CreateSnapshot -- is still
// listed. Without that document the snapshot is not in the account's prefix
// and DescribeSnapshots cannot see it at all.
func TestDescribeSnapshots_ImportedAMISnapshotVisible(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	seedSnapshotDocument(t, store, ebsmetadata.Snapshot{
		SnapshotID: "snap-ami-import01",
		VolumeID:   "ami-import01",
		VolumeSize: 8,
		State:      "completed",
		Progress:   "100%",
		OwnerID:    testAccountID,
	})

	result, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	require.Len(t, result.Snapshots, 1)
	assert.Equal(t, "snap-ami-import01", *result.Snapshots[0].SnapshotId)
	assert.Equal(t, "ami-import01", *result.Snapshots[0].VolumeId)
}

// TestDescribeSnapshots_AccountScoping tests that account A cannot see account B's snapshots.
func TestDescribeSnapshots_AccountScoping(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	createTestVolume(t, svc, store, "vol-1", 50)
	createTestVolumeForAccount(t, svc, store, "vol-2", 50, otherAccountID)

	// Account A creates a snapshot
	snapA, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-1"),
	}, testAccountID)
	require.NoError(t, err)

	// Account B creates a snapshot of its own volume
	snapB, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-2"),
	}, otherAccountID)
	require.NoError(t, err)

	// Account A should only see its own snapshot
	resultA, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	require.Len(t, resultA.Snapshots, 1)
	assert.Equal(t, *snapA.SnapshotId, *resultA.Snapshots[0].SnapshotId)

	// Account B should only see its own snapshot
	resultB, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{}, otherAccountID)
	require.NoError(t, err)
	require.Len(t, resultB.Snapshots, 1)
	assert.Equal(t, *snapB.SnapshotId, *resultB.Snapshots[0].SnapshotId)
}

// TestDeleteSnapshot tests deleting a snapshot.
func TestDeleteSnapshot(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	// Create test volume and snapshot
	createTestVolume(t, svc, store, "vol-1", 50)
	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-1"),
	}, testAccountID)
	require.NoError(t, err)

	// Verify snapshot exists
	result, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		SnapshotIds: []*string{snap.SnapshotId},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, result.Snapshots, 1)

	// Delete snapshot
	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: snap.SnapshotId,
	}, testAccountID)
	require.NoError(t, err)

	// Verify snapshot is gone: describing it by its now-deleted ID errors,
	// matching real AWS (naming a specific missing resource is a failure).
	_, err = svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		SnapshotIds: []*string{snap.SnapshotId},
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "InvalidSnapshot.NotFound")

	// An unfiltered list, unlike naming the deleted ID, is still empty with no error.
	result, err = svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, result.Snapshots)
}

// TestDeleteSnapshot_WrongAccount tests that account B cannot delete account
// A's snapshot. It is not found rather than refused: the caller's prefix is
// the read, so the endpoint never confirms another account's snapshot IDs.
func TestDeleteSnapshot_WrongAccount(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	createTestVolume(t, svc, store, "vol-1", 50)
	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-1"),
	}, testAccountID)
	require.NoError(t, err)

	// Account B tries to delete account A's snapshot — should fail
	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: snap.SnapshotId,
	}, otherAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidSnapshotNotFound)

	// Verify snapshot still exists
	result, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		SnapshotIds: []*string{snap.SnapshotId},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, result.Snapshots, 1)
}

// clientErrorDetail returns the code and message the gateway renders for err:
// a message attached at the call site, else the code's registered EC2 wording.
func clientErrorDetail(t *testing.T, err error) (string, string) {
	t.Helper()
	code, message, ok := awserrors.ResolveErrorDetail(err)
	require.True(t, ok, "unregistered error: %v", err)
	if message == "" {
		message = awserrors.LookupErrorMessage("ec2", code).Message
	}
	return code, message
}

// TestDeleteSnapshot_InUseByVolume tests that deleting a snapshot fails when a volume was created from it.
func TestDeleteSnapshot_InUseByVolume(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	// Create a test volume and snapshot
	createTestVolume(t, svc, store, "vol-source", 50)
	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-source"),
	}, testAccountID)
	require.NoError(t, err)

	// Create a volume that references this snapshot (simulates CreateVolume from snapshot)
	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID: "vol-cloned", CapacityGiB: 50, SnapshotID: *snap.SnapshotId,
	})

	// Attempt to delete the snapshot — should fail
	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: snap.SnapshotId,
	}, testAccountID)
	require.Error(t, err)
	code, message := clientErrorDetail(t, err)
	assert.Equal(t, awserrors.ErrorInvalidSnapshotInUse, code)
	assert.Equal(t, "The snapshot '"+*snap.SnapshotId+"' is in use by volume 'vol-cloned'.", message)

	// Verify snapshot still exists
	result, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		SnapshotIds: []*string{snap.SnapshotId},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, result.Snapshots, 1)
}

// TestDeleteSnapshot_CloneAlreadyDeleting tests that a clone whose deletion was
// accepted no longer holds the snapshot, so deleting a restored resource and then
// its snapshot succeeds without waiting for the clone's teardown.
func TestDeleteSnapshot_CloneAlreadyDeleting(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	createTestVolume(t, svc, store, "vol-source", 50)
	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-source"),
	}, testAccountID)
	require.NoError(t, err)

	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID: "vol-cloned", CapacityGiB: 50, SnapshotID: *snap.SnapshotId,
		State: string(ebsprovider.VolumeStateDeleting),
	})

	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: snap.SnapshotId,
	}, testAccountID)
	require.NoError(t, err)

	_, err = svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		SnapshotIds: []*string{snap.SnapshotId},
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidSnapshotNotFound)
}

// A tenant snapshot is reachable only from the account that owns it, so a
// foreign volume document naming one is not consulted and cannot refuse it.
//
// Reaching another account takes an AMI that account may launch, and every
// creation path stamps ImageOwnerAlias with the creating account, which the
// launch check then requires the caller to match. Only a system AMI carries an
// alias anyone may launch, and promotion writes the snapshot under the global
// account before rewriting the alias, so that case is the whole-cluster branch.
// A foreign clone of a tenant snapshot needs cross-account EBS sharing, which
// is deliberately unimplemented.
func TestDeleteSnapshot_ForeignVolumeDocumentDoesNotRefuseATenantSnapshot(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	createTestVolume(t, svc, store, "vol-source", 50)
	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-source"),
	}, testAccountID)
	require.NoError(t, err)

	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID: "vol-foreign", TenantID: otherAccountID, CapacityGiB: 50, SnapshotID: *snap.SnapshotId,
	})

	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: snap.SnapshotId,
	}, testAccountID)
	require.NoError(t, err)
}

// A volume the caller owns is still named in the refusal.
func TestDeleteSnapshot_OwnVolumeIsNamedInTheRefusal(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	createTestVolume(t, svc, store, "vol-source", 50)
	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-source"),
	}, testAccountID)
	require.NoError(t, err)

	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID: "vol-own", CapacityGiB: 50, SnapshotID: *snap.SnapshotId,
	})
	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: snap.SnapshotId,
	}, testAccountID)
	code, message := clientErrorDetail(t, err)
	assert.Equal(t, awserrors.ErrorInvalidSnapshotInUse, code)
	assert.Equal(t, "The snapshot '"+*snap.SnapshotId+"' is in use by volume 'vol-own'.", message)
}

// The redaction still has a case to protect: a system snapshot does scan every
// account, and its refusal must not confirm another account's volume ID.
func TestDeleteSnapshot_SystemSnapshotRefusalDoesNotNameAForeignVolume(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	createTestVolumeForAccount(t, svc, store, "vol-system", 8, awsidentifiers.GlobalAccountID)
	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-system"),
	}, awsidentifiers.GlobalAccountID)
	require.NoError(t, err)

	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID: "vol-foreign", TenantID: otherAccountID, CapacityGiB: 8, SnapshotID: *snap.SnapshotId,
	})

	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: snap.SnapshotId,
	}, awsidentifiers.GlobalAccountID)
	code, message := clientErrorDetail(t, err)
	assert.Equal(t, awserrors.ErrorInvalidSnapshotInUse, code)
	assert.NotContains(t, message, "vol-foreign")
	assert.Equal(t, "The snapshot '"+*snap.SnapshotId+"' is in use by a volume.", message)
}

// TestDeleteSnapshot_InUseByRegisteredAMI tests that deleting a snapshot
// fails while an AMI's own CreateImage snapshot still names it, matching AWS.
func TestDeleteSnapshot_InUseByRegisteredAMI(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	createTestVolume(t, svc, store, "vol-source", 50)
	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-source"),
	}, testAccountID)
	require.NoError(t, err)

	require.NoError(t, svc.metadata.PutAMI(context.Background(), ebsmetadata.AMI{
		ImageID: "ami-registered", Name: "ct-ami", ImageOwnerAlias: testAccountID, SnapshotID: *snap.SnapshotId,
	}))

	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: snap.SnapshotId,
	}, testAccountID)
	require.Error(t, err)
	code, message := clientErrorDetail(t, err)
	assert.Equal(t, awserrors.ErrorInvalidSnapshotInUse, code)
	assert.Equal(t, "The snapshot "+*snap.SnapshotId+" is currently in use by ami-registered", message)

	// The provider and control-plane document both survive the refusal.
	result, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		SnapshotIds: []*string{snap.SnapshotId},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, result.Snapshots, 1)

	require.NoError(t, svc.metadata.DeleteAMI(context.Background(), "ami-registered"))
	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: snap.SnapshotId,
	}, testAccountID)
	require.NoError(t, err, "once the AMI is gone, the delete succeeds")
}

// TestDeleteSnapshot_InUseByRegisteredAMI_AnotherAccount tests that the AMI
// check is whole-cluster: a system AMI registered by a different account than
// the snapshot's owner still blocks the delete.
func TestDeleteSnapshot_InUseByRegisteredAMI_AnotherAccount(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	createTestVolume(t, svc, store, "vol-source", 50)
	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-source"),
	}, testAccountID)
	require.NoError(t, err)

	require.NoError(t, svc.metadata.PutAMI(context.Background(), ebsmetadata.AMI{
		ImageID: "ami-other-account", Name: "ct-system-ami",
		ImageOwnerAlias: otherAccountID, SnapshotID: *snap.SnapshotId,
	}))

	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: snap.SnapshotId,
	}, testAccountID)
	require.Error(t, err)
	code, message := clientErrorDetail(t, err)
	assert.Equal(t, awserrors.ErrorInvalidSnapshotInUse, code)
	assert.NotContains(t, message, "ami-other-account", "another account's AMI must not be named")
}

// TestDeleteSnapshot_NotFound tests deleting a non-existent snapshot.
func TestDeleteSnapshot_NotFound(t *testing.T) {
	t.Parallel()

	svc, _ := setupTestSnapshotService(t)

	_, err := svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: aws.String("snap-nonexistent"),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidSnapshotNotFound)
}

// TestDeleteSnapshot_MissingID tests deleting without snapshot ID.
func TestDeleteSnapshot_MissingID(t *testing.T) {
	t.Parallel()

	svc, _ := setupTestSnapshotService(t)

	_, err := svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameterValue)
}

// Without a provider a copy would need snapshot metadata under the new ID that
// the control plane cannot re-seal on an encrypted volume. Writing only the
// control-plane config produced a snapshot that described fine and then failed
// at attach, so this path refuses instead of producing one.
func TestCopySnapshot_UnsupportedWithoutProvider(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	createTestVolume(t, svc, store, "vol-1", 50)
	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-1"),
	}, testAccountID)
	require.NoError(t, err)

	// Drop the provider only for the copy: the source snapshot has to exist
	// for the refusal to be about the copy rather than about the source.
	svc.SetEBSProvider(nil)

	_, err = svc.CopySnapshot(context.Background(), &ec2.CopySnapshotInput{
		SourceSnapshotId: snap.SnapshotId,
		Description:      aws.String("Copied snapshot"),
	}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorUnsupportedOperation, err.Error())

	// The refusal must not leave a half-created snapshot behind.
	result, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, result.Snapshots, 1, "only the source snapshot should exist")
}

// TestCopySnapshot_WrongAccount tests that account B cannot copy account A's snapshot.
func TestCopySnapshot_WrongAccount(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	createTestVolume(t, svc, store, "vol-1", 50)
	_, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-1"),
	}, testAccountID)
	require.NoError(t, err)

	// Get the snapshot ID
	result, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	require.Len(t, result.Snapshots, 1)

	// Account B tries to copy account A's snapshot — not found, not refused:
	// the source is read under the caller's own prefix.
	_, err = svc.CopySnapshot(context.Background(), &ec2.CopySnapshotInput{
		SourceSnapshotId: result.Snapshots[0].SnapshotId,
	}, otherAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidSnapshotNotFound)
}

// TestCopySnapshot_NotFound tests copying a non-existent snapshot.
func TestCopySnapshot_NotFound(t *testing.T) {
	t.Parallel()

	svc, _ := setupTestSnapshotService(t)

	_, err := svc.CopySnapshot(context.Background(), &ec2.CopySnapshotInput{
		SourceSnapshotId: aws.String("snap-nonexistent"),
	}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidSnapshotNotFound)
}

// TestCopySnapshot_MissingSourceID tests copying without source snapshot ID.
func TestCopySnapshot_MissingSourceID(t *testing.T) {
	t.Parallel()

	svc, _ := setupTestSnapshotService(t)

	_, err := svc.CopySnapshot(context.Background(), &ec2.CopySnapshotInput{}, testAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidParameterValue)
}

// setupTestNATSKV creates a NATS JetStream test server and returns a KV bucket for testing.
func setupTestNATSKV(t *testing.T) jetstream.KeyValue {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	js := testutil.NewJetStream(t, nc)

	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{
		Bucket: KVBucketVolumeSnapshots,
	})
	require.NoError(t, err)
	return kv
}

// newRefService builds a service whose only wiring is the volume-snapshot
// index, which is all the ref tests touch. A nil kv is the disabled case.
func newRefService(kv jetstream.KeyValue) *SnapshotServiceImpl {
	if kv == nil {
		return &SnapshotServiceImpl{}
	}
	return &SnapshotServiceImpl{snapRefs: kvstore.Over[[]string](nil, kv, snapshotRefsConfig())}
}

func TestAddSnapshotRef(t *testing.T) {
	t.Parallel()

	kv := setupTestNATSKV(t)
	svc := newRefService(kv)

	require.NoError(t, svc.addSnapshotRef(t.Context(), "vol-1", "snap-a"))
	require.NoError(t, svc.addSnapshotRef(t.Context(), "vol-1", "snap-b"))

	entry, err := kv.Get(t.Context(), "vol-1")
	require.NoError(t, err)
	var snapshots []string
	require.NoError(t, json.Unmarshal(entry.Value(), &snapshots))
	assert.Equal(t, []string{"snap-a", "snap-b"}, snapshots)
}

func TestRemoveSnapshotRef(t *testing.T) {
	t.Parallel()

	kv := setupTestNATSKV(t)
	svc := newRefService(kv)

	require.NoError(t, svc.addSnapshotRef(t.Context(), "vol-1", "snap-a"))
	require.NoError(t, svc.addSnapshotRef(t.Context(), "vol-1", "snap-b"))

	// Remove one
	require.NoError(t, svc.removeSnapshotRef(t.Context(), "vol-1", "snap-a"))

	entry, err := kv.Get(t.Context(), "vol-1")
	require.NoError(t, err)
	var snapshots []string
	require.NoError(t, json.Unmarshal(entry.Value(), &snapshots))
	assert.Equal(t, []string{"snap-b"}, snapshots)

	// Remove last — key should be deleted
	require.NoError(t, svc.removeSnapshotRef(t.Context(), "vol-1", "snap-b"))

	_, err = kv.Get(t.Context(), "vol-1")
	assert.ErrorIs(t, err, jetstream.ErrKeyNotFound)
}

func TestRemoveSnapshotRef_NonExistentKey(t *testing.T) {
	t.Parallel()

	kv := setupTestNATSKV(t)
	svc := newRefService(kv)

	// Should not error on non-existent key
	require.NoError(t, svc.removeSnapshotRef(t.Context(), "vol-nonexistent", "snap-x"))
}

func TestRemoveSnapshotRefForCleanupSurvivesCancellation(t *testing.T) {
	t.Parallel()

	kv := setupTestNATSKV(t)
	svc := newRefService(kv)
	require.NoError(t, svc.addSnapshotRef(t.Context(), "vol-1", "snap-a"))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, svc.removeSnapshotRefForCleanup(ctx, "vol-1", "snap-a"))

	_, err := kv.Get(t.Context(), "vol-1")
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound)
}

func TestVolumeHasSnapshots(t *testing.T) {
	t.Parallel()

	kv := setupTestNATSKV(t)
	svc := newRefService(kv)

	// No entry → false
	has, err := svc.volumeHasSnapshots(t.Context(), "vol-1")
	require.NoError(t, err)
	assert.False(t, has)

	// Add one → true
	require.NoError(t, svc.addSnapshotRef(t.Context(), "vol-1", "snap-a"))
	has, err = svc.volumeHasSnapshots(t.Context(), "vol-1")
	require.NoError(t, err)
	assert.True(t, has)

	// Remove it → false
	require.NoError(t, svc.removeSnapshotRef(t.Context(), "vol-1", "snap-a"))
	has, err = svc.volumeHasSnapshots(t.Context(), "vol-1")
	require.NoError(t, err)
	assert.False(t, has)
}

func TestKVNilFallback(t *testing.T) {
	t.Parallel()

	svc := newRefService(nil)

	// All methods should be no-ops when KV is nil
	require.NoError(t, svc.addSnapshotRef(t.Context(), "vol-1", "snap-a"))
	require.NoError(t, svc.removeSnapshotRef(t.Context(), "vol-1", "snap-a"))
	has, err := svc.volumeHasSnapshots(t.Context(), "vol-1")
	require.NoError(t, err)
	assert.False(t, has)
}

func TestCreateSnapshot_WritesKVEntry(t *testing.T) {
	t.Parallel()

	kv := setupTestNATSKV(t)
	store := objectstore.NewMemoryObjectStore()
	cfg := &config.Config{
		Predastore: config.PredastoreConfig{
			Bucket:    "test-bucket",
			AccessKey: "test-owner-123",
		},
	}
	svc := NewSnapshotServiceImplWithStore(cfg, store, nil, kv)
	svc.SetEBSProvider(ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{}))

	volumeID := "vol-kvtest"
	createTestVolume(t, svc, store, volumeID, 10)

	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String(volumeID),
	}, testAccountID)
	require.NoError(t, err)

	// Verify KV entry exists
	has, err := svc.volumeHasSnapshots(t.Context(), volumeID)
	require.NoError(t, err)
	assert.True(t, has)

	// Verify snapshot ID is in the list
	entry, err := kv.Get(t.Context(), volumeID)
	require.NoError(t, err)
	var snapshots []string
	require.NoError(t, json.Unmarshal(entry.Value(), &snapshots))
	assert.Contains(t, snapshots, *snap.SnapshotId)
}

func TestDeleteSnapshot_RemovesKVEntry(t *testing.T) {
	t.Parallel()

	kv := setupTestNATSKV(t)
	store := objectstore.NewMemoryObjectStore()
	cfg := &config.Config{
		Predastore: config.PredastoreConfig{
			Bucket:    "test-bucket",
			AccessKey: "test-owner-123",
		},
	}
	svc := NewSnapshotServiceImplWithStore(cfg, store, nil, kv)
	svc.SetEBSProvider(ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{}))

	volumeID := "vol-kvdelete"
	createTestVolume(t, svc, store, volumeID, 10)

	snap, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String(volumeID),
	}, testAccountID)
	require.NoError(t, err)

	// Delete the snapshot
	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{
		SnapshotId: snap.SnapshotId,
	}, testAccountID)
	require.NoError(t, err)

	// KV should now be empty for this volume
	has, err := svc.volumeHasSnapshots(t.Context(), volumeID)
	require.NoError(t, err)
	assert.False(t, has)
}

// TestCreateSnapshot_CrossAccountVolumeRejected tests that snapshotting another account's volume is rejected.
func TestCreateSnapshot_CrossAccountVolumeRejected(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)

	// Create a volume owned by testAccountID (via TenantID)
	volumeID := "vol-owned-by-alpha"
	seedProviderVolume(t, svc, volumeID, 100)
	seedVolumeDocument(t, store, ebsmetadata.Volume{
		VolumeID:         volumeID,
		CapacityGiB:      100,
		TenantID:         testAccountID,
		AvailabilityZone: "us-east-1a",
	})

	// Another account tries to snapshot the volume — should fail
	_, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String(volumeID),
	}, otherAccountID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), awserrors.ErrorInvalidVolumeNotFound)

	// Same account can snapshot — should succeed
	result, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId: aws.String(volumeID),
	}, testAccountID)
	require.NoError(t, err)
	assert.Equal(t, testAccountID, *result.OwnerId)
}

// A volume with no owning account cannot be keyed, so the untenanted volume
// any caller used to be able to snapshot is not a state the store can hold.
func TestCreateSnapshot_UntenantedVolumeIsUnwritable(t *testing.T) {
	t.Parallel()

	_, store := setupTestSnapshotService(t)

	err := ebsmetadata.NewStore(store, "test-bucket").CreateVolume(context.Background(), ebsmetadata.Volume{
		VolumeID: "vol-untenanted", CapacityGiB: 50, AvailabilityZone: "us-east-1a",
	})
	require.Error(t, err)
}

// --- DescribeSnapshots filter tests ---

// createTestSnapshot creates a snapshot and returns its ID.
func createTestSnapshot(t *testing.T, svc *SnapshotServiceImpl, store *objectstore.MemoryObjectStore, volumeID string, sizeGiB int, tags map[string]string) string {
	t.Helper()
	createTestVolume(t, svc, store, volumeID, sizeGiB)

	tagSpecs := []*ec2.TagSpecification{}
	if len(tags) > 0 {
		ec2Tags := make([]*ec2.Tag, 0, len(tags))
		for k, v := range tags {
			ec2Tags = append(ec2Tags, &ec2.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		tagSpecs = append(tagSpecs, &ec2.TagSpecification{
			ResourceType: aws.String("snapshot"),
			Tags:         ec2Tags,
		})
	}

	result, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{
		VolumeId:          aws.String(volumeID),
		TagSpecifications: tagSpecs,
	}, testAccountID)
	require.NoError(t, err)
	return *result.SnapshotId
}

func TestDescribeSnapshots_FilterByStatus(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestSnapshot(t, svc, store, "vol-1", 10, nil)

	out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("status"), Values: []*string{aws.String("completed")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.Snapshots, 1)

	out, err = svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("status"), Values: []*string{aws.String("pending")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.Snapshots)
}

func TestDescribeSnapshots_FilterByVolumeId(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestSnapshot(t, svc, store, "vol-a", 10, nil)
	createTestSnapshot(t, svc, store, "vol-b", 20, nil)

	out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("volume-id"), Values: []*string{aws.String("vol-a")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.Snapshots, 1)
	assert.Equal(t, "vol-a", *out.Snapshots[0].VolumeId)
}

func TestDescribeSnapshots_FilterByVolumeSize(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestSnapshot(t, svc, store, "vol-small", 10, nil)
	createTestSnapshot(t, svc, store, "vol-big", 100, nil)

	out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("volume-size"), Values: []*string{aws.String("100")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.Snapshots, 1)
	assert.Equal(t, int64(100), *out.Snapshots[0].VolumeSize)
}

func TestDescribeSnapshots_FilterBySnapshotId(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	snapID := createTestSnapshot(t, svc, store, "vol-1", 10, nil)
	createTestSnapshot(t, svc, store, "vol-2", 20, nil)

	out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("snapshot-id"), Values: []*string{aws.String(snapID)}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.Snapshots, 1)
	assert.Equal(t, snapID, *out.Snapshots[0].SnapshotId)
}

func TestDescribeSnapshots_FilterByOwnerId(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestSnapshot(t, svc, store, "vol-1", 10, nil)

	out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("owner-id"), Values: []*string{aws.String(testAccountID)}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.Snapshots, 1)

	out, err = svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("owner-id"), Values: []*string{aws.String("999999999999")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.Snapshots)
}

func TestDescribeSnapshots_FilterMultipleValues_OR(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestSnapshot(t, svc, store, "vol-a", 10, nil)
	createTestSnapshot(t, svc, store, "vol-b", 20, nil)
	createTestSnapshot(t, svc, store, "vol-c", 30, nil)

	out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("volume-id"), Values: []*string{aws.String("vol-a"), aws.String("vol-c")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.Snapshots, 2)
}

func TestDescribeSnapshots_FilterMultipleFilters_AND(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestSnapshot(t, svc, store, "vol-a", 10, nil)
	createTestSnapshot(t, svc, store, "vol-b", 20, nil)

	// Both match
	out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("volume-id"), Values: []*string{aws.String("vol-a")}},
			{Name: aws.String("volume-size"), Values: []*string{aws.String("10")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.Snapshots, 1)

	// Mismatch
	out, err = svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("volume-id"), Values: []*string{aws.String("vol-a")}},
			{Name: aws.String("volume-size"), Values: []*string{aws.String("20")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.Snapshots)
}

func TestDescribeSnapshots_FilterUnknownName_Error(t *testing.T) {
	t.Parallel()

	svc, _ := setupTestSnapshotService(t)

	_, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("bogus-filter"), Values: []*string{aws.String("x")}},
		},
	}, testAccountID)
	assert.Error(t, err)
}

func TestDescribeSnapshots_FilterWildcard(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestSnapshot(t, svc, store, "vol-prod-1", 10, nil)
	createTestSnapshot(t, svc, store, "vol-staging-1", 20, nil)

	out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("volume-id"), Values: []*string{aws.String("vol-prod-*")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.Snapshots, 1)
}

func TestDescribeSnapshots_FilterNoResults(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestSnapshot(t, svc, store, "vol-1", 10, nil)

	out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("volume-id"), Values: []*string{aws.String("vol-nonexistent")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Empty(t, out.Snapshots)
}

func TestDescribeSnapshots_FilterByTag(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestSnapshot(t, svc, store, "vol-tagged", 10, map[string]string{"Env": "prod"})
	createTestSnapshot(t, svc, store, "vol-untagged", 20, nil)

	out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{
			{Name: aws.String("tag:Env"), Values: []*string{aws.String("prod")}},
		},
	}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.Snapshots, 1)
}

func TestDescribeSnapshots_FilterNoFilters(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestSnapshot(t, svc, store, "vol-1", 10, nil)
	createTestSnapshot(t, svc, store, "vol-2", 20, nil)

	out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, out.Snapshots, 2)
}

func TestCreateDeleteSnapshot_UsesInjectedProvider(t *testing.T) {
	t.Parallel()

	store := objectstore.NewMemoryObjectStore()
	cfg := &config.Config{Predastore: config.PredastoreConfig{Bucket: "test-bucket"}}
	svc := NewSnapshotServiceImplWithStore(cfg, store, nil)
	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	svc.SetEBSProvider(provider)
	require.NoError(t, svc.metadata.CreateVolume(context.Background(), ebsmetadata.Volume{
		VolumeID: "vol-provider", TenantID: testAccountID, CapacityGiB: 4, State: "available", AvailabilityZone: "us-east-1a", ProviderHandle: "memory://volume/vol-provider",
	}))
	_, err := provider.CreateVolume(context.Background(), ebsprovider.CreateVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-provider", CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 4 * 1024 * 1024 * 1024}, AvailabilityZone: "us-east-1a"})
	require.NoError(t, err)

	snapshot, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-provider")}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	cfgStored, err := svc.getSnapshotConfig(context.Background(), testAccountID, aws.StringValue(snapshot.SnapshotId))
	require.NoError(t, err)
	assert.Equal(t, "memory://snapshot/"+aws.StringValue(snapshot.SnapshotId), cfgStored.ProviderHandle)
	_, err = svc.DeleteSnapshot(context.Background(), &ec2.DeleteSnapshotInput{SnapshotId: snapshot.SnapshotId}, testAccountID)
	require.NoError(t, err)
}

// A provider-managed clone records its source snapshot only in ebsmetadata, so
// the legacy config.json scan cannot see it. Deleting the snapshot underneath
// one would strip chunks the clone still reads.
func TestDeleteSnapshot_Provider_BlockedByCloneRecordedInMetadata(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := objectstore.NewMemoryObjectStore()
	cfg := &config.Config{Predastore: config.PredastoreConfig{Bucket: "test-bucket"}}
	svc := NewSnapshotServiceImplWithStore(cfg, store, nil)
	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	svc.SetEBSProvider(provider)

	require.NoError(t, svc.metadata.CreateVolume(ctx, ebsmetadata.Volume{
		VolumeID: "vol-source", TenantID: testAccountID, CapacityGiB: 4,
		State: "available", AvailabilityZone: "us-east-1a", ProviderHandle: "memory://volume/vol-source",
	}))
	_, err := provider.CreateVolume(ctx, ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-source",
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 4 * 1024 * 1024 * 1024}, AvailabilityZone: "us-east-1a",
	})
	require.NoError(t, err)

	snapshot, err := svc.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-source")}, testAccountID)
	require.NoError(t, err)
	snapshotID := aws.StringValue(snapshot.SnapshotId)

	// The clone exists only as a control-plane document, as CreateVolume's
	// provider branch writes it.
	require.NoError(t, svc.metadata.CreateVolume(ctx, ebsmetadata.Volume{
		VolumeID: "vol-clone", TenantID: testAccountID, CapacityGiB: 4, State: "available",
		AvailabilityZone: "us-east-1a", SnapshotID: snapshotID, ProviderHandle: "memory://volume/vol-clone",
	}))

	_, err = svc.DeleteSnapshot(ctx, &ec2.DeleteSnapshotInput{SnapshotId: aws.String(snapshotID)}, testAccountID)
	assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorInvalidSnapshotInUse), "got %v", err)

	// Once the clone is gone the snapshot is deletable again.
	require.NoError(t, svc.metadata.DeleteVolume(ctx, testAccountID, "vol-clone"))
	_, err = svc.DeleteSnapshot(ctx, &ec2.DeleteSnapshotInput{SnapshotId: aws.String(snapshotID)}, testAccountID)
	require.NoError(t, err)
}

// snapshotMetadataFailingObjectStore fails PutObject for any snapshot document
// write and records the last such key, so a test can recover the randomly
// generated snapshot ID CreateSnapshot attempted to persist.
type snapshotMetadataFailingObjectStore struct {
	objectstore.ObjectStore

	attemptedKey string
}

// snapshotDocumentPrefix is where the store keys snapshot documents. Spelled
// out here so the fake matches only those writes, not the volume document
// CreateSnapshot reads through on the way.
const snapshotDocumentPrefix = "spinifex/ebsmetadata/v2/snapshots/"

func (s *snapshotMetadataFailingObjectStore) PutObject(ctx context.Context, input *s3.PutObjectInput) (*s3.PutObjectOutput, error) {
	key := aws.StringValue(input.Key)
	if strings.HasPrefix(key, snapshotDocumentPrefix) {
		s.attemptedKey = key
		return nil, errors.New("simulated metadata write failure")
	}
	return s.ObjectStore.PutObject(ctx, input)
}

// TestCreateSnapshot_Provider_RollbackOnMetadataWriteFailure: the pending
// document is written before the provider is called, so a failed write leaves
// no provider snapshot behind to orphan.
func TestCreateSnapshot_Provider_RollbackOnMetadataWriteFailure(t *testing.T) {
	t.Parallel()

	store := &snapshotMetadataFailingObjectStore{ObjectStore: objectstore.NewMemoryObjectStore()}
	cfg := &config.Config{Predastore: config.PredastoreConfig{Bucket: "test-bucket"}}
	svc := NewSnapshotServiceImplWithStore(cfg, store, nil)
	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{})
	svc.SetEBSProvider(provider)

	require.NoError(t, svc.metadata.CreateVolume(context.Background(), ebsmetadata.Volume{
		VolumeID: "vol-rollback", TenantID: testAccountID, CapacityGiB: 4, State: "available",
		AvailabilityZone: "us-east-1a", ProviderHandle: "memory://volume/vol-rollback",
	}))
	_, err := provider.CreateVolume(context.Background(), ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-rollback",
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 4 * 1024 * 1024 * 1024}, AvailabilityZone: "us-east-1a",
	})
	require.NoError(t, err)

	_, err = svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-rollback")}, testAccountID)
	require.EqualError(t, err, awserrors.ErrorServerInternal)
	require.NotEmpty(t, store.attemptedKey, "the snapshot metadata write must have been attempted")

	snapshotID := strings.TrimSuffix(path.Base(store.attemptedKey), ".json")
	_, err = provider.GetVolume(context.Background(), ebsprovider.GetVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-rollback"})
	require.NoError(t, err, "the source volume must be unaffected by the failed create")

	// The ID is free on another source volume only if the provider never took
	// it: MemoryProvider refuses a held ID on a different volume.
	_, err = provider.CreateVolume(context.Background(), ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: "vol-rollback-check", CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 1 * 1024 * 1024 * 1024},
	})
	require.NoError(t, err)
	_, err = provider.CreateSnapshot(context.Background(), ebsprovider.CreateSnapshotRequest{
		Versioned: ebsprovider.NewVersioned(), SnapshotID: snapshotID, VolumeID: "vol-rollback-check",
	})
	require.NoError(t, err, "a failed document write must leave no provider snapshot")
}

// providerSnapshotService builds a snapshot service backed by the memory
// provider with one volume registered, ready to snapshot.
func providerSnapshotService(t *testing.T, volumeID string) (*SnapshotServiceImpl, *ebsprovider.MemoryProvider) {
	t.Helper()
	store := objectstore.NewMemoryObjectStore()
	cfg := &config.Config{Predastore: config.PredastoreConfig{Bucket: "test-bucket"}}
	svc := NewSnapshotServiceImplWithStore(cfg, store, nil)
	provider := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{SnapshotCopy: true})
	svc.SetEBSProvider(provider)
	require.NoError(t, svc.metadata.CreateVolume(context.Background(), ebsmetadata.Volume{
		VolumeID: volumeID, TenantID: testAccountID, CapacityGiB: 4, State: "available",
		AvailabilityZone: "us-east-1a", ProviderHandle: "memory://volume/" + volumeID,
	}))
	_, err := provider.CreateVolume(context.Background(), ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID,
		CapacityRange:    ebsprovider.CapacityRange{RequiredBytes: 4 * 1024 * 1024 * 1024},
		AvailabilityZone: "us-east-1a",
	})
	require.NoError(t, err)
	return svc, provider
}

// The copy must exist in the provider under its own ID, not just as a
// control-plane document. That gap is what made the previous implementation
// describe a snapshot that failed at attach.
func TestCopySnapshot_Provider_CreatesBackendSnapshot(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, provider := providerSnapshotService(t, "vol-copysrc")

	src, err := svc.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-copysrc")}, testAccountID)
	require.NoError(t, err)

	out, err := svc.CopySnapshot(ctx, &ec2.CopySnapshotInput{
		SourceSnapshotId: src.SnapshotId, Description: aws.String("copied"),
	}, testAccountID)
	require.NoError(t, err)
	require.NotNil(t, out.SnapshotId)
	newID := aws.StringValue(out.SnapshotId)
	assert.NotEqual(t, aws.StringValue(src.SnapshotId), newID)

	got, ok := provider.Snapshot(newID)
	require.True(t, ok, "the copy must exist in the provider, not only in the control plane")
	assert.Equal(t, "vol-copysrc", got.SourceVolumeID)

	stored, err := svc.getSnapshotConfig(context.Background(), testAccountID, newID)
	require.NoError(t, err)
	assert.Equal(t, "vol-copysrc", stored.VolumeID)
	assert.Equal(t, "copied", stored.Description)
	assert.Equal(t, testAccountID, stored.OwnerID)
}

// Both the copy and its source must describe. This service is built without
// JetStream, so it covers the control-plane documents only — the snapshot-ref
// rollback needs a KV-backed service and is not exercised here.
func TestCopySnapshot_Provider_CopyAndSourceBothDescribe(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, _ := providerSnapshotService(t, "vol-copyref")

	src, err := svc.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-copyref")}, testAccountID)
	require.NoError(t, err)
	out, err := svc.CopySnapshot(ctx, &ec2.CopySnapshotInput{SourceSnapshotId: src.SnapshotId}, testAccountID)
	require.NoError(t, err)

	listed, err := svc.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	ids := make([]string, 0, len(listed.Snapshots))
	for _, s := range listed.Snapshots {
		ids = append(ids, aws.StringValue(s.SnapshotId))
	}
	assert.Contains(t, ids, aws.StringValue(out.SnapshotId))
	assert.Contains(t, ids, aws.StringValue(src.SnapshotId))
}

// The copy inherits the source description when the caller supplies none,
// rather than landing with an empty one.
func TestCopySnapshot_Provider_InheritsSourceDescription(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, _ := providerSnapshotService(t, "vol-copydesc")

	src, err := svc.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{
		VolumeId: aws.String("vol-copydesc"), Description: aws.String("original text"),
	}, testAccountID)
	require.NoError(t, err)

	out, err := svc.CopySnapshot(ctx, &ec2.CopySnapshotInput{SourceSnapshotId: src.SnapshotId}, testAccountID)
	require.NoError(t, err)
	stored, err := svc.getSnapshotConfig(context.Background(), testAccountID, aws.StringValue(out.SnapshotId))
	require.NoError(t, err)
	assert.Equal(t, "original text", stored.Description)
}

// A provider failure must leave nothing behind: no control-plane document and
// no entry in the volume's snapshot list.
func TestCopySnapshot_Provider_FailureLeavesNothingBehind(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, provider := providerSnapshotService(t, "vol-copyfail")

	src, err := svc.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-copyfail")}, testAccountID)
	require.NoError(t, err)

	svc.SetEBSProvider(&copyFailingProvider{EBSProvider: provider})
	_, err = svc.CopySnapshot(ctx, &ec2.CopySnapshotInput{SourceSnapshotId: src.SnapshotId}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorServerInternal, err.Error())

	listed, err := svc.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, listed.Snapshots, 1, "only the source snapshot should exist")
}

// Ownership is checked before the copy runs, so another tenant's snapshot is
// refused rather than duplicated into the caller's account.
func TestCopySnapshot_Provider_ForeignSnapshotRefused(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, provider := providerSnapshotService(t, "vol-copyown")

	src, err := svc.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-copyown")}, testAccountID)
	require.NoError(t, err)

	_, err = svc.CopySnapshot(ctx, &ec2.CopySnapshotInput{SourceSnapshotId: src.SnapshotId}, "999988887777")
	assertSnapshotNotFound(t, err, aws.StringValue(src.SnapshotId))

	_, ok := provider.Snapshot(aws.StringValue(src.SnapshotId))
	require.True(t, ok, "the source must survive a refused copy")
}

// A provider that cannot copy in place answers UnsupportedOperation, and the
// refusal leaves no copy behind in the control plane.
func TestCopySnapshot_Provider_WithoutSnapshotCopyIsUnsupported(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, provider := providerSnapshotService(t, "vol-copyunsup")

	src, err := svc.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-copyunsup")}, testAccountID)
	require.NoError(t, err)

	svc.SetEBSProvider(&noCopyProvider{EBSProvider: provider})
	_, err = svc.CopySnapshot(ctx, &ec2.CopySnapshotInput{SourceSnapshotId: src.SnapshotId}, testAccountID)
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorUnsupportedOperation, err.Error())

	listed, err := svc.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	assert.Len(t, listed.Snapshots, 1, "only the source snapshot should exist")
}

// noCopyProvider refuses CopySnapshot as a provider without SnapshotCopy does.
type noCopyProvider struct {
	ebsprovider.EBSProvider
}

func (p *noCopyProvider) CopySnapshot(context.Context, ebsprovider.CopySnapshotRequest) (*ebsprovider.Snapshot, error) {
	return nil, ebsprovider.ErrUnsupportedCapability
}

// copyFailingProvider fails only CopySnapshot, leaving every other operation
// intact so the rollback path is what the test exercises.
type copyFailingProvider struct {
	ebsprovider.EBSProvider
}

func (p *copyFailingProvider) CopySnapshot(context.Context, ebsprovider.CopySnapshotRequest) (*ebsprovider.Snapshot, error) {
	return nil, errors.New("provider copy failed")
}

// Concurrent adds against one volume must not lose a reference, which is what
// the CAS loop exists to prevent.
func TestAddSnapshotRefConcurrentNoLostUpdates(t *testing.T) {
	t.Parallel()

	kv := setupTestNATSKV(t)
	svc := newRefService(kv)

	const refs = 16
	var wg sync.WaitGroup
	errs := make([]error, refs)
	for i := range refs {
		wg.Go(func() {
			errs[i] = svc.addSnapshotRef(t.Context(), "vol-1", "snap-"+strconv.Itoa(i))
		})
	}
	wg.Wait()
	require.NoError(t, errors.Join(errs...))

	entry, err := kv.Get(t.Context(), "vol-1")
	require.NoError(t, err)
	var snapshots []string
	require.NoError(t, json.Unmarshal(entry.Value(), &snapshots))
	assert.Len(t, snapshots, refs)
}

// Removing the last reference takes the key with it, so a volume that has lost
// every snapshot leaves nothing behind for volumeHasSnapshots to read.
func TestRemoveSnapshotRefDropsTheEmptiedKey(t *testing.T) {
	t.Parallel()

	kv := setupTestNATSKV(t)
	svc := newRefService(kv)

	require.NoError(t, svc.addSnapshotRef(t.Context(), "vol-1", "snap-a"))
	require.NoError(t, svc.removeSnapshotRef(t.Context(), "vol-1", "snap-a"))

	_, err := kv.Get(t.Context(), "vol-1")
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound, "the emptied index key must be gone")

	has, err := svc.volumeHasSnapshots(t.Context(), "vol-1")
	require.NoError(t, err)
	assert.False(t, has)
}

// dropEmptySnapshotRefs leaves a key that is no longer empty alone, so a volume
// that gained a snapshot after the check keeps its index.
func TestDropEmptySnapshotRefsLeavesANonEmptyKey(t *testing.T) {
	t.Parallel()

	kv := setupTestNATSKV(t)
	svc := newRefService(kv)

	require.NoError(t, svc.addSnapshotRef(t.Context(), "vol-1", "snap-b"))
	require.NoError(t, svc.dropEmptySnapshotRefs(t.Context(), "vol-1"))

	entry, err := kv.Get(t.Context(), "vol-1")
	require.NoError(t, err)
	var snapshots []string
	require.NoError(t, json.Unmarshal(entry.Value(), &snapshots))
	assert.Equal(t, []string{"snap-b"}, snapshots)
}

// The empty-key delete is guarded on the revision the emptiness was read at, so
// an add landing between that read and the delete keeps its reference. An
// unguarded delete drops it, and volumeHasSnapshots then reports no snapshots
// for a volume that has one — which is what DeleteVolume gates on.
func TestDropEmptySnapshotRefsDoesNotDropAConcurrentAdd(t *testing.T) {
	t.Parallel()

	kv := setupTestNATSKV(t)
	svc := newRefService(kv)

	// Repeated because the losing interleaving is a window, not a certainty.
	// The 200 rounds run as 8 workers on separate keys.
	for w := range 8 {
		t.Run("worker-"+strconv.Itoa(w), func(t *testing.T) {
			t.Parallel()
			for i := range 25 {
				volume := "vol-" + strconv.Itoa(w) + "-" + strconv.Itoa(i)
				_, err := kv.Put(t.Context(), volume, []byte("[]"))
				require.NoError(t, err)

				start := make(chan struct{})
				var wg sync.WaitGroup
				var dropErr, addErr error
				wg.Go(func() {
					<-start
					dropErr = svc.dropEmptySnapshotRefs(t.Context(), volume)
				})
				wg.Go(func() {
					<-start
					addErr = svc.addSnapshotRef(t.Context(), volume, "snap-b")
				})
				close(start)
				wg.Wait()
				require.NoError(t, dropErr)
				require.NoError(t, addErr)

				has, err := svc.volumeHasSnapshots(t.Context(), volume)
				require.NoError(t, err)
				assert.True(t, has, "%s: the concurrent add was dropped by the empty-key delete", volume)
			}
		})
	}
}

// createFailingProvider fails only CreateSnapshot, with err.
type createFailingProvider struct {
	ebsprovider.EBSProvider

	err error
}

func (p *createFailingProvider) CreateSnapshot(context.Context, ebsprovider.CreateSnapshotRequest) (*ebsprovider.Snapshot, error) {
	return nil, p.err
}

// A provider that cannot snapshot a volume while it is attached refuses it
// as in use, which the client can act on by detaching the volume first.
func TestCreateSnapshot_ProviderVolumeInUseIsIncorrectState(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestVolume(t, svc, store, "vol-create-inuse", 10)
	svc.SetEBSProvider(&createFailingProvider{EBSProvider: svc.provider,
		err: &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeVolumeInUse, Message: "published"}})

	_, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-create-inuse")}, testAccountID)

	code, message := clientErrorDetail(t, err)
	assert.Equal(t, awserrors.ErrorIncorrectState, code)
	assert.Contains(t, message, "vol-create-inuse")
	assert.Contains(t, message, "Detach")
}

// A failure that is not a refusal may follow an accepted call, so after its
// repeat fails the same way the request is internal and the snapshot is left
// pending for the reaper rather than removed.
func TestCreateSnapshot_ProviderFailureMapsToSpecificError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
	}{
		{"provider unavailable", &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeUnavailable, Message: "held by node-2"}},
		{"internal failure", &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeInternal, Message: "boom"}},
		{"transport failure", errors.New("connection reset")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, store := setupTestSnapshotService(t)
			createTestVolume(t, svc, store, "vol-create-fail", 10)
			svc.SetEBSProvider(&createFailingProvider{EBSProvider: svc.provider, err: tc.err})

			_, err := svc.CreateSnapshot(context.Background(), &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-create-fail")}, testAccountID)
			require.Error(t, err)
			assert.Equal(t, awserrors.ErrorServerInternal, err.Error())
			docs, err := svc.metadata.ListAllSnapshotsStrict(context.Background())
			require.NoError(t, err)
			require.Len(t, docs, 1)
			assert.Equal(t, "pending", docs[0].State)
		})
	}
}

func TestDescribeSnapshots_FilterByTagKeyAndTagValue(t *testing.T) {
	svc, store := setupTestSnapshotService(t)
	tagged := createTestSnapshot(t, svc, store, "vol-tagged", 10, map[string]string{"Keep": "x"})
	createTestSnapshot(t, svc, store, "vol-other", 20, map[string]string{"Other": "y"})

	tests := []struct {
		name, filter, value string
		want                []string
	}{
		{"tag-key match", "tag-key", "Keep", []string{tagged}},
		{"tag-value match", "tag-value", "x", []string{tagged}},
		{"tag-key miss", "tag-key", "Missing", nil},
		{"tag-value miss", "tag-value", "x-missing", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := svc.DescribeSnapshots(context.Background(), &ec2.DescribeSnapshotsInput{
				Filters: []*ec2.Filter{{Name: aws.String(tt.filter), Values: []*string{aws.String(tt.value)}}},
			}, testAccountID)
			require.NoError(t, err)
			var got []string
			for _, s := range out.Snapshots {
				got = append(got, *s.SnapshotId)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// AWS reports StorageTier standard on every described snapshot, by listing or
// by ID, and none on CreateSnapshot's answer.
func TestDescribeSnapshots_ReportsStandardStorageTier(t *testing.T) {
	t.Parallel()

	svc, store := setupTestSnapshotService(t)
	createTestVolume(t, svc, store, "vol-1", 50)

	created, err := svc.CreateSnapshot(t.Context(), &ec2.CreateSnapshotInput{VolumeId: aws.String("vol-1")}, testAccountID)
	require.NoError(t, err)
	assert.Nil(t, created.StorageTier)

	listed, err := svc.DescribeSnapshots(t.Context(), &ec2.DescribeSnapshotsInput{}, testAccountID)
	require.NoError(t, err)
	require.Len(t, listed.Snapshots, 1)
	assert.Equal(t, "standard", aws.StringValue(listed.Snapshots[0].StorageTier))

	byID, err := svc.DescribeSnapshots(t.Context(), &ec2.DescribeSnapshotsInput{SnapshotIds: []*string{created.SnapshotId}}, testAccountID)
	require.NoError(t, err)
	require.Len(t, byID.Snapshots, 1)
	assert.Equal(t, "standard", aws.StringValue(byID.Snapshots[0].StorageTier))
}

func (s *snapshotMetadataFailingObjectStore) PutObjectIf(ctx context.Context, input *s3.PutObjectInput, cond objectstore.WriteCondition) (*s3.PutObjectOutput, error) {
	return s.ObjectStore.(objectstore.ConditionalPutter).PutObjectIf(ctx, input, cond)
}
