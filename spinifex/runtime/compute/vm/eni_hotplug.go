package vm

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"
)

// eniPipelineSettings governs the query-pci polling cadence of the
// HotPlugENI / HotUnplugENI pipelines. Overridable for tests via the
// package-level seam below.
type eniPipelineSettings struct {
	AttachPollInterval time.Duration
	AttachPollMax      int
	DetachPollInterval time.Duration
	DetachPollMaxSoft  int // !force timeout = interval * max
	DetachPollMaxForce int // force=true short-circuits after this many polls
}

var eniPipeline = eniPipelineSettings{
	AttachPollInterval: 200 * time.Millisecond,
	AttachPollMax:      25, // 5s total
	DetachPollInterval: 200 * time.Millisecond,
	DetachPollMaxSoft:  25, // 5s for graceful detach
	DetachPollMaxForce: 5,  // 1s for force=true
}

// newDeviceController is the production factory bound to the live
// QMPClient on the VM. Tests override this seam to inject a
// StubDeviceController without touching the VM's QMP socket.
var newDeviceController = func(v *VM) DeviceController {
	return NewQMPDeviceController(v.QMPClient, v.ID)
}

// HotPlugENIResult carries the slot index assigned to a successful hot-plug.
type HotPlugENIResult struct {
	Slot int
}

// HotPlugENI runs the 4-step attach pipeline: (1) tap+OVS, (2) netdev_add,
// (3) device_add, (4) poll query-pci. On failure, prior steps are rolled back
// and the slot is returned. Instance must be running with a live QMPClient.
func (m *Manager) HotPlugENI(ctx context.Context, instance *VM, eniID, mac string) (HotPlugENIResult, error) {
	if instance == nil {
		return HotPlugENIResult{}, ErrInstanceNotFound
	}
	if status := m.Status(instance); status != StateRunning {
		return HotPlugENIResult{}, fmt.Errorf("%w: cannot hot-plug ENI on instance %s in state %s",
			ErrInvalidTransition, instance.ID, status)
	}
	if instance.QMPClient == nil {
		return HotPlugENIResult{}, fmt.Errorf("%w: instance %s", ErrQMPUnavailable, instance.ID)
	}

	// Runs after the Mu unlock below (LIFO defers): telemetryTaps re-acquires
	// the lock to include the hot-plugged ENI's tap in NetworkIn/Out.
	defer refreshTelemetryMeta(instance)

	instance.ENIRequests.Mu.Lock()
	defer instance.ENIRequests.Mu.Unlock()

	if existing, ok := instance.ENIRequests.AttachedByENIID[eniID]; ok {
		// Idempotent re-attach against the same instance is a noop —
		// returning the existing slot lets the handler treat the call as
		// a successful state confirmation.
		return HotPlugENIResult{Slot: existing}, nil
	}

	if len(instance.ENIRequests.AvailableSlots) == 0 {
		return HotPlugENIResult{}, ErrAttachmentLimitExceeded
	}
	slot := instance.ENIRequests.AvailableSlots[0]
	instance.ENIRequests.AvailableSlots = instance.ENIRequests.AvailableSlots[1:]
	if instance.ENIRequests.AttachedByENIID == nil {
		instance.ENIRequests.AttachedByENIID = make(map[string]int)
	}
	instance.ENIRequests.AttachedByENIID[eniID] = slot

	dc := bindDeviceContext(ctx, newDeviceController(instance))
	netdevID := eniNetdevID(slot)
	deviceID := eniDeviceID(slot)
	tapName := TapDeviceName(eniID)
	busID := eniBusID(slot)

	// A hot-plugged ENI must land on the same vhost/multiqueue settings the
	// cold-boot path uses, or an instance performs differently depending on
	// how its NIC arrived.
	queues := NICQueues(instance.Config.CPUCount)

	// Step 1: tap device + OVS port on br-int (carries OVN iface-id binding).
	if err := m.setupENITap(instance.ID, eniID, mac, queues); err != nil {
		m.releaseSlotLocked(instance, eniID, slot)
		return HotPlugENIResult{}, fmt.Errorf("tap/ovs setup: %w", err)
	}

	// Step 2: QMP netdev_add.
	netdevArgs := map[string]any{
		"type":       "tap",
		"id":         netdevID,
		"ifname":     tapName,
		"script":     "no",
		"downscript": "no",
		"vhost":      true,
	}
	if queues > 1 {
		netdevArgs["queues"] = queues
	}
	if err := dc.NetdevAdd(netdevArgs); err != nil {
		m.cleanupENITap(instance.ID, eniID, tapName)
		m.releaseSlotLocked(instance, eniID, slot)
		return HotPlugENIResult{}, fmt.Errorf("QMP netdev_add: %w", err)
	}

	// Step 3: QMP device_add. The offload suppression set rides along: a
	// hot-plugged NIC gets the same contract a launched one does.
	// Step 3: QMP device_add. The offload suppression set rides along: a
	// hot-plugged NIC gets the same contract a launched one does. The set is
	// the full canonical contract filtered to what the RUNNING QEMU reports
	// through device-list-properties — the running process's capabilities are
	// the truth for this VM, whether it predates an upgrade or a rollback. A
	// nil policy — the default — passes no properties; a capability check
	// that cannot run keeps the full canonical set (fail closed): if the
	// running process rejects a property, the device_add failure path rolls
	// the hot-plug back loudly rather than leaving offloads enabled silently.
	var offloadSuppression []string
	if s := m.deps.GuestOffloadSuppression; s != nil {
		offloadSuppression = guestOffloadSuppressionProps
		if accepted, err := dc.DeviceListProperties("virtio-net-pci"); err != nil {
			slog.Warn("ENI hot-plug: cannot read the running QEMU's device properties; keeping the full suppression set",
				"instance", instance.ID, "err", err)
		} else {
			acceptedSet := make(map[string]bool, len(accepted))
			for _, p := range accepted {
				acceptedSet[p] = true
			}
			filtered := make([]string, 0, len(guestOffloadSuppressionProps))
			for _, prop := range guestOffloadSuppressionProps {
				if acceptedSet[prop] {
					filtered = append(filtered, prop)
				}
			}
			// A successful response that names none of the canonical
			// properties cannot be trusted to describe the device: keep the
			// full suppression set rather than hot-plug with QEMU defaults.
			if len(filtered) > 0 {
				offloadSuppression = filtered
			} else {
				slog.Warn("ENI hot-plug: the running QEMU's property list names none of the canonical properties; keeping the full suppression set",
					"instance", instance.ID)
			}
		}
	}
	deviceArgs := virtioNetDeviceArgs(deviceID, busID, netdevID, mac, queues, offloadSuppression)
	if err := dc.DeviceAdd(deviceArgs); err != nil {
		_ = dc.NetdevDel(netdevID)
		m.cleanupENITap(instance.ID, eniID, tapName)
		m.releaseSlotLocked(instance, eniID, slot)
		return HotPlugENIResult{}, fmt.Errorf("QMP device_add: %w", err)
	}

	// Step 4: poll query-pci until the guest materializes the device.
	if err := waitForPCIDevice(dc, deviceID, true); err != nil {
		_ = dc.DeviceDel(deviceID)
		_ = dc.NetdevDel(netdevID)
		m.cleanupENITap(instance.ID, eniID, tapName)
		m.releaseSlotLocked(instance, eniID, slot)
		return HotPlugENIResult{}, fmt.Errorf("query-pci wait (attach): %w", err)
	}

	slog.InfoContext(ctx, "ENI hot-plugged",
		"instanceId", instance.ID, "eniId", eniID, "slot", slot,
		"deviceId", deviceID, "netdevId", netdevID, "tap", tapName)
	return HotPlugENIResult{Slot: slot}, nil
}

// HotUnplugENI runs the reverse 4-step detach pipeline. force=true shortens
// the poll budget at the cost of potentially leaving a dangling device.
func (m *Manager) HotUnplugENI(ctx context.Context, instance *VM, eniID string, force bool) error {
	if instance == nil {
		return ErrInstanceNotFound
	}
	if status := m.Status(instance); status != StateRunning {
		return fmt.Errorf("%w: cannot hot-unplug ENI from instance %s in state %s",
			ErrInvalidTransition, instance.ID, status)
	}
	if instance.QMPClient == nil {
		return fmt.Errorf("%w: instance %s", ErrQMPUnavailable, instance.ID)
	}

	// Runs after the Mu unlock below (LIFO defers): telemetryTaps re-acquires
	// the lock to drop the detached ENI's tap from NetworkIn/Out.
	defer refreshTelemetryMeta(instance)

	instance.ENIRequests.Mu.Lock()
	defer instance.ENIRequests.Mu.Unlock()

	slot, ok := instance.ENIRequests.AttachedByENIID[eniID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrENINotAttached, eniID)
	}

	dc := bindDeviceContext(ctx, newDeviceController(instance))
	netdevID := eniNetdevID(slot)
	deviceID := eniDeviceID(slot)
	tapName := TapDeviceName(eniID)

	// Step 1: device_del (guest driver release request).
	if err := dc.DeviceDel(deviceID); err != nil {
		if !force {
			return fmt.Errorf("QMP device_del: %w", err)
		}
		slog.WarnContext(ctx, "HotUnplugENI: device_del failed (force=true, continuing)",
			"instanceId", instance.ID, "eniId", eniID, "err", err)
	}

	// Step 2: poll query-pci for absence. force=true uses a shorter budget.
	if err := waitForPCIDevice(dc, deviceID, false); err != nil {
		if !force {
			return fmt.Errorf("query-pci wait (detach): %w", err)
		}
		slog.WarnContext(ctx, "HotUnplugENI: device removal not observed (force=true, continuing)",
			"instanceId", instance.ID, "eniId", eniID, "err", err)
	}

	// Step 3: QMP netdev_del.
	if err := dc.NetdevDel(netdevID); err != nil {
		slog.WarnContext(ctx, "HotUnplugENI: netdev_del failed (continuing detach)",
			"instanceId", instance.ID, "eniId", eniID, "err", err)
	}

	// Step 4: OVS port + tap teardown (idempotent).
	m.cleanupENITap(instance.ID, eniID, tapName)

	delete(instance.ENIRequests.AttachedByENIID, eniID)
	instance.ENIRequests.AvailableSlots = append(instance.ENIRequests.AvailableSlots, slot)

	slog.InfoContext(ctx, "ENI hot-unplugged",
		"instanceId", instance.ID, "eniId", eniID, "slot", slot, "force", force)
	return nil
}

// releaseSlotLocked returns slot to the free-list and clears the
// AttachedByENIID entry. Caller must hold instance.ENIRequests.Mu.
func (m *Manager) releaseSlotLocked(instance *VM, eniID string, slot int) {
	delete(instance.ENIRequests.AttachedByENIID, eniID)
	instance.ENIRequests.AvailableSlots = append(instance.ENIRequests.AvailableSlots, slot)
}

// waitForPCIDevice polls QueryPCI until deviceID is present or absent.
// Attach and detach use distinct budgets from the eniPipeline settings.
func waitForPCIDevice(dc DeviceController, deviceID string, wantPresent bool) error {
	interval := eniPipeline.AttachPollInterval
	maxAttempts := eniPipeline.AttachPollMax
	if !wantPresent {
		interval = eniPipeline.DetachPollInterval
		maxAttempts = eniPipeline.DetachPollMaxSoft
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		devs, err := dc.QueryPCI()
		if err != nil {
			return fmt.Errorf("query-pci attempt %d: %w", attempt, err)
		}
		found := slices.ContainsFunc(devs, func(d PCIDevice) bool {
			return d.QDevID == deviceID
		})
		if found == wantPresent {
			return nil
		}
		if attempt < maxAttempts {
			eniPipelineSleep(interval)
		}
	}
	return fmt.Errorf("%w: device %s want_present=%v", ErrENIPipelineTimeout, deviceID, wantPresent)
}

// eniPipelineSleep is the sleep seam used by waitForPCIDevice. Tests
// override it to drive poll cadence without burning wall-clock time.
var eniPipelineSleep = time.Sleep

// SetHotPlugTestSeams swaps the device-controller factory and poll sleep for a
// test, returning a restore func for t.Cleanup. Pass nil to leave a seam untouched.
func SetHotPlugTestSeams(factory func(*VM) DeviceController, sleep func(time.Duration)) (restore func()) {
	origFactory := newDeviceController
	origSleep := eniPipelineSleep
	if factory != nil {
		newDeviceController = factory
	}
	if sleep != nil {
		eniPipelineSleep = sleep
	}
	return func() {
		newDeviceController = origFactory
		eniPipelineSleep = origSleep
	}
}

// setupENITap creates the tap on br-int and wires the OVS port carrying the
// OVN binding (iface-id) and attached MAC, via the shared NetworkPlumber. A
// nil plumber (unit-test managers) is a noop, mirroring setupExtraENINICs.
func (m *Manager) setupENITap(instanceID, eniID, mac string, queues int) error {
	if m.deps.NetworkPlumber == nil {
		return nil
	}
	spec := VPCTapSpec(eniID, mac, queues, m.deps.GuestMTU)
	if err := m.deps.NetworkPlumber.SetupTap(spec); err != nil {
		return fmt.Errorf("setup tap %s for eni %s on instance %s: %w", spec.Name, eniID, instanceID, err)
	}
	return nil
}

// cleanupENITap removes the tap and its OVS port. Idempotent (CleanupTap
// tolerates already-absent state); a nil plumber is a noop. Failures are
// logged, not returned — rollback/detach must make best-effort progress.
func (m *Manager) cleanupENITap(instanceID, eniID, tapName string) {
	if m.deps.NetworkPlumber == nil {
		return
	}
	if err := m.deps.NetworkPlumber.CleanupTap(tapName); err != nil {
		slog.Warn("ENI hot-plug tap cleanup failed",
			"instanceId", instanceID, "eniId", eniID, "tap", tapName, "err", err)
	}
}
