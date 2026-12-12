package vm

import (
	"errors"
	"fmt"
)

// ErrInstanceNotFound is returned by manager methods that look up an
// instance by id when no entry exists in the running map.
var ErrInstanceNotFound = errors.New("instance not found")

// ErrInvalidTransition is returned when a lifecycle method cannot run
// because the instance's current state does not permit the target
// transition (e.g. Stop on an already-stopped instance).
var ErrInvalidTransition = errors.New("invalid state transition")

// ErrVolumeSealFailed wraps a failed volume unmount during teardown: the
// block map was not sealed to the object store. Fatal to the DRAIN phase,
// because stopping viperblock next is what tears the volume's state.
var ErrVolumeSealFailed = errors.New("volume seal failed")

// VolumeUnpublishError is one volume an unmount left exported. A VolumeMounter
// reports each such volume with it, so the manager knows which publishes a
// later terminate leaves in place.
type VolumeUnpublishError struct {
	VolumeID string
	Err      error
}

func (e *VolumeUnpublishError) Error() string {
	return fmt.Sprintf("seal %s: %v", e.VolumeID, e.Err)
}

func (e *VolumeUnpublishError) Unwrap() error { return e.Err }

// volumesLeftPublished returns the volumes an unmount error leaves exported:
// one VolumeUnpublishError per volume, joined. An error that names none leaves
// the outcome of every volume unknown, so all of them are returned.
func volumesLeftPublished(err error, volumes []string) []string {
	if err == nil {
		return nil
	}
	parts := []error{err}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		parts = joined.Unwrap()
	}
	var named []string
	for _, part := range parts {
		if ve, ok := errors.AsType[*VolumeUnpublishError](part); ok {
			named = append(named, ve.VolumeID)
		}
	}
	if len(named) == 0 {
		return append([]string(nil), volumes...)
	}
	return named
}

// ErrAttachmentLimitExceeded is returned by AttachVolume when the
// instance has no free /dev/sd[f-p] slot to assign.
var ErrAttachmentLimitExceeded = errors.New("attachment limit exceeded")

// ErrVolumeNotAttached is returned by DetachVolume when the supplied
// volumeID is not present in the instance's EBSRequests.
var ErrVolumeNotAttached = errors.New("volume not attached to instance")

// ErrVolumeSettling is returned by a mount while this node is still sealing
// the volume's export from an earlier attachment.
var ErrVolumeSettling = errors.New("volume is still being detached from an earlier attachment")

// ErrVolumeNotDetachable is returned by DetachVolume when the target
// volume is a boot or EFI volume that cannot be hot-unplugged.
var ErrVolumeNotDetachable = errors.New("volume cannot be detached")

// ErrVolumeDeviceMismatch is returned by DetachVolume when the caller
// supplies a device name that does not match the recorded attachment.
var ErrVolumeDeviceMismatch = errors.New("volume device name mismatch")

// ErrMountAmbiguous is returned by VolumeMounter.Mount and MountOne when a sent
// publish got no usable export back (bad reply, timeout, cancelled caller), so
// the provider may have started one; it is unpublished so it is not orphaned.
var ErrMountAmbiguous = errors.New("publish reply carried no usable export")

// ErrENINotAttached is returned by HotUnplugENI when the supplied ENI id
// is not present in the instance's ENIRequests.AttachedByENIID map.
var ErrENINotAttached = errors.New("ENI not attached to instance")

// ErrENIAttachmentChanged is returned by HotUnplugENIIf when the caller's
// attachment no longer holds the ENI, so the device is left alone.
var ErrENIAttachmentChanged = errors.New("ENI attachment changed before the unplug")

// ErrENISlotTaken is returned by ReplugENIIf when another ENI holds the slot
// the attachment record names.
var ErrENISlotTaken = errors.New("ENI slot held by another interface")

// ErrENIPipelineTimeout is returned by HotPlugENI / HotUnplugENI when the
// query-pci poll did not observe the expected materialization (attach) or
// removal (detach) within the configured budget.
var ErrENIPipelineTimeout = errors.New("ENI hot-plug pipeline timed out")

// ErrQMPUnavailable is returned by hot-plug entry points when the
// instance has no live QMPClient (daemon restart mid-launch, terminated
// VM, etc).
var ErrQMPUnavailable = errors.New("QMP unavailable for instance")

// ErrStoppedInstanceClaimed is returned by StateStore.ClaimStoppedInstance
// when a concurrent caller already claimed (or the record was otherwise
// removed from) the stopped-instance store for the given id. The caller
// lost the race and must not proceed to allocate resources or launch qemu
// for that instance.
var ErrStoppedInstanceClaimed = errors.New("stopped instance already claimed")

// ErrRecoveryClaimLost is returned when the CAS that takes an instance off a
// node that stopped heartbeating did not land: another survivor won it, or the
// record changed underneath the attempt. Losing is ordinary, so the caller
// moves on rather than retrying.
var ErrRecoveryClaimLost = errors.New("instance recovery claim lost")

// ErrVolumeInUse is returned by AttachVolume when another attach holds the
// volume's attachment and the guest does not hold the disk.
var ErrVolumeInUse = errors.New("volume is in use")
