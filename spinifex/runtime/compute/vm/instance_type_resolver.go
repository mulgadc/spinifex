package vm

import "time"

// InstanceTypeSpec carries the QEMU-relevant numbers for an instance type
// (vCPU/memory/architecture) without dragging the EC2 SDK type into the vm
// package.
type InstanceTypeSpec struct {
	VCPUs        int
	MemoryMiB    int
	Architecture string
}

// InstanceTypeResolver returns the spec for an instance type name (e.g.
// "t3.micro"). Returns ok=false when the type is unknown to the host.
type InstanceTypeResolver interface {
	Resolve(name string) (spec InstanceTypeSpec, ok bool)
}

// ResourceController reserves and releases capacity for an instance type.
// Allocation is keyed by name so callers don't need to round-trip the EC2
// SDK type. The real implementation is the daemon's ResourceManager.
type ResourceController interface {
	Allocate(instanceType string) error
	// AllocateAdopted reserves for a guest restored on startup, whose volume is
	// already open on this node, so it is not refused for viperblock memory.
	AllocateAdopted(instanceType string) error
	Deallocate(instanceType string)
	// BindExport gives the allocation just made its owner's instance ID, so its
	// pending viperblock charge ends with that instance and no other.
	BindExport(id string)
	// ExportOpened ends instance id's pending charge once QEMU has opened its drives.
	ExportOpened(id string)
	// ReleaseToReservation returns instanceType's compute to the capacity
	// reservation reservationID instead of the general pool — the net-zero
	// inverse of the launch-time swap, used when a reservation-bound instance
	// stops or terminates. Frees to the general pool if the reservation is gone.
	ReleaseToReservation(reservationID, instanceType string)
	// CanAllocate returns how many instances of instanceType could be
	// allocated right now (0 to count). Used by the crash-recovery
	// scheduler to avoid restarting a VM the host can't fit.
	CanAllocate(instanceType string, count int) int
}

// VolumeAttachment identifies one attachment of a volume. AttachedAt tells
// apart successive attachments of the same instance.
type VolumeAttachment struct {
	InstanceID string
	AttachedAt time.Time
	// Device is the API-form device the document records. It is not part
	// of the attachment's identity.
	Device string
}

// VolumeStateUpdater is the narrow slice of the volume service the manager
// touches to record attachments. Each write is a compare-and-set.
type VolumeStateUpdater interface {
	// MarkVolumeAttached records attachment on an available volume and
	// returns it, or returns the attachment the same instance already holds.
	MarkVolumeAttached(accountID, volumeID, device string, attachment VolumeAttachment) (VolumeAttachment, error)
	// MarkVolumeDetached clears exactly attachment, and is nil when it is gone.
	MarkVolumeDetached(accountID, volumeID string, attachment VolumeAttachment) error
	// VolumeAttachment reads the attachment the volume's document records.
	VolumeAttachment(accountID, volumeID string) (VolumeAttachment, error)
}
