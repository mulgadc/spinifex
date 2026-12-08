package daemon

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/mulgadc/spinifex/contracts/ec2/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hookedKV runs a hook after a read or before a write or delete, so a test can
// move a record at the exact point a writer is between its read and its write.
type hookedKV struct {
	jetstream.KeyValue

	beforeGet    func()
	afterGet     func()
	beforeUpdate func()
	afterUpdate  func()
	failDelete   func() error
}

func (k *hookedKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if k.beforeGet != nil {
		k.beforeGet()
	}
	entry, err := k.KeyValue.Get(ctx, key)
	if k.afterGet != nil {
		k.afterGet()
	}
	return entry, err
}

func (k *hookedKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	if k.beforeUpdate != nil {
		k.beforeUpdate()
	}
	rev, err := k.KeyValue.Update(ctx, key, value, last)
	if err == nil && k.afterUpdate != nil {
		k.afterUpdate()
	}
	return rev, err
}

func (k *hookedKV) Delete(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error {
	if k.failDelete != nil {
		if err := k.failDelete(); err != nil {
			return err
		}
	}
	return k.KeyValue.Delete(ctx, key, opts...)
}

func hookENIKV(svc *ec2vpc.VPCServiceImpl) *hookedKV {
	hooked := &hookedKV{}
	svc.WrapENIKVForTest(func(kv jetstream.KeyValue) jetstream.KeyValue {
		hooked.KeyValue = kv
		return hooked
	})
	return hooked
}

// onceAt runs fn on the nth call only. The count moves before fn runs, so the
// calls fn itself makes never fire it again.
func onceAt(n int, fn func()) func() {
	calls := 0
	return func() {
		calls++
		if calls == n {
			fn()
		}
	}
}

// reattach ends the ENI's attachment and attaches it again, as a customer
// detach and attach between a writer's read and its write would.
func reattach(t *testing.T, svc *ec2vpc.VPCServiceImpl, accountID, eniID, instanceID string) string {
	t.Helper()
	require.NoError(t, svc.DetachENI(context.Background(), accountID, eniID))
	attachID, err := svc.AttachENI(accountID, eniID, instanceID, 0)
	require.NoError(t, err)
	return attachID
}

// The reconciler judges a record it listed. When the record holds a new
// attachment by the time it acts, it must change nothing: not the record, the
// device or the slot.
func TestENIReconciler_LeavesARecordThatChangedAfterTheSweepRead(t *testing.T) {
	cases := []struct {
		name, status string
		device       bool
	}{
		{"row 2 attached without device", "attached", false},
		{"row 3 attaching with device", "attaching", true},
		{"row 4 attaching without device", "attaching", false},
		{"row 5 detaching with device", "detaching", true},
		{"row 6 detaching without device", "detaching", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, r := newReconcilerFixture(t)
			plumber := &recordingPlumber{}
			f.daemon.vmMgr.SetDeps(vm.Deps{NodeID: f.daemon.node, NetworkPlumber: plumber})
			seedAttached(t, f, tc.status, 1, time.Minute, false, tc.device)
			if tc.device {
				// Row 3 adopts the slot from the record; drop it so adoption shows.
				f.daemon.vmMgr.ReleaseENISlot(f.vmInst, f.eniID)
				if tc.status == "detaching" {
					f.daemon.vmMgr.AdoptENISlot(f.vmInst, f.eniID, 1)
				}
			}
			listed := eniStatus(t, f)
			live, err := f.daemon.vmMgr.ListLiveENIDevices(f.vmInst)
			require.NoError(t, err)
			slotBefore := f.daemon.vmMgr.ENISlotForReconcile(f.vmInst, f.eniID)

			current := reattach(t, f.daemon.vpcService, testAccountID, f.eniID, f.vmInst.ID)

			assert.False(t, r.reconcileENI(f.vmInst, &listed, 1, live, time.Now()))
			rec := eniStatus(t, f)
			assert.Equal(t, current, rec.AttachmentId)
			assert.Equal(t, "in-use", rec.Status)
			assert.Empty(t, rec.AttachmentStatus)
			assert.Equal(t, tc.device, f.stub.HasDevice("net-eni-1"), "the guest device must be left as it was")
			assert.Equal(t, slotBefore, f.daemon.vmMgr.ENISlotForReconcile(f.vmInst, f.eniID), "the slot must be left as it was")
			assert.Empty(t, plumber.cleanedTaps, "the tap must be left as it was")
		})
	}
}

// hookedDevices runs onDeviceDel before the stub removes a device.
type hookedDevices struct {
	*vm.StubDeviceController

	onDeviceDel func()
}

func (h *hookedDevices) DeviceDel(deviceID string) error {
	if h.onDeviceDel != nil {
		h.onDeviceDel()
	}
	return h.StubDeviceController.DeviceDel(deviceID)
}

// Row 5 keeps the record in-use until the replayed unplug ends, so an attach
// cannot take the interface and then lose its device to the replay.
func TestENIReconciler_DetachReplayKeepsTheInterfaceInUseDuringTheUnplug(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "detaching", 1, time.Minute, false, true)
	var attachErr error
	devices := &hookedDevices{StubDeviceController: f.stub, onDeviceDel: func() {
		_, attachErr = f.daemon.vpcService.AttachNetworkInterface(testAccountID, f.eniID, f.vmInst.ID, 2)
	}}
	t.Cleanup(vm.SetHotPlugTestSeams(func(*vm.VM) vm.DeviceController { return devices }, func(time.Duration) {}))

	_, err := r.Sweep(t.Context())
	require.NoError(t, err)
	require.Error(t, attachErr, "an attach during the replayed unplug must be refused")
	assert.Contains(t, attachErr.Error(), awserrors.ErrorInvalidNetworkInterfaceInUse)
	rec := eniStatus(t, f)
	assert.Equal(t, "available", rec.Status)
	assert.False(t, f.stub.HasDevice("net-eni-1"))
}

// A customer detach retry and reattach cannot come between row 5's claim and
// its unplug, so the replay never removes the replacement's device.
func TestENIReconciler_DetachReplayLeavesAReattachAfterTheClaim(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "detaching", 1, time.Minute, false, true)
	original := eniStatus(t, f).AttachmentId

	customer := func() {
		detach := ec2v1.EC2InstanceCommand{ID: f.vmInst.ID, DetachENIData: &ec2v1.DetachENIData{AttachmentID: original}}
		driveHandler(t, f.daemon.natsConn, "test.replay.detach", func(msg *nats.Msg) {
			f.daemon.handleDetachNetworkInterface(context.Background(), msg, detach, f.vmInst)
		})
		attach := ec2v1.EC2InstanceCommand{ID: f.vmInst.ID, AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 1}}
		driveHandler(t, f.daemon.natsConn, "test.replay.attach", func(msg *nats.Msg) {
			f.daemon.handleAttachNetworkInterface(context.Background(), msg, attach, f.vmInst)
		})
	}
	// The retry runs right after the claim write when the mutex is free, else
	// once it is, which is after the sweep.
	deferred := false
	hookENIKV(f.daemon.vpcService).afterUpdate = onceAt(1, func() {
		if !f.vmInst.ENIRequests.Mu.TryLock() {
			deferred = true
			return
		}
		f.vmInst.ENIRequests.Mu.Unlock()
		customer()
	})

	_, err := r.Sweep(t.Context())
	require.NoError(t, err)
	if deferred {
		customer()
	}

	rec := eniStatus(t, f)
	require.NotEqual(t, original, rec.AttachmentId, "the customer reattach must hold the interface")
	assert.Equal(t, "attached", rec.AttachmentStatus)
	assert.True(t, f.stub.HasDevice("net-eni-"+strconv.Itoa(rec.HotPlugSlot)), "the replacement's device must survive the replay")
}

// A replayed unplug that fails still ends the attachment; row 7 then removes
// the device no record claims.
func TestENIReconciler_FailedDetachReplayLeavesTheDeviceToRow7(t *testing.T) {
	f, r := newReconcilerFixture(t)
	seedAttached(t, f, "detaching", 1, time.Minute, false, true)
	f.stub.SetFailNext("device_del", errors.New("simulated QMP failure"))

	_, err := r.Sweep(t.Context())
	require.NoError(t, err)
	rec := eniStatus(t, f)
	assert.Equal(t, "available", rec.Status)
	assert.Empty(t, rec.InstanceId)
	assert.True(t, f.stub.HasDevice("net-eni-1"))

	_, err = r.Sweep(t.Context())
	require.NoError(t, err)
	assert.False(t, f.stub.HasDevice("net-eni-1"), "row 7 removes the device no record claims")
}

// An attach that ends after the device query has no device in that query. Its
// age is judged at the query, so a slow record scan does not make it stale.
func TestENIReconciler_AnAttachAfterTheDeviceQueryIsNotStale(t *testing.T) {
	f, r := newReconcilerFixture(t)
	var offset time.Duration
	r.now = func() time.Time { return time.Now().Add(offset) }
	hooked := hookENIKV(f.daemon.vpcService)
	// Read 1 is the record scan, after the device query.
	hooked.beforeGet = onceAt(1, func() {
		seedAttached(t, f, "attached", 1, 0, false, true)
		offset = time.Minute // the scan outlasts the stale threshold
	})

	_, err := r.Sweep(t.Context())
	require.NoError(t, err)
	rec := eniStatus(t, f)
	assert.Equal(t, f.vmInst.ID, rec.InstanceId, "the reconciler detached an attach that ended during its sweep")
	assert.Equal(t, "attached", rec.AttachmentStatus)
}

// A customer who changes DeleteOnTermination after the reaper listed the ENI
// stops that action; the next sweep acts on the new value.
func TestENIOrphanReaper_ADeleteOnTerminationChangeStopsTheAction(t *testing.T) {
	t.Parallel()
	index := &movingInstanceIndex{live: []string{"i-somebody-else"}}
	r, vpcSvc, eniID := staleReaperFixture(t, "i-gone", index, &fakeEIPDisassociator{associated: map[string]bool{}})
	index.move = func() {
		require.NoError(t, vpcSvc.UpdateENI(reaperTestAccountID, eniID, func(rec *ec2vpc.ENIRecord) {
			rec.DeleteOnTermination = aws.Bool(false)
		}))
	}

	require.NoError(t, sweepTwice(t, r))
	rec, err := vpcSvc.GetENIRecord(reaperTestAccountID, eniID)
	require.NoError(t, err, "the reaper deleted an ENI its owner chose to keep")
	assert.Equal(t, "i-gone", rec.InstanceId)

	_, err = r.Sweep(t.Context())
	require.NoError(t, err)
	rec, err = vpcSvc.GetENIRecord(reaperTestAccountID, eniID)
	require.NoError(t, err)
	assert.Empty(t, rec.InstanceId, "the next sweep detaches the kept ENI")
}

// A failed delete leaves the record as it was, so the next sweep retries it.
func TestENIOrphanReaper_RetriesAFailedDelete(t *testing.T) {
	t.Parallel()
	r, vpcSvc, eniID := staleReaperFixture(t, "i-gone", &fakeInstanceIndex{live: []string{"i-somebody-else"}}, &fakeEIPDisassociator{associated: map[string]bool{}})
	hooked := hookENIKV(vpcSvc)
	hooked.failDelete = func() error { return errors.New("stream unavailable") }

	require.NoError(t, sweepTwice(t, r))
	rec, err := vpcSvc.GetENIRecord(reaperTestAccountID, eniID)
	require.NoError(t, err)
	assert.Equal(t, "i-gone", rec.InstanceId, "a failed delete must leave the record listable")
	hooked.failDelete = nil

	reaped, err := r.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)
	_, err = vpcSvc.GetENIRecord(reaperTestAccountID, eniID)
	assert.True(t, awserrors.IsNotFound(err), "the next sweep must retry the delete, got %v", err)
}

// The first miss belongs to an attachment. An ENI that moves to another
// attachment between sweeps must miss twice again before the reaper acts.
func TestENIOrphanReaper_ANewAttachmentEarnsItsOwnSecondMiss(t *testing.T) {
	t.Parallel()
	r, vpcSvc, eniID := staleReaperFixture(t, "i-gone", &fakeInstanceIndex{live: []string{"i-somebody-else"}}, &fakeEIPDisassociator{associated: map[string]bool{}})

	_, err := r.Sweep(t.Context())
	require.NoError(t, err)
	reattach(t, vpcSvc, reaperTestAccountID, eniID, "i-also-unknown")

	reaped, err := r.Sweep(t.Context())
	require.NoError(t, err)
	assert.Zero(t, reaped)
	rec, err := vpcSvc.GetENIRecord(reaperTestAccountID, eniID)
	require.NoError(t, err, "the reaper acted on the new attachment's first miss")
	assert.Equal(t, "i-also-unknown", rec.InstanceId)

	reaped, err = r.Sweep(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)
}

// The reaper's write judges the record it read. A reattach after that read
// moves the revision, and the retry sees the new attachment and stops.
func TestENIOrphanReaper_LeavesAnENIReattachedAfterTheWriteRead(t *testing.T) {
	t.Parallel()
	for _, keep := range []bool{false, true} {
		t.Run(map[bool]string{false: "delete on termination", true: "kept on termination"}[keep], func(t *testing.T) {
			t.Parallel()
			index := &movingInstanceIndex{live: []string{"i-somebody-else", "i-live"}}
			eip := &fakeEIPDisassociator{associated: map[string]bool{}}
			r, vpcSvc, eniID := staleReaperFixture(t, "i-gone", index, eip)
			require.NoError(t, vpcSvc.UpdateENI(reaperTestAccountID, eniID, func(rec *ec2vpc.ENIRecord) {
				rec.DeleteOnTermination = aws.Bool(!keep)
			}))
			hooked := hookENIKV(vpcSvc)
			// The second listing comes after the candidate scan, so the next
			// read is the reaper's own write read.
			index.move = func() {
				hooked.afterGet = onceAt(1, func() { reattach(t, vpcSvc, reaperTestAccountID, eniID, "i-live") })
			}

			require.NoError(t, sweepTwice(t, r))
			rec, err := vpcSvc.GetENIRecord(reaperTestAccountID, eniID)
			require.NoError(t, err, "the reaper deleted an interface reattached to a live instance")
			assert.Equal(t, "i-live", rec.InstanceId, "the reaper detached an interface reattached to a live instance")
			assert.Empty(t, eip.calls, "the reaper took the EIP of an interface reattached to a live instance")
		})
	}
}

// Terminate cleanup acts on the ENIs it listed. One reattached after its write
// read the record is neither deleted nor detached.
func TestReleaseAttachedENIs_LeavesAnENIThatMovedAfterTheListing(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(map[bool]string{false: "delete on termination", true: "kept on termination"}[keep], func(t *testing.T) {
			f := newENIHotPlugFixture(t)
			f.vmInst.AccountID = testAccountID
			_, err := f.daemon.vpcService.AttachENI(testAccountID, f.eniID, f.vmInst.ID, 1)
			require.NoError(t, err)
			require.NoError(t, f.daemon.vpcService.UpdateENI(testAccountID, f.eniID, func(rec *ec2vpc.ENIRecord) {
				rec.DeleteOnTermination = aws.Bool(!keep)
			}))
			eip := newStubEIPDisassociator(f.eniID)
			f.daemon.eipService = eip
			hooked := hookENIKV(f.daemon.vpcService)
			// Read 1 is the listing, read 2 is the write's own read.
			hooked.afterGet = onceAt(2, func() {
				reattach(t, f.daemon.vpcService, testAccountID, f.eniID, "i-live")
			})

			(&instanceCleanerAdapter{d: f.daemon}).releaseAttachedENIs(f.vmInst)

			rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
			require.NoError(t, err, "terminate deleted an interface reattached to a live instance")
			assert.Equal(t, "i-live", rec.InstanceId, "terminate detached an interface reattached to a live instance")
			assert.Empty(t, eip.calls, "terminate took the EIP of an interface reattached to a live instance")
		})
	}
}

// A DeleteOnTermination change after terminate lists the ENI stops the delete.
func TestReleaseAttachedENIs_ADeleteOnTerminationChangeStopsTheDelete(t *testing.T) {
	f := newENIHotPlugFixture(t)
	f.vmInst.AccountID = testAccountID
	_, err := f.daemon.vpcService.AttachENI(testAccountID, f.eniID, f.vmInst.ID, 1)
	require.NoError(t, err)
	hooked := hookENIKV(f.daemon.vpcService)
	// Read 1 is the listing.
	hooked.afterGet = onceAt(1, func() {
		require.NoError(t, f.daemon.vpcService.UpdateENI(testAccountID, f.eniID, func(rec *ec2vpc.ENIRecord) {
			rec.DeleteOnTermination = aws.Bool(false)
		}))
	})

	(&instanceCleanerAdapter{d: f.daemon}).releaseAttachedENIs(f.vmInst)

	rec, err := f.daemon.vpcService.GetENIRecord(testAccountID, f.eniID)
	require.NoError(t, err, "terminate deleted an interface its owner chose to keep")
	assert.False(t, aws.BoolValue(rec.DeleteOnTermination))
	assert.Equal(t, f.vmInst.ID, rec.InstanceId, "the listing must see the old value, so this sweep skips the ENI")
}

// An ENI deleted after terminate listed it may still hold the EIP association a
// stopped terminate left, so terminate releases it.
func TestReleaseAttachedENIs_ReleasesTheEIPOfAnENIGoneAfterTheListing(t *testing.T) {
	f := newENIHotPlugFixture(t)
	f.vmInst.AccountID = testAccountID
	_, err := f.daemon.vpcService.AttachENI(testAccountID, f.eniID, f.vmInst.ID, 1)
	require.NoError(t, err)
	eip := newStubEIPDisassociator(f.eniID)
	f.daemon.eipService = eip
	hooked := hookENIKV(f.daemon.vpcService)
	// Read 1 is the listing.
	hooked.afterGet = onceAt(1, func() {
		_, err := f.daemon.vpcService.DetachAndDeleteENI(context.Background(), testAccountID, f.eniID, true)
		require.NoError(t, err)
	})

	(&instanceCleanerAdapter{d: f.daemon}).releaseAttachedENIs(f.vmInst)

	assert.Equal(t, []string{f.eniID}, eip.calls)
}

// Terminate deletes its primary ENI only while the record still names the
// instance. A detach ends that authority, whether or not another instance
// then attached the interface.
func TestInstanceCleaner_LeavesAPrimaryENIThatNoLongerNamesTheInstance(t *testing.T) {
	for _, reattached := range []bool{true, false} {
		t.Run(map[bool]string{true: "attached to another instance", false: "detached"}[reattached], func(t *testing.T) {
			f := newENIHotPlugFixture(t)
			f.vmInst.AccountID = testAccountID
			f.vmInst.ENIId = f.eniID
			_, err := f.daemon.vpcService.AttachENI(testAccountID, f.eniID, "i-other", 0)
			require.NoError(t, err)
			want := "i-other"
			if !reattached {
				require.NoError(t, f.daemon.vpcService.DetachENI(context.Background(), testAccountID, f.eniID))
				want = ""
			}
			eip := newStubEIPDisassociator(f.eniID)
			f.daemon.eipService = eip

			require.NoError(t, newInstanceCleanerAdapter(f.daemon).DetachAndDeleteENI(f.vmInst))

			rec := eniStatus(t, f)
			assert.Equal(t, want, rec.InstanceId)
			assert.Empty(t, eip.calls, "terminate took the EIP of an interface it no longer holds")
		})
	}
}

// The attach handler's attached write applies only to its own attachment. If
// the attachment ended while the pipeline ran, it answers InternalError.
func TestHandleAttachNetworkInterface_AttachmentGoneBeforeAttachedWrite(t *testing.T) {
	f := newENIHotPlugFixture(t)
	hooked := hookENIKV(f.daemon.vpcService)
	// Write 1 is the attach, write 2 is the attached write.
	hooked.beforeUpdate = onceAt(2, func() {
		require.NoError(t, f.daemon.vpcService.DetachENI(context.Background(), testAccountID, f.eniID))
	})

	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		AttachENIData: &ec2v1.AttachENIData{NetworkInterfaceID: f.eniID, DeviceIndex: 1},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.attach.gone", func(msg *nats.Msg) {
		f.daemon.handleAttachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorServerInternal)

	rec := eniStatus(t, f)
	assert.Equal(t, "available", rec.Status)
	assert.Empty(t, rec.AttachmentStatus, "the handler must not write attached onto a detached record")
	assert.Zero(t, rec.HotPlugSlot)
}

// The detach handler's detaching write applies only to the attachment it was
// asked to end. A new attachment in its place answers NotFound, as on AWS.
func TestHandleDetachNetworkInterface_AttachmentGoneBeforeDetachingWrite(t *testing.T) {
	f, attachID := attachedFixture(t)
	hooked := hookENIKV(f.daemon.vpcService)
	var current string
	hooked.beforeUpdate = onceAt(1, func() {
		current = reattach(t, f.daemon.vpcService, testAccountID, f.eniID, f.vmInst.ID)
	})

	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		DetachENIData: &ec2v1.DetachENIData{AttachmentID: attachID},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.detach.gone", func(msg *nats.Msg) {
		f.daemon.handleDetachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorInvalidAttachmentIDNotFound)

	rec := eniStatus(t, f)
	assert.Equal(t, current, rec.AttachmentId)
	assert.Equal(t, "in-use", rec.Status)
	assert.Empty(t, rec.AttachmentStatus)
	assert.True(t, f.stub.HasDevice("net-eni-1"), "the handler must not unplug the new attachment's device")
}

// A detaching write that fails on the store establishes no guard, so the
// handler must not unplug: the device may now be a later attachment's.
func TestHandleDetachNetworkInterface_StoreErrorStopsBeforeTheUnplug(t *testing.T) {
	f, attachID := attachedFixture(t)
	f.daemon.vpcService.WrapENIKVForTest(func(kv jetstream.KeyValue) jetstream.KeyValue {
		return testutil.NewRejectingKV(kv, func(_ string, value []byte) error {
			if strings.Contains(string(value), `"attachment_status":"detaching"`) {
				return errors.New("stream unavailable")
			}
			return nil
		})
	})

	cmd := ec2v1.EC2InstanceCommand{
		ID:            f.vmInst.ID,
		DetachENIData: &ec2v1.DetachENIData{AttachmentID: attachID},
	}
	payload := driveHandler(t, f.daemon.natsConn, "test.detach.storeerror", func(msg *nats.Msg) {
		f.daemon.handleDetachNetworkInterface(context.Background(), msg, cmd, f.vmInst)
	})
	assertErrorCode(t, payload, awserrors.ErrorServerInternal)
	assert.True(t, f.stub.HasDevice("net-eni-1"), "the handler unplugged without its guard")
	assert.Equal(t, attachID, eniStatus(t, f).AttachmentId)
}
