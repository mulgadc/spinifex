package snapshot

import (
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/ec2/ebs/metadata"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fencedList = `["` + ebsmetadata.SnapshotIndexDeleteFence + `"]`

func (f *pendingFixture) markVolumeDeleting() {
	f.t.Helper()
	volume, err := f.metadata.GetVolume(f.t.Context(), testAccountID, pendingVolumeID)
	require.NoError(f.t, err)
	volume.State = string(ebsprovider.VolumeStateDeleting)
	require.NoError(f.t, f.metadata.PutVolume(f.t.Context(), volume))
}

func (f *pendingFixture) fenceVolume() {
	f.t.Helper()
	_, err := f.refs.Put(f.t.Context(), pendingVolumeID, []byte(fencedList))
	require.NoError(f.t, err)
}

func (f *pendingFixture) assertNoSnapshotTaken() {
	f.t.Helper()
	assert.Zerof(f.t, f.provider.creates, "ADR-0003:S2: no provider snapshot may be taken of a volume being deleted (snapshot/service_impl.go createSnapshot)")
	for _, doc := range f.docs() {
		assert.Truef(f.t, doc.Hidden(), "ADR-0003:S2: a refused snapshot leaves no visible document, found %s", doc.SnapshotID)
	}
	ids, _ := ebsmetadata.SnapshotIDsOf(f.refsOf(pendingVolumeID))
	assert.Emptyf(f.t, ids, "ADR-0003:S2: a refused snapshot leaves no index entry")
}

// Verifies: ADR-0003:S2. A delete "prevents new dependants": once DeleteVolume
// has recorded the volume deleting, the reclaim reaper deletes its chunks, so
// a snapshot taken then would name data that is about to go.
func TestS2_CreateSnapshotRefusesADeletingVolume(t *testing.T) {
	f := newPendingFixture(t)
	f.markVolumeDeleting()

	_, err := f.create(f.node(nodeA))
	require.Errorf(t, err, "ADR-0003:S2: CreateSnapshot must refuse a deleting volume (snapshot/service_impl.go CreateSnapshot: refuse State==deleting)")
	code, _ := clientErrorDetail(t, err)
	assert.Equal(t, awserrors.ErrorIncorrectState, code)
	f.assertNoSnapshotTaken()
}

// Verifies: ADR-0003:S2. DeleteVolume fences the volume's index key after
// CreateSnapshot read the volume as available: the reference write sees the
// fence, and the snapshot backs out before the provider is called.
func TestS2_CreateSnapshotBacksOutOfAFencedVolume(t *testing.T) {
	f := newPendingFixture(t)
	svc := f.node(nodeA)
	svc.crashAt = func(step createStep) bool {
		if step == stepRecorded {
			f.fenceVolume()
		}
		return false
	}

	_, err := f.create(svc)
	require.Errorf(t, err, "ADR-0003:S2: the reference write must refuse a fenced key (snapshot/service_impl.go addSnapshotRef)")
	code, _ := clientErrorDetail(t, err)
	assert.Equal(t, awserrors.ErrorIncorrectState, code)
	f.assertNoSnapshotTaken()
	_, fenced := ebsmetadata.SnapshotIDsOf(f.refsOf(pendingVolumeID))
	assert.True(t, fenced, "the fence stays for the reclaim reaper")
}

// Verifies: ADR-0003:S2. A create that crashed before its reference leaves a
// pending document; once the volume is fenced the reaper marks it error and
// never repeats the create.
func TestS2_PendingSnapshotOfAFencedVolumeErrors(t *testing.T) {
	f := newPendingFixture(t)
	f.dependentProvider()
	f.seedDoc(ebsmetadata.Snapshot{
		SnapshotID: "snap-fenced0000001", VolumeID: pendingVolumeID, OwnerID: testAccountID,
		State: snapshotStatePending, VolumeSize: 4, AmbiguousCreate: true,
	}, false)
	f.fenceVolume()

	f.sweep(f.node(nodeA))
	doc, ok := f.doc("snap-fenced0000001")
	require.True(t, ok)
	assert.Equalf(t, snapshotStateError, doc.State, "ADR-0003:S2: a snapshot of a fenced volume can never be restorable (snapshot/pending_reaper.go repeat)")
	assert.Zerof(t, f.provider.creates, "ADR-0003:S2: the reaper must not repeat a create on a fenced volume")
}

// Verifies: ADR-0003:S2. The reclaim reaper has deleted the volume and its
// fence before a pending snapshot of it is recovered: the repeat cannot make
// a snapshot of a volume the provider no longer holds, and it errors.
func TestS2_PendingSnapshotOfAReclaimedVolumeErrors(t *testing.T) {
	f := newPendingFixture(t)
	f.seedDoc(ebsmetadata.Snapshot{
		SnapshotID: "snap-reclaimed00001", VolumeID: pendingVolumeID, OwnerID: testAccountID,
		State: snapshotStatePending, VolumeSize: 4, AmbiguousCreate: true,
	}, false)
	require.NoError(t, f.metadata.DeleteVolume(t.Context(), testAccountID, pendingVolumeID))
	require.NoError(t, f.mem.DeleteVolume(t.Context(), ebsprovider.DeleteVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: pendingVolumeID}))

	f.sweep(f.node(nodeA))
	doc, ok := f.doc("snap-reclaimed00001")
	require.True(t, ok)
	assert.Equal(t, snapshotStateError, doc.State)
	_, held := f.mem.Snapshot("snap-reclaimed00001")
	assert.Falsef(t, held, "ADR-0003:S2: no provider snapshot of a reclaimed volume exists")
}

// Verifies: ADR-0003:S2. The provider reports a completed snapshot whose
// source volume was reclaimed: recovery marks it error, not completed.
func TestS2_RecoveredSnapshotOfAReclaimedVolumeIsNotCompleted(t *testing.T) {
	f := newPendingFixture(t)
	f.dependentProvider()
	f.seedDoc(ebsmetadata.Snapshot{
		SnapshotID: "snap-reclaimedok01", VolumeID: pendingVolumeID, OwnerID: testAccountID,
		State: snapshotStatePending, VolumeSize: 4, AmbiguousCreate: true,
	}, false)
	providerSnapshot(f, "snap-reclaimedok01")
	require.NoError(t, f.metadata.DeleteVolume(t.Context(), testAccountID, pendingVolumeID))
	require.NoError(t, f.mem.DeleteVolume(t.Context(), ebsprovider.DeleteVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: pendingVolumeID}))

	f.sweep(f.node(nodeA))
	doc, ok := f.doc("snap-reclaimedok01")
	require.True(t, ok)
	assert.Equalf(t, snapshotStateError, doc.State, "ADR-0003:S2: a snapshot whose source chunks are gone is never completed (snapshot/pending_reaper.go write)")
	ids, _ := ebsmetadata.SnapshotIDsOf(f.refsOf(pendingVolumeID))
	assert.Empty(t, ids)
}

// Verifies: ADR-0003:S2. Recovery on a volume recorded deleting before fences
// existed marks the snapshot error without adding a reference, so the
// volume's reclaim is not held up.
func TestS2_RecoveryOnADeletingVolumeAddsNoReference(t *testing.T) {
	f := newPendingFixture(t)
	f.dependentProvider()
	f.seedDoc(ebsmetadata.Snapshot{
		SnapshotID: "snap-unfenced00001", VolumeID: pendingVolumeID, OwnerID: testAccountID,
		State: snapshotStatePending, VolumeSize: 4, AmbiguousCreate: true,
	}, false)
	f.markVolumeDeleting()

	f.sweep(f.node(nodeA))
	doc, ok := f.doc("snap-unfenced00001")
	require.True(t, ok)
	assert.Equal(t, snapshotStateError, doc.State)
	ids, _ := ebsmetadata.SnapshotIDsOf(f.refsOf(pendingVolumeID))
	assert.Emptyf(t, ids, "ADR-0003:S2: an error snapshot of a deleting volume must not block its reclaim")
	assert.Zero(t, f.provider.creates)
}

// Verifies: ADR-0003:S2. CreateSnapshot read the volume before its delete,
// and the reclaim finished, removing the volume and its fence, before the
// reference write. The write finds no fence, so the source is checked again
// after it, and the snapshot backs out before the provider is called.
func TestS2_CreateSnapshotAfterItsVolumeIsReclaimedBacksOut(t *testing.T) {
	f := newPendingFixture(t)
	svc := f.node(nodeA)
	svc.crashAt = func(step createStep) bool {
		if step == stepRecorded {
			require.NoError(t, f.metadata.DeleteVolume(t.Context(), testAccountID, pendingVolumeID))
			require.NoError(t, f.mem.DeleteVolume(t.Context(), ebsprovider.DeleteVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: pendingVolumeID}))
		}
		return false
	}

	_, err := f.create(svc)
	require.Errorf(t, err, "ADR-0003:S2: a reference added after the volume was reclaimed must not admit the snapshot (snapshot/service_impl.go createSnapshot)")
	code, _ := clientErrorDetail(t, err)
	assert.Equal(t, awserrors.ErrorIncorrectState, code)
	f.assertNoSnapshotTaken()
}

// dependentProvider makes the fixture's provider one whose snapshots name the
// source volume's data, as viperblock's do. Call before f.node.
func (f *pendingFixture) dependentProvider() {
	f.t.Helper()
	mem := ebsprovider.NewMemoryProvider(ebsprovider.Capabilities{SnapshotDependsOnSource: true})
	_, err := mem.CreateVolume(f.t.Context(), ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: pendingVolumeID,
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 4 << 30},
	})
	require.NoError(f.t, err)
	f.mem, f.provider = mem, &scriptedProvider{MemoryProvider: mem}
}

// Verifies: ADR-0003:S2. A provider whose backups are independent copies (OCI,
// qemu-nbd) still holds a usable backup after its source is deleted, so
// recovery completes it.
func TestS2_RecoveredBackupOfAnIndependentProviderStaysCompleted(t *testing.T) {
	f := newPendingFixture(t)
	f.seedDoc(ebsmetadata.Snapshot{
		SnapshotID: "snap-independent01", VolumeID: pendingVolumeID, OwnerID: testAccountID,
		State: snapshotStatePending, VolumeSize: 4, AmbiguousCreate: true,
	}, false)
	providerSnapshot(f, "snap-independent01")
	require.NoError(t, f.metadata.DeleteVolume(t.Context(), testAccountID, pendingVolumeID))
	require.NoError(t, f.mem.DeleteVolume(t.Context(), ebsprovider.DeleteVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: pendingVolumeID}))

	f.sweep(f.node(nodeA))
	doc, ok := f.doc("snap-independent01")
	require.True(t, ok)
	assert.Equalf(t, ebsmetadata.SnapshotStateCompleted, doc.State, "Q-66: an independent provider's completed backup survives its source (snapshot/pending_reaper.go)")
	ids, _ := ebsmetadata.SnapshotIDsOf(f.refsOf(pendingVolumeID))
	assert.Empty(t, ids, "a gone source gains no reference")
}

// Verifies: ADR-0003:S2. While a create holds the snapshot's claim, recovery
// restores no reference: the create's rollback could remove the document,
// and a reference left behind would block DeleteVolume for good.
func TestS2_RecoveryRestoresNoReferenceWithoutTheClaim(t *testing.T) {
	f := newPendingFixture(t)
	f.seedDoc(ebsmetadata.Snapshot{
		SnapshotID: "snap-claimheld0001", VolumeID: pendingVolumeID, OwnerID: testAccountID,
		State: snapshotStatePending, VolumeSize: 4, AmbiguousCreate: true,
	}, false)
	f.holdClaim(nodeB, "snap-claimheld0001")

	f.sweep(f.node(nodeA))
	ids, _ := ebsmetadata.SnapshotIDsOf(f.refsOf(pendingVolumeID))
	assert.Emptyf(t, ids, "ADR-0003:S2: recovery restores a reference only under the snapshot's claim (snapshot/pending_reaper.go settle)")
}

// Verifies: ADR-0003:S2. An independent provider may still accept an earlier,
// unanswered create; a fenced source blocks a new create but leaves the
// snapshot pending for the provider's answer.
func TestS2_IndependentAmbiguousCreateOnAFencedSourceStaysPending(t *testing.T) {
	f := newPendingFixture(t)
	f.seedDoc(ebsmetadata.Snapshot{
		SnapshotID: "snap-latecreate001", VolumeID: pendingVolumeID, OwnerID: testAccountID,
		State: snapshotStatePending, VolumeSize: 4, AmbiguousCreate: true,
	}, false)
	f.fenceVolume()

	f.sweep(f.node(nodeA))
	doc, ok := f.doc("snap-latecreate001")
	require.True(t, ok)
	assert.Equal(t, snapshotStatePending, doc.State)
	assert.Zero(t, f.provider.creates)
}

// Verifies: ADR-0003:S2. A deleting volume whose snapshot already holds its
// reference keeps its data, because the reference blocks reclaim; recovery
// follows the provider rather than marking the snapshot error.
func TestS2_RecoveryWithAnExistingReferenceFollowsTheProvider(t *testing.T) {
	f := newPendingFixture(t)
	f.dependentProvider()
	f.seedDoc(ebsmetadata.Snapshot{
		SnapshotID: "snap-heldref000001", VolumeID: pendingVolumeID, OwnerID: testAccountID,
		State: snapshotStatePending, VolumeSize: 4, AmbiguousCreate: true,
	}, true)
	providerSnapshot(f, "snap-heldref000001")
	f.markVolumeDeleting()

	f.sweep(f.node(nodeA))
	doc, ok := f.doc("snap-heldref000001")
	require.True(t, ok)
	assert.Equal(t, ebsmetadata.SnapshotStateCompleted, doc.State)
}
