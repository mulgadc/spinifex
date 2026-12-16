package ochre

import (
	"fmt"

	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/gpu"
)

// gpuSnapshotter reports the current GPU/MIG pool. Narrowed to Snapshot so
// this package depends on neither Claim nor Release — those happen inside the
// shared system-instance launch path, not here.
type gpuSnapshotter interface {
	Snapshot() []gpu.PoolEntry
}

// checkCapacity reports whether the free pool (whole devices or MIG slices)
// has at least one entry with minVRAMMiB free. It is a fast pre-admission
// check only: the deeper claim/allocate decision still happens inside the
// shared RunInstances path when the VM actually launches, so a device can
// still be lost to a racing launch between this check and that claim — the
// guest fails to boot in that rare case, not silently OOMs.
//
// Free means both axes the pool tracks: Available is device health, which
// Release clears when a vfio rebind fails, while InstanceID is occupancy.
// Claim tests both, and so must this — a claimed device keeps Available=true.
func checkCapacity(snapshot []gpu.PoolEntry, minVRAMMiB int) error {
	if minVRAMMiB <= 0 {
		return fmt.Errorf("bedrock: invalid MinVRAMMiB %d", minVRAMMiB)
	}
	// An available device with 0 MiB reported is undiscoverable VRAM, not an
	// exhausted or tiny device — memMiB >= minVRAMMiB below would otherwise
	// read it as "too small" and blame capacity for a data-gap problem.
	var unknownVRAM *gpu.PoolEntry
	for i := range snapshot {
		entry := &snapshot[i]
		if !entry.Available || entry.InstanceID != "" {
			continue
		}
		memMiB := entry.Device.MemoryMiB
		if entry.MIGInstance != nil {
			memMiB = entry.MIGInstance.Profile.MemoryMiB
		}
		if memMiB >= int64(minVRAMMiB) {
			return nil
		}
		if memMiB == 0 && unknownVRAM == nil {
			unknownVRAM = entry
		}
	}
	if unknownVRAM != nil {
		return awserrors.Errorf(awserrors.ErrorModelNotReadyException,
			"bedrock: GPU %s (%s, vendor:device %s:%s) has undiscoverable VRAM (reported 0 MiB); "+
				"add it to the gpu model catalog or set memory_mib in a GPUModelOverride for it",
			unknownVRAM.Device.PCIAddress, unknownVRAM.Device.Model,
			unknownVRAM.Device.VendorID, unknownVRAM.Device.DeviceID)
	}
	return awserrors.Errorf(awserrors.ErrorModelNotReadyException,
		"bedrock: no free GPU device has %d MiB of VRAM free", minVRAMMiB)
}

// admitCapacity checks minVRAMMiB against snapshotter's current free pool.
// A nil snapshotter (no GPU manager: passthrough disabled or no GPUs present)
// admits nothing, since every self-host model in the catalog requires a GPU.
func admitCapacity(snapshotter gpuSnapshotter, minVRAMMiB int) error {
	if snapshotter == nil {
		return awserrors.Errorf(awserrors.ErrorModelNotReadyException, "bedrock: no GPU manager on this node")
	}
	return checkCapacity(snapshotter.Snapshot(), minVRAMMiB)
}

// admitBundleCapacity resolves modelID's co-serve group in the catalog and
// admits it as a single claim sized to the group's summed MinVRAMMiB floor,
// never as independent per-member claims. A standalone model (no group) is
// the degenerate one-member case, so it admits exactly as admitCapacity does
// today — this is bundle-of-one, not a second code path.
func admitBundleCapacity(snapshotter gpuSnapshotter, modelID string) error {
	total, _, found := CoServeGroupVRAMMiB(modelID)
	if !found {
		return awserrors.Errorf(awserrors.ErrorResourceNotFoundException, "bedrock: unknown model %s", modelID)
	}
	return admitCapacity(snapshotter, total)
}
