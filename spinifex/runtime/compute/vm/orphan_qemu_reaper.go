package vm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
)

// orphanQEMUKillTimeout bounds how long the reaper waits for a SIGKILL'd
// orphan QEMU to disappear before giving up and retrying on the next sweep.
const orphanQEMUKillTimeout = 10 * time.Second

// vanishedQEMUGrace is how long a shutting-down instance's QEMU may be gone
// before the reaper calls the terminate wedged. A healthy terminate is still
// deleting volumes, IPs and its placement for tens of seconds after QEMU exits.
const vanishedQEMUGrace = 2 * time.Minute

// OrphanQEMUReaper reconciles instances whose QEMU liveness disagrees with their
// recorded state, in two directions:
//
//   - A terminated instance whose QEMU is still alive: TerminateInstances marked
//     the record terminated and drove node-local teardown, but if that teardown
//     ran on a node other than the one hosting the QEMU (e.g. the per-instance
//     subscription was lost and the request fell back to the ec2.terminate
//     broadcast), the process survives and keeps holding its OVN logical port /
//     IP, blocking rebuilds. The reaper force-kills it.
//   - A shutting-down instance whose QEMU has vanished: a terminate that
//     transitioned the instance to shutting-down but wedged downstream (a dead
//     nbdkit stalling the unmount seal, say) never reached finalizeTerminated,
//     stranding the instance and its volumes indefinitely. The reaper finalizes
//     the termination and hands outstanding teardown to TerminatedTeardownReaper.
//
// This reaper is node-local and conservative: liveness is read from the
// instance's local PID file, so only the node actually hosting (or having
// hosted) the process acts; every other node's lookup misses and is a no-op. A
// terminate keeps tearing down after its QEMU exits, so the shutting-down
// reconcile waits out vanishedQEMUGrace before it takes one over. Running,
// pending, and stopped instances are never touched.
type OrphanQEMUReaper struct {
	m *Manager
}

var _ Reaper = (*OrphanQEMUReaper)(nil)

// NewOrphanQEMUReaper builds the reaper bound to this Manager's state store.
func (m *Manager) NewOrphanQEMUReaper() *OrphanQEMUReaper {
	return &OrphanQEMUReaper{m: m}
}

func (r *OrphanQEMUReaper) Class() string      { return "orphan-qemu" }
func (r *OrphanQEMUReaper) Scope() ReaperScope { return ScopeNodeLocal }

// Sweep reaps any live QEMU whose instance is already terminated. A terminated
// instance must have no running process; one that does is an orphan holding
// OVN ports. The PID file is read by instance ID, so only the node hosting the
// process finds it alive — every other node's lookup misses and is a no-op.
func (r *OrphanQEMUReaper) Sweep(context.Context) (int, error) {
	// Read from this node's own process table, so no expired record can strand a charge.
	r.m.settleChargesAwaitingExit()
	if r.m.deps.StateStore == nil {
		return 0, nil
	}
	terminated, err := r.m.deps.StateStore.ListTerminatedInstances()
	if err != nil {
		return 0, fmt.Errorf("list terminated instances: %w", err)
	}

	reaped := 0
	for _, v := range terminated {
		pid, err := hostprocess.ReadPidFile(v.ID)
		if err != nil {
			continue // no PID file on this node: process is not here
		}
		if hostprocess.ProcessExited(pid) {
			_ = hostprocess.RemovePidFile(v.ID) // stale PID file for a dead, terminated instance
			continue
		}
		if !hostprocess.ProcessAlive(pid) {
			continue // not provably gone and not signalable: unknown state, file kept
		}

		slog.Warn("vm/gc: reaping orphan QEMU for terminated instance (held OVN ports)",
			"instanceId", v.ID, "pid", pid)
		if err := hostprocess.ForceKillProcess(pid, orphanQEMUKillTimeout); err != nil {
			slog.Error("vm/gc: failed to reap orphan QEMU, will retry next sweep",
				"instanceId", v.ID, "pid", pid, "err", err)
			continue
		}
		_ = hostprocess.RemovePidFile(v.ID)
		reaped++
	}

	// Second direction: finalize shutting-down instances whose QEMU vanished.
	// These live in this node's local running map (a wedged terminate never
	// migrated them to the terminated bucket), so scan the local snapshot. A
	// still-alive QEMU means the terminate is progressing normally — leave it.
	for _, v := range r.m.Snapshot() {
		if r.m.Status(v) != StateShuttingDown {
			continue
		}
		if !qemuProvenGone(v.ID) {
			continue
		}
		// Finalizing early reports terminated while the terminate is still
		// tearing down, so DeletePlacementGroup and friends see it in use.
		if !v.ShuttingDownAt.IsZero() && time.Since(v.ShuttingDownAt) < vanishedQEMUGrace {
			continue
		}
		_ = hostprocess.RemovePidFile(v.ID) // clear any stale file for the dead process

		slog.Warn("vm/gc: reconciling wedged shutting-down instance, QEMU vanished",
			"instanceId", v.ID)
		if err := r.m.reconcileVanishedQEMU(v); err != nil {
			slog.Error("vm/gc: failed to finalize wedged shutting-down instance, will retry next sweep",
				"instanceId", v.ID, "err", err)
			continue
		}
		reaped++
	}
	return reaped, nil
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

// qemuProvenGone reports whether the instance's QEMU is provably gone: its PID
// file is absent or names a dead process. An unreadable or corrupt PID file is
// unknown state, not proof, so callers gating data deletion must not proceed.
func qemuProvenGone(instanceID string) bool {
	pid, err := hostprocess.ReadPidFile(instanceID)
	return pidReadProvesExit(pid, err)
}

// pidReadProvesExit judges a PID file read: absent or naming a dead process is
// proof of exit; an unreadable file or a non-positive PID is unknown state.
func pidReadProvesExit(pid int, err error) bool {
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return hostprocess.ProcessExited(pid)
}

// qemuConfirmedDead reports whether the instance's QEMU is provably gone: its
// PID file is present but the process is not alive. Unlike qemuProvenGone, a
// missing PID file reads as NOT confirmed-dead (ambiguous), so a caller on a
// still-running instance (DetachVolume) falls through to its normal QMP path
// rather than short-circuiting on an absent file.
func qemuConfirmedDead(instanceID string) bool {
	pid, err := hostprocess.ReadPidFile(instanceID)
	if err != nil {
		return false
	}
	return hostprocess.ProcessExited(pid)
}
