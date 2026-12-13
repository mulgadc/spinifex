package daemon

import (
	"context"
	"strconv"
	"testing"
	"time"

	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reconcilerFixture extends the shared ENI hot-plug fixture with the VM's
// AccountID set (the reconciler skips account-less legacy VMs) and a built
// reconciler whose staleness threshold the test can drive.
func newReconcilerFixture(t *testing.T) (*eniHotPlugFixture, *eniReconciler) {
	t.Helper()
	f := newENIHotPlugFixture(t)
	f.vmInst.AccountID = testAccountID
	r := f.daemon.newENIReconciler()
	require.NotNil(t, r)
	return f, r
}

// seedAttached marks the fixture ENI attached to the VM in KV with the given
// transition state, then optionally materializes the guest device + in-memory
// slot so the reconciler observes a "present" device.
func seedAttached(t *testing.T, f *eniHotPlugFixture, status string, slot int, age time.Duration, force, seedDevice bool) {
	t.Helper()
	_, err := f.daemon.vpcService.AttachENI(testAccountID, f.eniID, f.vmInst.ID, int64(slot))
	require.NoError(t, err)
	require.NoError(t, f.daemon.vpcService.UpdateENI(testAccountID, f.eniID, func(r *ec2vpc.ENIRecord) {
		r.AttachmentStatus = status
		r.HotPlugSlot = slot
		r.DetachForce = force
		r.AttachmentStateAt = time.Now().Add(-age)
	}))
	if seedDevice {
		require.NoError(t, f.stub.DeviceAdd(map[string]any{"id": "net-eni-" + strconv.Itoa(slot)}))
		require.NoError(t, f.stub.NetdevAdd(map[string]any{"id": "hostnet-eni-" + strconv.Itoa(slot)}))
		f.daemon.vmMgr.AdoptENISlot(f.vmInst, f.eniID, slot)
	}
}

func eniStatus(t *testing.T, f *eniHotPlugFixture) ec2vpc.ENIRecord {
	t.Helper()
	rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
	require.NoError(t, err)
	return rec
}

// Row 1: steady attached, device present, in-memory slot lost across restart →
// reconciler re-adopts the slot, reaps nothing, KV unchanged.
func TestENIReconciler_AttachedPresent_ReadoptsSlot(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "attached", 1, time.Minute, false, true)
	f.daemon.vmMgr.ReleaseENISlot(f.vmInst, f.eniID) // simulate slot map lost on restart

	reaped, err := r.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, reaped)
	assert.Equal(t, "attached", eniStatus(t, f).AttachmentStatus)
	assert.Equal(t, 1, f.daemon.vmMgr.ENISlotForReconcile(f.vmInst, f.eniID))
}

// The row 1 adopt of a container guest reads the stored record, so a detach
// that ends the attachment after the sweep's read stops the adopt.
func TestENIReconciler_StillHolds(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "attached", 1, time.Minute, false, false)
	seen := eniStatus(t, f)
	assert.True(t, r.stillHolds(f.vmInst, &seen)())

	require.NoError(t, f.daemon.vpcService.UpdateENI(testAccountID, f.eniID, func(r *ec2vpc.ENIRecord) {
		r.AttachmentStatus = "detaching"
	}))
	assert.False(t, r.stillHolds(f.vmInst, &seen)())
}

// Row 2: KV attached but the guest no longer exposes the device → detach.
func TestENIReconciler_AttachedAbsent_Detaches(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "attached", 1, time.Minute, false, false)

	reaped, err := r.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)
	rec := eniStatus(t, f)
	assert.Equal(t, "available", rec.Status)
	assert.Empty(t, rec.AttachmentStatus)
	assert.Equal(t, 0, rec.HotPlugSlot)
}

// Row 2 on a container guest: the link goes with the guest's namespace, which
// ends no attachment, so the reconciler restores it in the recorded slot.
func TestENIReconciler_ContainerAttachedAbsent_Replugs(t *testing.T) {
	f, r := newReconcilerFixture(t)
	f.vmInst.InstanceType = "gb10.small"
	f.vmInst.QMPClient = nil
	seedAttached(t, f, "attached", 2, time.Minute, false, false)
	before := eniStatus(t, f).AttachmentStateAt

	reaped, err := r.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)
	rec := eniStatus(t, f)
	assert.Equal(t, "in-use", rec.Status)
	assert.Equal(t, "attached", rec.AttachmentStatus)
	assert.Equal(t, 2, rec.HotPlugSlot)
	assert.True(t, rec.AttachmentStateAt.After(before), "the re-plug claims the record")
	assert.Equal(t, 2, f.daemon.vmMgr.ENISlotForReconcile(f.vmInst, f.eniID))
}

// Row 3: attach interrupted, device made it → finish to attached.
func TestENIReconciler_AttachingPresent_Completes(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "attaching", 1, time.Minute, false, true)

	reaped, err := r.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)
	assert.Equal(t, "attached", eniStatus(t, f).AttachmentStatus)
}

// Row 4: attach interrupted before the device materialized → roll back.
func TestENIReconciler_AttachingAbsent_RollsBack(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "attaching", 1, time.Minute, false, false)

	reaped, err := r.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)
	assert.Equal(t, "available", eniStatus(t, f).Status)
}

// Row 5: detach interrupted, device still present → replay hot-unplug.
func TestENIReconciler_DetachingPresent_ReplaysUnplug(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "detaching", 1, time.Minute, false, true)

	reaped, err := r.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)
	assert.False(t, f.stub.HasDevice("net-eni-1"), "device should be removed")
	rec := eniStatus(t, f)
	assert.Equal(t, "available", rec.Status)
}

// Row 6: detach interrupted after the device was already gone → finalize KV.
func TestENIReconciler_DetachingAbsent_Finalizes(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "detaching", 1, time.Minute, false, false)

	reaped, err := r.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)
	rec := eniStatus(t, f)
	assert.Equal(t, "available", rec.Status)
}

// Row 7: a live hot-plug device no KV record claims → removed as an orphan.
func TestENIReconciler_OrphanDevice_Removed(t *testing.T) {
	f, r := newReconcilerFixture(t)
	require.NoError(t, f.stub.DeviceAdd(map[string]any{"id": "net-eni-2"}))
	require.NoError(t, f.stub.NetdevAdd(map[string]any{"id": "hostnet-eni-2"}))

	reaped, err := r.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)
	assert.False(t, f.stub.HasDevice("net-eni-2"), "orphan device should be removed")
}

// Row 8: an in-memory slot entry whose KV attachment is gone → slot released.
func TestENIReconciler_OrphanSlot_Released(t *testing.T) {
	f, r := newReconcilerFixture(t)
	f.daemon.vmMgr.AdoptENISlot(f.vmInst, "eni-ghost", 3)

	reaped, err := r.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)
	assert.Equal(t, 0, f.daemon.vmMgr.ENISlotForReconcile(f.vmInst, "eni-ghost"))
}

// A sweep saw ENI A live in slot 1 and listed no record for it. A then detached
// and ENI B attached in slot 1 before the orphan passes ran: B keeps its link
// and its slot.
func TestENIReconciler_StaleSweep_KeepsReusedSlot(t *testing.T) {
	f, r := newReconcilerFixture(t)
	f.vmInst.InstanceType = "gb10.small"
	f.vmInst.QMPClient = nil
	seedAttached(t, f, "attached", 1, time.Minute, false, false)
	f.daemon.vmMgr.AdoptENISlot(f.vmInst, f.eniID, 1)

	staleLive := map[int]string{1: vm.TapDeviceName("eni-a")}
	assert.Equal(t, 0, r.sweepOrphanDevices(f.vmInst, staleLive, map[int]bool{}))
	assert.Equal(t, 0, r.sweepOrphanSlots(f.vmInst, map[string]bool{}))
	assert.Equal(t, 1, f.daemon.vmMgr.ENISlotForReconcile(f.vmInst, f.eniID))
}

// Staleness gate: a fresh attaching transition is left untouched so the
// reconciler never races a live attach handler.
func TestENIReconciler_FreshAttaching_NotTouched(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "attaching", 1, time.Second, false, false)

	reaped, err := r.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, reaped)
	assert.Equal(t, "attaching", eniStatus(t, f).AttachmentStatus)
}

// A stopped or account-less VM is skipped entirely.
func TestENIReconciler_SkipsNonRunning(t *testing.T) {
	f, r := newReconcilerFixture(t)
	f.vmInst.Status = vm.StateStopped
	seedAttached(t, f, "attached", 1, time.Minute, false, false)

	reaped, err := r.Sweep(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, reaped)
	assert.Equal(t, "attached", eniStatus(t, f).AttachmentStatus)
}
