package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
)

// blockdevDelMaxAttempts caps the bounded retry on "node is in use" as a
// safety net after the DEVICE_DELETED wait (see DeviceDeletedTimeout): a miss
// on the event (timeout, or a client not opted in) falls back to polling at
// DetachDelay. 20 × DetachDelay (default 1s) gives a 20s budget.
const blockdevDelMaxAttempts = 20

// detachAggregateTimeout bounds the ctx-driven portion of DetachVolume's
// hot-unplug chain (the QMP device_del / DEVICE_DELETED wait / blockdev-del /
// object-del steps), so a wedged-but-responsive QEMU cannot stack per-step
// timeouts into an effectively unbounded hang. It comfortably covers those
// steps' own budgets (qmpCommandTimeout + the bounded blockdev-del retry) plus
// margin; the volume seal is not bound by it and keeps its own budget.
const detachAggregateTimeout = 3 * time.Minute

// ErrHotAttachUnsupported is returned by AttachVolume for a direct-boot microvm,
// whose MMIO bus has no PCIe root port to hot-plug a volume into.
var ErrHotAttachUnsupported = errors.New("volume hot-attach is not supported on a direct-boot microvm")

// rollbackUnmount unmounts a volume while unwinding a failed AttachVolume.
// Callers keep the volume non-available when the seal fails so a later attach
// cannot discard local state that may still be owned by the backend.
func (m *Manager) rollbackUnmount(ctx context.Context, accountID string, req EBSRequest) error {
	if m.deps.VolumeMounter == nil {
		return nil
	}
	if err := m.deps.VolumeMounter.UnmountOne(ctx, accountID, req); err != nil {
		slog.Warn("AttachVolume: rollback unmount failed", "volume", req.Name, "err", err)
		return err
	}
	return nil
}

// delIothreadBestEffort removes the per-volume iothread object on a failed
// attach. Without it the orphaned iothread makes object-add fail on every
// retry ("duplicate property"), so the attach can never recover.
func (m *Manager) delIothreadBestEffort(ctx context.Context, instance *VM, iothreadID, volumeID string) {
	if _, err := sendQMPCommand(ctx, instance.QMPClient, qmp.QMPCommand{
		Execute:   "object-del",
		Arguments: map[string]any{"id": iothreadID},
	}, instance.ID); err != nil {
		slog.WarnContext(ctx, "AttachVolume: rollback object-del iothread failed", "volumeId", volumeID, "err", err)
	}
}

// rollbackHotAttach removes the QMP block backend before unmounting it. A
// failed blockdev deletion must leave the NBD server mounted because QEMU still
// owns it; false tells the caller to retain the fail-closed in-use state.
func (m *Manager) rollbackHotAttach(ctx context.Context, instance *VM, req EBSRequest, nodeName, iothreadID string) bool {
	if _, err := sendQMPCommand(ctx, instance.QMPClient, qmp.QMPCommand{
		Execute:   "blockdev-del",
		Arguments: map[string]any{"node-name": nodeName},
	}, instance.ID); err != nil {
		slog.ErrorContext(ctx, "AttachVolume: rollback blockdev-del failed, skipping EBS unmount",
			"volumeId", req.Name, "err", err)
		return false
	}

	m.delIothreadBestEffort(ctx, instance, iothreadID, req.Name)
	return m.rollbackUnmount(ctx, instance.AccountID, req) == nil
}

// releaseAttachment clears the attachment a failed attach chose. It names
// that attachment only, so a later attachment of the same instance stays.
func (m *Manager) releaseAttachment(ctx context.Context, accountID, volumeID string, attachment VolumeAttachment) {
	if err := m.deps.VolumeStateUpdater.MarkVolumeDetached(accountID, volumeID, attachment); err != nil {
		slog.ErrorContext(ctx, "AttachVolume: failed to release the attachment after rollback",
			"volumeId", volumeID, "err", err)
	}
}

// AttachVolume hot-plugs a volume via the pipeline mount → blockdev-add →
// persist in-use → device_add. Partial state is rolled back on failure. If device is empty, the
// next free /dev/sd[f-p] slot is allocated. Instance must be in StateRunning.
// Returns the AWS-API device name (/dev/sd[f-p]) echoed in the API response.
func (m *Manager) AttachVolume(ctx context.Context, id, volumeID, device string) (string, error) {
	instance, ok := m.Get(id)
	if !ok {
		return "", ErrInstanceNotFound
	}

	// Refused before anything is mounted or recorded: the hot-plug below needs
	// a PCIe root port that a microvm's MMIO bus does not have.
	if instance.DirectBoot {
		return "", fmt.Errorf("%w: instance %s", ErrHotAttachUnsupported, id)
	}

	if status := m.Status(instance); status != StateRunning {
		return "", fmt.Errorf("%w: cannot attach to instance %s in state %s",
			ErrInvalidTransition, id, status)
	}

	// Serialize hot-plug per instance so the port allocation below and the
	// matching device_add are atomic; concurrent attaches would otherwise pick
	// the same PCIe root port and the second device_add fails ("slot 0 already
	// occupied"). Detach takes the same lock.
	instance.attachMu.Lock()
	defer instance.attachMu.Unlock()

	if device == "" {
		m.UpdateState(id, func(v *VM) { device = nextAvailableDevice(v) })
		if device == "" {
			return "", ErrAttachmentLimitExceeded
		}
	}

	ebsRequest := EBSRequest{
		Name:       volumeID,
		DeviceName: device,
	}

	if m.deps.VolumeMounter == nil {
		return "", fmt.Errorf("VolumeMounter not wired")
	}
	if err := m.deps.VolumeMounter.MountOne(ctx, instance.AccountID, &ebsRequest); err != nil {
		slog.ErrorContext(ctx, "AttachVolume: publish failed", "volumeId", volumeID, "err", err)
		// A publish with no usable reply may have started an export, so it is
		// unpublished defensively rather than orphaned.
		if errors.Is(err, ErrMountAmbiguous) {
			_ = m.rollbackUnmount(ctx, instance.AccountID, ebsRequest)
		}
		return "", fmt.Errorf("mount volume %s: %w", volumeID, err)
	}

	// Shared with buildDrives' cold-boot path so a relaunched volume's block
	// graph uses exactly the same names DetachVolume addresses.
	nodeName := VolumeNodeName(volumeID)

	kind, err := classifyVolumeExport(ebsRequest)
	if err != nil {
		slog.ErrorContext(ctx, "AttachVolume: invalid volume export", "volumeId", volumeID, "err", err)
		_ = m.rollbackUnmount(ctx, instance.AccountID, ebsRequest)
		return "", fmt.Errorf("volume export: %w", err)
	}
	var blockdevArgs map[string]any
	if kind == volumeExportBlock {
		blockdevArgs = HostDeviceOpts{Path: ebsRequest.BlockDevice, SizeBytes: ebsRequest.BlockSizeBytes}.QMPArgs(nodeName)
	} else {
		server, err := nbdServerOpts(ebsRequest.NBDURI)
		if err != nil {
			slog.ErrorContext(ctx, "AttachVolume: failed to parse NBDURI", "uri", ebsRequest.NBDURI, "err", err)
			_ = m.rollbackUnmount(ctx, instance.AccountID, ebsRequest)
			return "", fmt.Errorf("parse NBDURI: %w", err)
		}
		blockdevArgs = map[string]any{
			"node-name":       nodeName,
			"driver":          "nbd",
			"server":          server.QMPArg(),
			"export":          "",
			"read-only":       false,
			"reconnect-delay": NBDReconnectDelaySeconds,
		}
	}

	deviceID := VolumeDeviceID(volumeID)
	iothreadID := VolumeIOThreadID(volumeID)

	// Allocate the PCIe hot-plug port from in-memory accounting. QEMU reports
	// block devices by id (/machine/peripheral/<id>/virtio-backend), not by bus,
	// so a live query-block scan cannot tell which hotplug-ebs port is occupied
	// and always returned the first one — every attach past the first collided
	// on slot 0. The recorded HotplugPort per attached volume is authoritative;
	// attachMu (held above) serializes allocation. virtio-blk-pci cannot land on
	// pcie.0 (no hot-plug), so a free hotplug-ebs root port is always required.
	instance.EBSRequests.Mu.Lock()
	hotplugPort := freeHotplugEBSPort(instance.EBSRequests.Requests)
	instance.EBSRequests.Mu.Unlock()
	if hotplugPort == 0 {
		slog.ErrorContext(ctx, "AttachVolume: EBS hot-plug port pool exhausted", "volumeId", volumeID)
		_ = m.rollbackUnmount(ctx, instance.AccountID, ebsRequest)
		return "", ErrAttachmentLimitExceeded
	}
	ebsRequest.HotplugPort = hotplugPort

	if _, err := sendQMPCommand(ctx, instance.QMPClient, qmp.QMPCommand{
		Execute: "object-add",
		Arguments: map[string]any{
			"qom-type": "iothread",
			"id":       iothreadID,
		},
	}, instance.ID); err != nil {
		slog.ErrorContext(ctx, "AttachVolume: QMP object-add iothread failed", "volumeId", volumeID, "err", err)
		_ = m.rollbackUnmount(ctx, instance.AccountID, ebsRequest)
		return "", fmt.Errorf("QMP object-add iothread: %w", err)
	}

	if _, err := sendQMPCommand(ctx, instance.QMPClient, qmp.QMPCommand{
		Execute:   "blockdev-add",
		Arguments: blockdevArgs,
	}, instance.ID); err != nil {
		slog.ErrorContext(ctx, "AttachVolume: QMP blockdev-add failed", "volumeId", volumeID, "err", err)
		m.delIothreadBestEffort(ctx, instance, iothreadID, volumeID)
		_ = m.rollbackUnmount(ctx, instance.AccountID, ebsRequest)
		return "", fmt.Errorf("QMP blockdev-add: %w", err)
	}

	// Persist routing state before device_add makes the volume guest-writable.
	// The API-form device name must be stored because DescribeVolumes attachment
	// filters do not match the guest virtio path. A failed or ambiguous write
	// aborts the attach and leaves any resulting in-use record fail-closed.
	if m.deps.VolumeStateUpdater == nil {
		m.rollbackHotAttach(ctx, instance, ebsRequest, nodeName, iothreadID)
		return "", errors.New("volume state updater not wired")
	}
	// The attachment is chosen before the write, so a rollback names exactly
	// it whether or not an ambiguous write landed.
	attachment := VolumeAttachment{InstanceID: instance.ID, AttachedAt: time.Now().UTC()}
	if _, err := m.deps.VolumeStateUpdater.MarkVolumeAttached(instance.AccountID, volumeID, device, attachment); err != nil {
		if m.rollbackHotAttach(ctx, instance, ebsRequest, nodeName, iothreadID) {
			m.releaseAttachment(ctx, instance.AccountID, volumeID, attachment)
		}
		return "", fmt.Errorf("persist in-use state for volume %s: %w", volumeID, err)
	}

	// The virtio-blk-pci device must land on a free hot-plug PCIe root port
	// (hotplug-ebs{N}); pcie.0 rejects hot-plug. The port is allocated from
	// live QEMU state above, independent of the AWS device name.
	hotplugBus := HotplugEBSBus(hotplugPort)

	// serial surfaces in-guest as the block device serial so the EBS CSI node
	// plugin can locate /dev/disk/by-id and match `lsblk -o SERIAL` against
	// the volume-id. Shared with buildDrives so a relaunched volume keeps the
	// same serial.
	deviceAddArgs := VolumeBlkDeviceQMPArgs(volumeID, nodeName, iothreadID, hotplugBus)

	if _, err := sendQMPCommand(ctx, instance.QMPClient, qmp.QMPCommand{
		Execute:   "device_add",
		Arguments: deviceAddArgs,
	}, instance.ID); err != nil {
		slog.ErrorContext(ctx, "AttachVolume: QMP device_add failed, rolling back blockdev",
			"volumeId", volumeID, "err", err)
		if m.rollbackHotAttach(ctx, instance, ebsRequest, nodeName, iothreadID) {
			m.releaseAttachment(ctx, instance.AccountID, volumeID, attachment)
		}
		return "", fmt.Errorf("QMP device_add: %w", err)
	}

	// Wait for the guest to register the device before reporting the attach
	// complete. The path it lands on is logged for an operator correlating a
	// volume against what the guest sees; the recorded name is the API one.
	deviceMap, qmpErr := queryGuestDeviceMapWait(ctx, instance.QMPClient, instance.ID, deviceID)
	if qmpErr != nil {
		slog.WarnContext(ctx, "AttachVolume: failed to query guest device map",
			"volumeId", volumeID, "err", qmpErr)
	} else if gd, ok := deviceMap[deviceID]; ok {
		slog.InfoContext(ctx, "AttachVolume: discovered guest device",
			"volumeId", volumeID, "qemuDevice", deviceID, "guestDevice", gd)
	} else {
		slog.ErrorContext(ctx, "AttachVolume: device not found in QMP device map after retries",
			"volumeId", volumeID, "qemuDevice", deviceID, "deviceMap", deviceMap)
	}

	// Replace stale entry for volumeID (covers stop/start cycles that keep
	// the original request) or append a new one.
	instance.EBSRequests.Mu.Lock()
	replaced := false
	for i, req := range instance.EBSRequests.Requests {
		if req.Name == volumeID {
			instance.EBSRequests.Requests[i] = ebsRequest
			replaced = true
			break
		}
	}
	if !replaced {
		instance.EBSRequests.Requests = append(instance.EBSRequests.Requests, ebsRequest)
	}
	instance.EBSRequests.Mu.Unlock()

	// The name the caller asked for, which is what AWS reports and what
	// DescribeVolumes attachment filters match on. The guest's own path for the
	// same disk is a separate thing and is logged above, not recorded here.
	m.UpdateState(id, func(v *VM) {
		if v.Instance == nil {
			return
		}
		now := time.Now()
		mapping := &ec2.InstanceBlockDeviceMapping{}
		mapping.SetDeviceName(device)
		mapping.Ebs = &ec2.EbsInstanceBlockDevice{}
		mapping.Ebs.SetVolumeId(volumeID)
		mapping.Ebs.SetAttachTime(now)
		mapping.Ebs.SetDeleteOnTermination(false)
		mapping.Ebs.SetStatus("attached")
		v.Instance.BlockDeviceMappings = append(v.Instance.BlockDeviceMappings, mapping)
	})

	if err := m.writeRunningState(); err != nil {
		slog.ErrorContext(ctx, "AttachVolume: failed to write state", "err", err)
	}

	slog.InfoContext(ctx, "Volume attached successfully",
		"volumeId", volumeID, "instanceId", instance.ID,
		"apiDevice", device, "guestDevice", deviceMap[deviceID])

	return device, nil
}

// DetachVolume hot-unplugs a volume via the QMP pipeline (device_del →
// blockdev-del → object-del → unpublish). Returns the recorded AWS-API device
// name. force=true tolerates device_del failure; blockdev-del is always required.
func (m *Manager) DetachVolume(ctx context.Context, id, volumeID, device string, force bool) (string, error) {
	instance, ok := m.Get(id)
	if !ok {
		return "", ErrInstanceNotFound
	}

	// A fenced instance shows stopped, and AWS detaches from a stopped
	// instance. The fence records the state before it kills the guest, so the
	// guest is proven gone below, before anything is released.
	status := m.Status(instance)
	fenced := false
	if status == StateError {
		m.Inspect(instance, func(v *VM) { fenced = VolumeFenced(v.Instance) })
	}
	if status != StateRunning && !fenced {
		return "", fmt.Errorf("%w: cannot detach from instance %s in state %s",
			ErrInvalidTransition, id, status)
	}

	// Serialize against concurrent attach/detach on this instance's PCIe ports.
	instance.attachMu.Lock()
	defer instance.attachMu.Unlock()

	instance.EBSRequests.Mu.Lock()
	var ebsReq EBSRequest
	found := false
	for _, req := range instance.EBSRequests.Requests {
		if req.Name == volumeID {
			ebsReq = req
			found = true
			break
		}
	}
	instance.EBSRequests.Mu.Unlock()

	if !found {
		return m.finishRecordedDetach(ctx, instance, volumeID, device)
	}

	if ebsReq.Boot || ebsReq.EFI {
		return "", fmt.Errorf("%w: %s", ErrVolumeNotDetachable, volumeID)
	}

	if device != "" && ebsReq.DeviceName != "" && device != ebsReq.DeviceName {
		return "", fmt.Errorf("%w: requested %s, recorded %s",
			ErrVolumeDeviceMismatch, device, ebsReq.DeviceName)
	}

	// The attachment is read before the unplug, so the write below clears the
	// one this detach tears down and never a newer one.
	var held VolumeAttachment
	if m.deps.VolumeStateUpdater != nil {
		var err error
		if held, err = m.deps.VolumeStateUpdater.VolumeAttachment(instance.AccountID, volumeID); err != nil {
			return "", fmt.Errorf("read the attachment of volume %s: %w", volumeID, err)
		}
		if held.InstanceID != "" && held.InstanceID != instance.ID {
			return "", fmt.Errorf("%w: %s is attached to %s", ErrVolumeNotAttached, volumeID, held.InstanceID)
		}
	}

	if fenced && !fencedGuestGone(ctx, instance) {
		return "", fmt.Errorf("%w: fenced instance %s may still have a guest process",
			ErrInvalidTransition, id)
	}

	m.markDetaching(ctx, instance, volumeID)

	// Bound the ctx-driven portion of the hot-unplug chain so a wedged-but-
	// responsive QEMU cannot stack per-step QMP timeouts into an unbounded hang
	// that pins attachMu forever. The volume seal below is not bound by it and
	// keeps its own budget. This deadline cannot preempt a plain-mutex QMP call,
	// which is why a fully dead QEMU is short-circuited outright below.
	ctx, cancel := context.WithTimeout(ctx, detachAggregateTimeout)
	defer cancel()

	// Shared with buildDrives' cold-boot path: a relaunched data volume gets
	// exactly these names, so these addresses resolve whether the volume was
	// hot-attached or cold-booted.
	deviceID := VolumeDeviceID(volumeID)
	nodeName := VolumeNodeName(volumeID)
	iothreadID := VolumeIOThreadID(volumeID)

	// A confirmed-dead QEMU took every block node and guest device down with it,
	// so the QMP unplug steps are moot — and worse, issuing them only risks
	// hanging on the wedged process. Skip straight to the unpublish seal and
	// the attachment clear. This is the detach-wedges-when-QEMU-dies fix: the
	// context deadline above cannot interrupt a plain-mutex QMP path, so a
	// provably-gone process must bypass it rather than wait on it. A missing PID
	// file is ambiguous (not provably dead), so the normal QMP path still runs.
	if !fenced && !qemuConfirmedDead(instance.ID) {
		// device_del is idempotent on DeviceNotFound so a second AWS-CLI
		// retry can drive blockdev-del to completion when a prior detach left
		// the guest device gone but the block node intact.
		deviceDelIssued := false
		_, err := sendQMPCommand(ctx, instance.QMPClient, qmp.QMPCommand{
			Execute:   "device_del",
			Arguments: map[string]any{"id": deviceID},
		}, instance.ID)
		switch {
		case err == nil:
			deviceDelIssued = true
		case isQMPDeviceNotFound(err):
			slog.InfoContext(ctx, "DetachVolume: guest device already removed (resuming detach)",
				"volumeId", volumeID, "err", err)
		case force:
			slog.WarnContext(ctx, "DetachVolume: QMP device_del failed (force=true, continuing)",
				"volumeId", volumeID, "err", err)
		default:
			slog.ErrorContext(ctx, "DetachVolume: QMP device_del failed", "volumeId", volumeID, "err", err)
			return "", fmt.Errorf("QMP device_del: %w", err)
		}

		// device_del only requests the unplug; QEMU frees the block node once the
		// guest ACKs it (DEVICE_DELETED). Wait for that real completion signal
		// instead of blindly sleeping, so blockdev-del isn't attempted while the
		// node still has a user. A miss (timeout, event drained by a racing read,
		// or a resumed/forced detach with no fresh unplug in flight) falls
		// through to the bounded retry below unchanged.
		if deviceDelIssued && m.deps.DeviceDeletedTimeout > 0 {
			if waitErr := waitForDeviceDeletedEvent(ctx, instance.QMPClient, deviceID, m.deps.DeviceDeletedTimeout, instance.ID); waitErr != nil {
				slog.DebugContext(ctx, "DetachVolume: DEVICE_DELETED not observed, falling back to blockdev-del retry",
					"volumeId", volumeID, "err", waitErr)
			}
		} else if m.deps.DetachDelay > 0 {
			time.Sleep(m.deps.DetachDelay)
		}

		// blockdev-del with bounded retry on "node is in use".
		if blockdevErr := m.tryBlockdevDel(ctx, instance, nodeName); blockdevErr != nil {
			slog.ErrorContext(ctx, "DetachVolume: QMP blockdev-del failed, leaving volume state intact",
				"volumeId", volumeID, "err", blockdevErr)
			return "", fmt.Errorf("QMP blockdev-del: %w", blockdevErr)
		}

		// object-del (best-effort).
		if _, iothreadErr := sendQMPCommand(ctx, instance.QMPClient, qmp.QMPCommand{
			Execute:   "object-del",
			Arguments: map[string]any{"id": iothreadID},
		}, instance.ID); iothreadErr != nil {
			slog.WarnContext(ctx, "DetachVolume: QMP object-del iothread failed (non-fatal)",
				"volumeId", volumeID, "err", iothreadErr)
		}
	} else {
		slog.WarnContext(ctx, "DetachVolume: QEMU process gone, skipping QMP unplug and sealing directly",
			"volumeId", volumeID, "instanceId", instance.ID)
	}

	// Unpublish drives the synchronous block-map seal to the backend. On
	// failure the volume's local WAL is retained, so keep the volume attached
	// and return the error; an AWS-CLI retry re-drives the seal and same-node
	// reattach still works meanwhile.
	if m.deps.VolumeMounter != nil {
		if err := m.deps.VolumeMounter.UnmountOne(ctx, instance.AccountID, ebsReq); err != nil {
			slog.ErrorContext(ctx, "DetachVolume: unpublish seal failed, leaving volume attached",
				"volumeId", volumeID, "err", err)
			return "", fmt.Errorf("unpublish seal: %w", err)
		}
	}

	// The disk is gone, so the mapping goes whether or not the metadata write
	// lands. A failed write fails the request, and the retry finishes it.
	var recordErr error
	if m.deps.VolumeStateUpdater != nil && held.InstanceID == instance.ID {
		if err := m.deps.VolumeStateUpdater.MarkVolumeDetached(instance.AccountID, volumeID, held); err != nil {
			slog.ErrorContext(ctx, "DetachVolume: unplugged, but failed to record the detach",
				"volumeId", volumeID, "err", err)
			recordErr = fmt.Errorf("record detach of volume %s: %w", volumeID, err)
		}
	}

	// State cleanup.
	instance.EBSRequests.Mu.Lock()
	for i, req := range instance.EBSRequests.Requests {
		if req.Name == volumeID {
			instance.EBSRequests.Requests = append(instance.EBSRequests.Requests[:i], instance.EBSRequests.Requests[i+1:]...)
			break
		}
	}
	instance.EBSRequests.Mu.Unlock()

	m.UpdateState(id, func(v *VM) {
		if v.Instance == nil {
			return
		}
		filtered := make([]*ec2.InstanceBlockDeviceMapping, 0, len(v.Instance.BlockDeviceMappings))
		for _, bdm := range v.Instance.BlockDeviceMappings {
			if bdm.Ebs != nil && bdm.Ebs.VolumeId != nil && *bdm.Ebs.VolumeId == volumeID {
				continue
			}
			filtered = append(filtered, bdm)
		}
		v.Instance.BlockDeviceMappings = filtered
	})

	if err := m.writeRunningState(); err != nil {
		slog.ErrorContext(ctx, "DetachVolume: failed to write state", "err", err)
	}
	if recordErr != nil {
		return "", recordErr
	}

	slog.InfoContext(ctx, "Volume detached successfully", "volumeId", volumeID, "instanceId", instance.ID)
	return ebsReq.DeviceName, nil
}

// finishRecordedDetach completes a detach whose unplug and mapping removal
// finished but whose metadata write did not. With no attachment of this
// instance recorded, the volume is not attached here.
func (m *Manager) finishRecordedDetach(ctx context.Context, instance *VM, volumeID, device string) (string, error) {
	if m.deps.VolumeStateUpdater == nil {
		return "", fmt.Errorf("%w: %s", ErrVolumeNotAttached, volumeID)
	}
	held, err := m.deps.VolumeStateUpdater.VolumeAttachment(instance.AccountID, volumeID)
	if err != nil {
		return "", fmt.Errorf("read the attachment of volume %s: %w", volumeID, err)
	}
	if held.InstanceID != instance.ID {
		return "", fmt.Errorf("%w: %s", ErrVolumeNotAttached, volumeID)
	}
	if device != "" && held.Device != "" && device != held.Device {
		return "", fmt.Errorf("%w: requested %s, recorded %s", ErrVolumeDeviceMismatch, device, held.Device)
	}
	if err := m.deps.VolumeStateUpdater.MarkVolumeDetached(instance.AccountID, volumeID, held); err != nil {
		return "", fmt.Errorf("record detach of volume %s: %w", volumeID, err)
	}
	slog.InfoContext(ctx, "DetachVolume: finished the detach a failed metadata write left", "volumeId", volumeID, "instanceId", instance.ID)
	return held.Device, nil
}

// markDetaching records, before the first unplug step, that the guest may no
// longer hold volumeID. The running state is written so a restart keeps it.
func (m *Manager) markDetaching(ctx context.Context, instance *VM, volumeID string) {
	instance.EBSRequests.Mu.Lock()
	for i := range instance.EBSRequests.Requests {
		if instance.EBSRequests.Requests[i].Name == volumeID {
			instance.EBSRequests.Requests[i].Detaching = true
		}
	}
	instance.EBSRequests.Mu.Unlock()
	if err := m.writeRunningState(); err != nil {
		slog.ErrorContext(ctx, "DetachVolume: failed to write the detaching mark", "volumeId", volumeID, "err", err)
	}
}

// ConfirmHeldVolume runs confirm only while instance id maps volumeID at
// device with no detach begun, and reports whether it held the volume. The
// attach lock is held throughout, so no detach starts between check and write.
func (m *Manager) ConfirmHeldVolume(id, volumeID, device string, confirm func() error) (bool, error) {
	instance, ok := m.Get(id)
	if !ok {
		return false, nil
	}
	instance.attachMu.Lock()
	defer instance.attachMu.Unlock()
	if !holdsVolume(instance, volumeID, device) {
		return false, nil
	}
	return true, confirm()
}

// holdsVolume reports a mapping of volumeID at device with no detach begun. A
// hot attach adds the mapping only after device_add, so this tells a disk the
// guest holds from an attachment only recorded.
func holdsVolume(instance *VM, volumeID, device string) bool {
	instance.EBSRequests.Mu.Lock()
	defer instance.EBSRequests.Mu.Unlock()
	for _, req := range instance.EBSRequests.Requests {
		if req.Name == volumeID {
			return !req.Detaching && (device == "" || req.DeviceName == "" || req.DeviceName == device)
		}
	}
	return false
}

// fencedGuestProbeTimeout bounds the QMP probe of a fenced guest with no PID file.
const fencedGuestProbeTimeout = 2 * time.Second

// fencedGuestGone reports whether a fenced instance's QEMU has exited. With no
// PID file, as the fence's QMP quit path leaves it, the guest counts as gone
// only when its QMP socket no longer answers.
func fencedGuestGone(ctx context.Context, instance *VM) bool {
	pid, err := hostprocess.ReadPidFile(instance.ID)
	if err == nil {
		return hostprocess.ProcessExited(pid)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if instance.QMPClient == nil {
		return true
	}
	_, err = sendQMPCommandWithTimeout(ctx, instance.QMPClient,
		qmp.QMPCommand{Execute: "query-status"}, instance.ID, fencedGuestProbeTimeout)
	return err != nil && !strings.HasPrefix(err.Error(), "QMP error:")
}

// waitForDeviceDeletedEvent blocks until QEMU emits a DEVICE_DELETED event
// matching deviceID or timeout elapses, returning nil only on a match. It
// takes over the QMP connection directly (no in-flight command is expected
// while it runs) rather than going through sendQMPCommand, since the signal
// we need is an async event, not a command reply.
//
// A read-deadline timeout is benign (message boundary, connection stays
// healthy once the deferred deadline reset below runs), so it must not force
// the costly full QMP reconnect that q.Dead triggers. encoding/json.Decoder
// caches read errors on itself permanently, though, so the *json.Decoder is
// swapped in place instead — cheap, and safe since nothing was read off the
// wire for the pending value. Any other decode error (EOF, malformed
// message) leaves the stream position genuinely unknown, so q.Dead is set
// exactly as sendQMPCommand does. Either way DetachVolume tolerates a miss
// via the bounded blockdev-del retry, so this never blocks the caller.
func waitForDeviceDeletedEvent(ctx context.Context, q *qmp.QMPClient, deviceID string, timeout time.Duration, instanceID string) error {
	if q == nil || q.Conn == nil || q.Decoder == nil {
		return fmt.Errorf("QMP client is not initialized")
	}

	q.Mu.Lock()
	defer q.Mu.Unlock()

	if q.Dead {
		return fmt.Errorf("QMP client is disconnected")
	}

	if err := q.Conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return fmt.Errorf("set read deadline: %w", err)
	}
	defer func() { _ = q.Conn.SetReadDeadline(time.Time{}) }()

	for {
		var msg struct {
			Event string `json:"event"`
			Data  struct {
				Device string `json:"device"`
				Path   string `json:"path"`
			} `json:"data"`
		}
		if err := q.Decoder.Decode(&msg); err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				// Replace the poisoned Decoder but keep the healthy conn.
				q.Decoder = json.NewDecoder(q.Conn)
			} else {
				q.Dead = true
			}
			return fmt.Errorf("decode error waiting for DEVICE_DELETED: %w", err)
		}
		if msg.Event != "DEVICE_DELETED" {
			// Nothing else should be in flight on this connection while we
			// hold q.Mu, but tolerate and skip any stray message rather than
			// treating it as our signal.
			continue
		}
		if msg.Data.Device == deviceID || strings.Contains(msg.Data.Path, deviceID) {
			return nil
		}
		slog.DebugContext(ctx, "waitForDeviceDeletedEvent: DEVICE_DELETED for a different device, still waiting",
			"wantDevice", deviceID, "gotDevice", msg.Data.Device, "instanceId", instanceID)
	}
}

// tryBlockdevDel issues blockdev-del with bounded retry on "is in use" errors.
// QEMU surfaces this as GenericError while NBD teardown and in-flight I/O drain.
func (m *Manager) tryBlockdevDel(ctx context.Context, instance *VM, nodeName string) error {
	var lastErr error
	for attempt := 1; attempt <= blockdevDelMaxAttempts; attempt++ {
		_, err := sendQMPCommand(ctx, instance.QMPClient, qmp.QMPCommand{
			Execute:   "blockdev-del",
			Arguments: map[string]any{"node-name": nodeName},
		}, instance.ID)
		if err == nil {
			if attempt > 1 {
				slog.InfoContext(ctx, "DetachVolume: blockdev-del succeeded after retry",
					"nodeName", nodeName, "attempts", attempt)
			}
			return nil
		}
		// A prior detach already removed the block node (e.g. an AWS-CLI retry
		// after the unpublish seal failed): treat as success so the retry
		// resumes through object-del to the seal instead of wedging on a
		// now-absent node.
		if isQMPNodeNotFound(err) {
			slog.InfoContext(ctx, "DetachVolume: block node already removed (resuming detach)",
				"nodeName", nodeName, "err", err)
			return nil
		}
		lastErr = err
		if !isQMPNodeInUse(err) {
			return err
		}
		if attempt == blockdevDelMaxAttempts {
			break
		}
		slog.DebugContext(ctx, "DetachVolume: blockdev-del busy, retrying",
			"nodeName", nodeName, "attempt", attempt, "err", err)
		if m.deps.DetachDelay > 0 {
			time.Sleep(m.deps.DetachDelay)
		}
	}
	return lastErr
}

// isQMPDeviceNotFound reports whether err is a QMP DeviceNotFound error,
// making device_del idempotent across retries.
func isQMPDeviceNotFound(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "DeviceNotFound")
}

// isQMPNodeInUse reports whether err is a QMP GenericError for a node still in
// use. Matches both "is in use" and "is still in use" phrasing.
func isQMPNodeInUse(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "in use")
}

// isQMPNodeNotFound reports whether err is a QMP error for a block node that no
// longer exists. blockdev-del on an already-removed node returns this (QEMU:
// "Failed to find node with node-name=..."), making blockdev-del idempotent
// across detach retries — mirroring isQMPDeviceNotFound for device_del.
func isQMPNodeNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Failed to find node") || strings.Contains(msg, "Cannot find device")
}
