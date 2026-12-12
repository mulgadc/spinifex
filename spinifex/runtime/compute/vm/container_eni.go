package vm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/guestctr"
)

// A container guest takes a hot-plugged ENI as a veth pair: the host end joins
// br-int with the ENI's OVN binding, the peer moves into the guest as
// eth<slot>. The slot is the device index the attachment reports.

// hostLinkExists reports whether a link is in the host namespace. A seam for
// tests.
var hostLinkExists = func(name string) bool {
	_, err := os.Stat("/sys/class/net/" + name)
	return err == nil
}

// initContainerENISlots fills the slot pool of a container guest at launch and
// reserves the slot of each attachment the VPC records hold, so a new attach
// cannot take it while the guest has no link for it yet.
func (m *Manager) initContainerENISlots(instance *VM) error {
	var held map[string]int
	if m.deps.AttachedENISlots != nil {
		var err error
		if held, err = m.deps.AttachedENISlots(instance); err != nil {
			return fmt.Errorf("read the network interface attachments of %s: %w", instance.ID, err)
		}
	}
	m.initENIRequests(instance)
	m.Inspect(instance, func(v *VM) {
		v.ENIRequests.Mu.Lock()
		defer v.ENIRequests.Mu.Unlock()
		v.ENIRequests.AttachedByENIID = make(map[string]int, len(held))
		for eniID, slot := range held {
			adoptENISlotLocked(v, eniID, slot)
		}
	})
	return nil
}

func (m *Manager) hotPlugContainerENI(ctx context.Context, instance *VM, eniID, mac string) (HotPlugENIResult, error) {
	defer refreshTelemetryMeta(instance)
	instance.ENIRequests.Mu.Lock()
	defer instance.ENIRequests.Mu.Unlock()

	if existing, ok := instance.ENIRequests.AttachedByENIID[eniID]; ok {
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

	if err := m.plumbContainerENI(instance, eniID, mac, slot); err != nil {
		m.releaseSlotLocked(instance, eniID, slot)
		return HotPlugENIResult{}, err
	}
	slog.InfoContext(ctx, "ENI attached to container guest", "instanceId", instance.ID, "eniId", eniID, "slot", slot)
	return HotPlugENIResult{Slot: slot}, nil
}

func (m *Manager) hotUnplugContainerENI(ctx context.Context, instance *VM, eniID string, holds func() bool) error {
	defer refreshTelemetryMeta(instance)
	instance.ENIRequests.Mu.Lock()
	defer instance.ENIRequests.Mu.Unlock()

	if holds != nil && !holds() {
		return fmt.Errorf("%w: %s", ErrENIAttachmentChanged, eniID)
	}
	slot, ok := instance.ENIRequests.AttachedByENIID[eniID]
	if !ok {
		return fmt.Errorf("%w: %s", ErrENINotAttached, eniID)
	}
	// Deleting the host end removes the peer wherever the guest moved it.
	if m.deps.NetworkPlumber != nil {
		if err := m.deps.NetworkPlumber.CleanupTap(TapDeviceName(eniID)); err != nil {
			return fmt.Errorf("remove link of %s: %w", eniID, err)
		}
	}
	m.releaseSlotLocked(instance, eniID, slot)
	slog.InfoContext(ctx, "ENI detached from container guest", "instanceId", instance.ID, "eniId", eniID, "slot", slot)
	return nil
}

// ReplugENIIf gives a running container guest the link of an attached ENI
// again, in the slot its record names, when holds, called under the ENI
// mutex, reports true. It changes nothing when the link is already there.
func (m *Manager) ReplugENIIf(ctx context.Context, instance *VM, eniID, mac string, slot int, holds func() bool) error {
	if instance == nil {
		return ErrInstanceNotFound
	}
	if !isContainer(instance) {
		return errors.New("re-plug is for container guests only")
	}
	if status := m.Status(instance); status != StateRunning {
		return fmt.Errorf("%w: cannot re-plug ENI on instance %s in state %s", ErrInvalidTransition, instance.ID, status)
	}
	defer refreshTelemetryMeta(instance)
	instance.ENIRequests.Mu.Lock()
	defer instance.ENIRequests.Mu.Unlock()

	if holds != nil && !holds() {
		return fmt.Errorf("%w: %s", ErrENIAttachmentChanged, eniID)
	}
	for other, s := range instance.ENIRequests.AttachedByENIID {
		if (other == eniID) != (s == slot) {
			return fmt.Errorf("%w: %s slot %d, map has %s slot %d", ErrENISlotTaken, eniID, slot, other, s)
		}
	}
	adoptENISlotLocked(instance, eniID, slot)
	if hostLinkExists(TapDeviceName(eniID)) {
		return nil
	}
	if err := m.plumbContainerENI(instance, eniID, mac, slot); err != nil {
		return err
	}
	slog.InfoContext(ctx, "ENI link restored in container guest", "instanceId", instance.ID, "eniId", eniID, "slot", slot)
	return nil
}

// plumbContainerENI creates the veth pair of eniID and moves the peer into the
// guest as eth<slot>. A failed move removes the pair. A nil plumber (unit-test
// managers) is a noop, as in setupENITap.
func (m *Manager) plumbContainerENI(instance *VM, eniID, mac string, slot int) error {
	if m.deps.NetworkPlumber == nil {
		return nil
	}
	plumber, ok := m.deps.NetworkPlumber.(VethPlumber)
	if !ok {
		return errors.New("network plumber cannot create a veth pair")
	}
	spec := VPCTapSpec(eniID, mac, 1, m.deps.GuestMTU)
	peer := guestctr.ENIPeerName(instance.ID, slot)
	if err := plumber.SetupVeth(spec, peer); err != nil {
		return fmt.Errorf("setup veth for %s: %w", eniID, err)
	}
	if err := plumber.MoveLinkToNetns(peer, guestctr.NetnsName(instance.ID), fmt.Sprintf("eth%d", slot), mac, m.deps.GuestMTU); err != nil {
		m.cleanupENITap(instance.ID, eniID, spec.Name)
		return fmt.Errorf("move %s into the guest: %w", eniID, err)
	}
	return nil
}

// containerLiveENILinks returns slot -> host link for each slot-map ENI whose
// host link exists. The link goes away when the guest's end is deleted.
func containerLiveENILinks(instance *VM) map[int]string {
	instance.ENIRequests.Mu.Lock()
	defer instance.ENIRequests.Mu.Unlock()
	out := make(map[int]string)
	for eniID, slot := range instance.ENIRequests.AttachedByENIID {
		if name := TapDeviceName(eniID); hostLinkExists(name) {
			out[slot] = name
		}
	}
	return out
}

// removeContainerENILinkBySlot removes the link of the ENI in slot. The caller
// releases the slot.
func (m *Manager) removeContainerENILinkBySlot(instance *VM, slot int) {
	instance.ENIRequests.Mu.Lock()
	defer instance.ENIRequests.Mu.Unlock()
	for eniID, s := range instance.ENIRequests.AttachedByENIID {
		if s == slot {
			m.cleanupENITap(instance.ID, eniID, TapDeviceName(eniID))
		}
	}
}

// cleanupContainerENILinks removes the host ends of the hot-plugged ENIs of a
// stopped guest. The slots stay held: the attachments outlive the stop.
func (m *Manager) cleanupContainerENILinks(instance *VM) {
	instance.ENIRequests.Mu.Lock()
	defer instance.ENIRequests.Mu.Unlock()
	for eniID := range instance.ENIRequests.AttachedByENIID {
		m.cleanupENITap(instance.ID, eniID, TapDeviceName(eniID))
	}
}
