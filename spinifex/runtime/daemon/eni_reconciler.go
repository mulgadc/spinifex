package daemon

import (
	"context"
	"errors"
	"log/slog"
	"time"

	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
)

// eniStaleThreshold is the minimum age of an AttachmentStatus transition before
// the reconciler will resolve it. Shorter than this and a live attach/detach
// handler may still be mid-pipeline; the pipeline budget is ~5s, so 30s leaves
// generous headroom while still healing a crashed daemon promptly.
const eniStaleThreshold = 30 * time.Second

// eniReconciler converges hot-plug ENI state (KV ↔ in-memory slot map ↔ guest
// query-pci) for this node's running instances and reaps orphan devices/slots.
// It is a node-local vm.Reaper run by the GarbageCollector backstop.
type eniReconciler struct {
	vmMgr *vm.Manager
	vpc   *ec2vpc.VPCServiceImpl
	stale time.Duration
	now   func() time.Time
}

var _ vm.Reaper = (*eniReconciler)(nil)

// newENIReconciler builds the reconciler over the daemon's VM manager and VPC
// service. Returns nil when either dependency is absent so the caller can skip
// wiring it on a node without a control plane.
func (d *Daemon) newENIReconciler() *eniReconciler {
	if d.vmMgr == nil || d.vpcService == nil {
		return nil
	}
	return &eniReconciler{vmMgr: d.vmMgr, vpc: d.vpcService, stale: eniStaleThreshold, now: time.Now}
}

func (r *eniReconciler) Class() string         { return "eni-hotplug" }
func (r *eniReconciler) Scope() vm.ReaperScope { return vm.ScopeNodeLocal }

// Sweep walks this node's running instances and converges each one's ENI
// hot-plug state. Per-instance failures are logged and skipped so one bad QMP
// socket does not stall the whole sweep.
func (r *eniReconciler) Sweep(ctx context.Context) (int, error) {
	reaped := 0
	for _, instance := range r.vmMgr.Snapshot() {
		if ctx.Err() != nil {
			return reaped, ctx.Err()
		}
		if r.vmMgr.Status(instance) != vm.StateRunning || instance.AccountID == "" {
			continue
		}
		reaped += r.reconcileInstance(instance)
	}
	return reaped, nil
}

// reconcileInstance applies the resolution matrix to a single instance.
func (r *eniReconciler) reconcileInstance(instance *vm.VM) int {
	// Age is judged at the device query: an attach that ends after it has no
	// device in this snapshot, however long the record scan takes.
	at := r.now()
	live, err := r.vmMgr.ListLiveENIDevices(instance)
	if err != nil {
		slog.Warn("eni-reconciler: query-pci failed, skipping instance",
			"instanceId", instance.ID, "err", err)
		return 0
	}

	enis, err := r.vpc.ListInstanceENIs(instance.AccountID, instance.ID)
	if err != nil {
		slog.Warn("eni-reconciler: ListInstanceENIs failed, skipping instance",
			"instanceId", instance.ID, "err", err)
		return 0
	}

	reaped := 0
	claimedSlots := make(map[int]bool)
	knownENIs := make(map[string]bool)

	for i := range enis {
		rec := &enis[i]
		knownENIs[rec.NetworkInterfaceId] = true
		slot := r.slotFor(instance, rec)
		if slot > 0 {
			claimedSlots[slot] = true
		}
		if r.reconcileENI(instance, rec, slot, live, at) {
			reaped++
		}
	}

	reaped += r.sweepOrphanDevices(instance, live, claimedSlots)
	reaped += r.sweepOrphanSlots(instance, knownENIs)
	return reaped
}

// slotFor resolves the PCIe slot for a record: the persisted HotPlugSlot, or
// the in-memory map when a crash interrupted the attach before HotPlugSlot was
// written.
func (r *eniReconciler) slotFor(instance *vm.VM, rec *ec2vpc.ENIRecord) int {
	if rec.HotPlugSlot > 0 {
		return rec.HotPlugSlot
	}
	return r.vmMgr.ENISlotForReconcile(instance, rec.NetworkInterfaceId)
}

// reconcileENI applies matrix rows 1–6 for one ENI record. Returns true when it
// reaped (mutated state toward convergence). Every write applies only while the
// record still holds the attachment rec shows. at is the time of the device query.
func (r *eniReconciler) reconcileENI(instance *vm.VM, rec *ec2vpc.ENIRecord, slot int, live map[int]string, at time.Time) bool {
	present := slot > 0 && live[slot] != ""
	eniID := rec.NetworkInterfaceId

	switch {
	// Rows 5/6: detach in flight — only act once stale so we never race a
	// live detach handler.
	case rec.AttachmentStatus == "detaching":
		if !r.isStale(rec, at) {
			return false
		}
		if present {
			// The claim runs under the ENI mutex and keeps the record in-use, so
			// no detach or attach can come before the unplug ends. A failed
			// unplug leaves the device to row 7 once the record is detached.
			claim := func() bool {
				return r.writeIf(instance, rec, "detach claim", func(stored *ec2vpc.ENIRecord) { stored.AttachmentStateAt = r.now() })
			}
			slog.Info("eni-reconciler: replaying interrupted detach", "instanceId", instance.ID, "eniId", eniID, "slot", slot)
			err := r.vmMgr.HotUnplugENIIf(context.Background(), instance, eniID, rec.DetachForce, claim)
			if errors.Is(err, vm.ErrENIAttachmentChanged) {
				return false
			}
			if err != nil {
				slog.Warn("eni-reconciler: detach replay failed", "instanceId", instance.ID, "eniId", eniID, "err", err)
			}
		}
		return r.finalizeDetached(instance, rec)

	// Row 3/4: attach interrupted — finish if the device made it, else roll back.
	case rec.AttachmentStatus == "attaching":
		if !r.isStale(rec, at) {
			return false
		}
		if present {
			slog.Info("eni-reconciler: completing interrupted attach", "instanceId", instance.ID, "eniId", eniID, "slot", slot)
			attached := func(stored *ec2vpc.ENIRecord) {
				stored.AttachmentStatus = "attached"
				stored.HotPlugSlot = slot
				stored.AttachmentStateAt = r.now()
			}
			if !r.writeIf(instance, rec, "attach completion", attached) {
				return false
			}
			r.vmMgr.AdoptENISlot(instance, eniID, slot)
			return true
		}
		slog.Info("eni-reconciler: rolling back interrupted attach", "instanceId", instance.ID, "eniId", eniID)
		return r.finalizeDetached(instance, rec)

	// Row 1: steady attached, device present — re-adopt the slot and the
	// datapath facts if the in-memory maps were lost across restart. Not a reap.
	case present:
		r.vmMgr.NoteHotENI(instance, eniID, rec.MacAddress, rec.SubnetId)
		if vm.IsContainer(instance) {
			r.vmMgr.AdoptENISlotIf(instance, eniID, slot, r.stillHolds(instance, rec))
			return false
		}
		r.vmMgr.AdoptENISlot(instance, eniID, slot)
		return false

	// Row 2: KV says attached but the guest lost the device — converge to
	// detached. The device query precedes the record read, so a fresh attach waits.
	case rec.AttachmentStatus == "attached" || rec.HotPlugSlot > 0:
		if !r.isStale(rec, at) {
			return false
		}
		if vm.IsContainer(instance) && rec.AttachmentStatus == "attached" && slot > 0 {
			return r.replug(instance, rec, slot)
		}
		slog.Info("eni-reconciler: KV attached but device absent, detaching", "instanceId", instance.ID, "eniId", eniID, "slot", slot)
		return r.finalizeDetached(instance, rec)

	default:
		return false
	}
}

// replug restores the link of a container guest's attached ENI in its slot.
// A container guest loses the link when its namespace goes, which ends no
// attachment on AWS.
func (r *eniReconciler) replug(instance *vm.VM, rec *ec2vpc.ENIRecord, slot int) bool {
	claim := func() bool {
		return r.writeIf(instance, rec, "re-plug claim", func(stored *ec2vpc.ENIRecord) { stored.AttachmentStateAt = r.now() })
	}
	slog.Info("eni-reconciler: KV attached but link absent, re-plugging", "instanceId", instance.ID, "eniId", rec.NetworkInterfaceId, "slot", slot)
	err := r.vmMgr.ReplugENIIf(context.Background(), instance, rec.NetworkInterfaceId, rec.MacAddress, rec.SubnetId, slot, claim)
	if errors.Is(err, vm.ErrENIAttachmentChanged) {
		return false
	}
	if err != nil {
		slog.Warn("eni-reconciler: re-plug failed", "instanceId", instance.ID, "eniId", rec.NetworkInterfaceId, "err", err)
		return false
	}
	return true
}

// stillHolds reads the stored record and reports whether it is still in the
// attachment state rec shows.
func (r *eniReconciler) stillHolds(instance *vm.VM, rec *ec2vpc.ENIRecord) func() bool {
	return func() bool {
		stored, err := r.vpc.GetENIRecord(instance.AccountID, rec.NetworkInterfaceId)
		return err == nil && ec2vpc.SameAttachment(rec)(&stored)
	}
}

// unclaimed reads the record of the ENI that holds the slot now. It runs under
// the ENI lock, so an attach that took the slot after the sweep's listing counts
// as claimed. A failed read, other than not found, counts as claimed.
func (r *eniReconciler) unclaimed(instance *vm.VM) func(eniID string) bool {
	return func(eniID string) bool {
		if eniID == "" {
			return true
		}
		rec, err := r.vpc.GetENIRecord(instance.AccountID, eniID)
		if err != nil {
			return awserrors.IsErrorCode(err, awserrors.ErrorInvalidNetworkInterfaceIDNotFound)
		}
		return rec.InstanceId != instance.ID
	}
}

// sweepOrphanDevices removes live hot-plug devices whose slot no KV record
// claims (row 7) — a crashed attach that reached QMP but never wrote KV.
func (r *eniReconciler) sweepOrphanDevices(instance *vm.VM, live map[int]string, claimed map[int]bool) int {
	reaped := 0
	for slot := range live {
		if claimed[slot] {
			continue
		}
		slog.Info("eni-reconciler: removing orphan hot-plug device", "instanceId", instance.ID, "slot", slot)
		err := r.vmMgr.RemoveENIDeviceBySlot(instance, slot, r.unclaimed(instance))
		if errors.Is(err, vm.ErrENIAttachmentChanged) {
			continue
		}
		if err != nil {
			slog.Warn("eni-reconciler: orphan device removal failed", "instanceId", instance.ID, "slot", slot, "err", err)
			continue
		}
		reaped++
	}
	return reaped
}

// sweepOrphanSlots releases in-memory slot entries whose ENI has no live KV
// attachment (row 8) — a detach that cleaned KV but not the slot map.
func (r *eniReconciler) sweepOrphanSlots(instance *vm.VM, knownENIs map[string]bool) int {
	reaped := 0
	for _, eniID := range r.vmMgr.ENISlotMapKeys(instance) {
		if knownENIs[eniID] {
			continue
		}
		if !r.vmMgr.ReleaseENISlotIf(instance, eniID, r.unclaimed(instance)) {
			continue
		}
		slog.Info("eni-reconciler: released orphan slot entry", "instanceId", instance.ID, "eniId", eniID)
		reaped++
	}
	return reaped
}

// finalizeDetached ends the attachment rec shows, then releases its slot and
// tap. It reports false, and changes nothing, when the record has moved on.
func (r *eniReconciler) finalizeDetached(instance *vm.VM, rec *ec2vpc.ENIRecord) bool {
	if !r.writeIf(instance, rec, "detach", (*ec2vpc.ENIRecord).ClearAttachment) {
		return false
	}
	r.vmMgr.ReleaseENISlot(instance, rec.NetworkInterfaceId)
	r.vmMgr.CleanupENITap(instance, rec.NetworkInterfaceId)
	return true
}

// writeIf applies fn only while the stored record holds the attachment rec
// shows, and reports whether it wrote.
func (r *eniReconciler) writeIf(instance *vm.VM, rec *ec2vpc.ENIRecord, write string, fn func(*ec2vpc.ENIRecord)) bool {
	applied, err := r.vpc.UpdateENIIf(context.Background(), instance.AccountID, rec.NetworkInterfaceId, ec2vpc.SameAttachment(rec), fn)
	if err != nil {
		slog.Warn("eni-reconciler: KV write failed", "write", write, "eniId", rec.NetworkInterfaceId, "err", err)
		return false
	}
	if !applied {
		slog.Info("eni-reconciler: attachment changed since the sweep read it, leaving it",
			"write", write, "instanceId", instance.ID, "eniId", rec.NetworkInterfaceId)
	}
	return applied
}

func (r *eniReconciler) isStale(rec *ec2vpc.ENIRecord, at time.Time) bool {
	// A zero timestamp pre-dates the field (Sprint 3d) — treat as stale so
	// records stuck before the upgrade still converge.
	if rec.AttachmentStateAt.IsZero() {
		return true
	}
	return at.Sub(rec.AttachmentStateAt) >= r.stale
}
