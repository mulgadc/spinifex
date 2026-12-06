package vm

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// heldCharge is one guest's vCPU and memory charge: its instance type and the
// reservation it came from, or "" for the general pool.
type heldCharge struct {
	instanceType  string
	reservationID string
}

// chargesAwaitingExit holds, by instance ID, the charges of terminated guests
// whose QEMU was not shown gone. In memory only; restore rebuilds it.
type chargesAwaitingExit struct {
	mu      sync.Mutex
	charges map[string]heldCharge
}

func (c *chargesAwaitingExit) add(id string, charge heldCharge) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.charges == nil {
		c.charges = make(map[string]heldCharge)
	}
	c.charges[id] = charge
}

// takeSettled removes and returns each listed charge whose QEMU stopped.
func (c *chargesAwaitingExit) takeSettled(stillRuns func(string) bool) map[string]heldCharge {
	c.mu.Lock()
	defer c.mu.Unlock()
	settled := make(map[string]heldCharge)
	for id, charge := range c.charges {
		if !stillRuns(id) {
			settled[id] = charge
			delete(c.charges, id)
		}
	}
	return settled
}

func (c *chargesAwaitingExit) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.charges)
}

// returnCharge gives charge back to the pool it came from.
func (m *Manager) returnCharge(charge heldCharge) {
	if m.deps.Resources == nil || charge.instanceType == "" {
		return
	}
	if charge.reservationID != "" {
		m.deps.Resources.ReleaseToReservation(charge.reservationID, charge.instanceType)
		return
	}
	m.deps.Resources.Deallocate(charge.instanceType)
}

// returnChargeAfterExit returns a terminated guest's charge once its QEMU is
// shown gone. Otherwise the charge waits on the list for the orphan-QEMU sweep.
func (m *Manager) returnChargeAfterExit(instance *VM) {
	if !qemuStillRuns(instance.ID, nil) {
		m.deallocateResources(instance)
		return
	}
	var charge heldCharge
	m.Inspect(instance, func(v *VM) {
		if v.InstanceType == "" || !v.chargeReturned.CompareAndSwap(false, true) {
			return
		}
		charge = heldCharge{instanceType: v.InstanceType, reservationID: v.CapacityReservationId}
	})
	if charge.instanceType == "" {
		return
	}
	slog.Warn("Terminated instance's QEMU is not shown gone; its capacity stays charged until it exits",
		"instanceId", instance.ID, "type", charge.instanceType)
	m.exitCharges.add(instance.ID, charge)
}

// settleChargesAwaitingExit returns each listed charge whose QEMU has stopped,
// and reports how many it returned.
func (m *Manager) settleChargesAwaitingExit() int {
	if m.exitCharges.len() == 0 {
		return 0
	}
	names, err := liveQEMUNames(qemuProcRoot)
	stillRuns := func(id string) bool { return err != nil || qemuStillRuns(id, names) }
	settled := m.exitCharges.takeSettled(stillRuns)
	for id, charge := range settled {
		slog.Info("Terminated instance's QEMU has exited; returning its capacity", "instanceId", id)
		m.returnCharge(charge)
	}
	return len(settled)
}

// chargeSurvivingTerminated counts, after a daemon restart, each terminated
// guest last run here whose QEMU still runs, and lists its charge for the sweep.
func (m *Manager) chargeSurvivingTerminated() {
	if m.deps.StateStore == nil || m.deps.Resources == nil {
		return
	}
	terminated, err := m.deps.StateStore.ListTerminatedInstances()
	if err != nil {
		slog.Warn("Could not list terminated instances to count a surviving QEMU", "err", err)
		return
	}
	names, err := liveQEMUNames(qemuProcRoot)
	if err != nil {
		slog.Warn("Could not scan for QEMU processes; counting by PID file only", "err", err)
		names = map[string]bool{}
	}
	for _, v := range terminated {
		if v.LastNode != m.deps.NodeID || v.InstanceType == "" || !qemuStillRuns(v.ID, names) {
			continue
		}
		if err := m.deps.Resources.AllocateAdopted(v.InstanceType); err != nil {
			slog.Warn("Could not count a terminated instance's surviving QEMU", "instanceId", v.ID, "err", err)
			continue
		}
		slog.Warn("Terminated instance's QEMU survived the restart; its capacity stays charged until it exits",
			"instanceId", v.ID, "type", v.InstanceType)
		m.exitCharges.add(v.ID, heldCharge{instanceType: v.InstanceType})
	}
}

// qemuStillRuns reports whether a QEMU for instanceID may still run here: its
// PID file is not proof of exit, or a live QEMU names it in its -name argument.
// names is a liveQEMUNames result, or nil to scan now.
func qemuStillRuns(instanceID string, names map[string]bool) bool {
	if !qemuProvenGone(instanceID) {
		return true
	}
	if names == nil {
		var err error
		if names, err = liveQEMUNames(qemuProcRoot); err != nil {
			return true
		}
	}
	return names[instanceID]
}

// liveQEMUNames returns the instance ID each live QEMU under procRoot names in
// its "-name guest=<id>,..." argument, which every launch passes.
func liveQEMUNames(procRoot string) (map[string]bool, error) {
	pids, err := scanLiveQEMUPIDs(procRoot)
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(pids))
	for _, pid := range pids {
		cmdline, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"))
		if err != nil {
			continue
		}
		args := bytes.Split(bytes.TrimRight(cmdline, "\x00"), []byte{0})
		for i := 0; i+1 < len(args); i++ {
			if string(args[i]) != "-name" {
				continue
			}
			guest, ok := strings.CutPrefix(string(args[i+1]), "guest=")
			if ok {
				id, _, _ := strings.Cut(guest, ",")
				names[id] = true
			}
		}
	}
	return names, nil
}
