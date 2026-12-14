package vm

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
)

// fenceStateReasonCode is the StateReason a fenced instance carries. Distinct
// from Server.RecoveryFailed so an operator can tell "this node could not
// recover the guest" from "another node owns this guest's disks now".
const fenceStateReasonCode = "Server.VolumeFenced"

// isolationFenceStateReasonCode is the StateReason of a guest without a volume
// that its node stopped because the node could not confirm it still holds it.
const isolationFenceStateReasonCode = "Server.IsolationFenced"

// IsolationFenced reports whether a projection is of a guest the isolation
// fence stopped. Restore leaves such a guest for the rejoin reconcile.
func IsolationFenced(projection *ec2.Instance) bool {
	if projection == nil || projection.StateReason == nil {
		return false
	}
	return aws.StringValue(projection.StateReason.Code) == isolationFenceStateReasonCode
}

// VolumeFenced reports whether this is the record of an instance a fence
// stopped. It reads the projection because that is where the fence writes the
// reason, and both the node's own VM and the cluster record carry one.
//
// It keeps a fenced instance out of every automatic relaunch but one. A fence
// does not seal, so only the node that fenced it, still named by every dirty
// marker, may restart it (RelaunchVolumeFenced); otherwise the operator decides.
func VolumeFenced(projection *ec2.Instance) bool {
	if projection == nil || projection.StateReason == nil {
		return false
	}
	return aws.StringValue(projection.StateReason.Code) == fenceStateReasonCode
}

// FenceVolume stops the guest running against volumeID on this node, because
// the volume's lease has moved and this node is no longer its owner.
//
// It is deliberately the narrowest teardown in the package. The guest process
// is killed and its taps are removed, and nothing else: the volumes, ENIs and
// addresses all belong to whichever node holds the instance now, so releasing
// them here would tear down resources in live use elsewhere. For the same
// reason the volumes are not unmounted, which would seal this node's stale copy
// over the winner's.
//
// Returns the instance it stopped, or "" when no local guest was using the
// volume — the ordinary case, since a volume is usually fenced after its
// instance has already gone.
func (m *Manager) FenceVolume(ctx context.Context, volumeID, reason string) string {
	instance := m.instanceUsingVolume(volumeID)
	if instance == nil {
		return ""
	}
	return m.fenceLocal(ctx, instance, fenceStateReasonCode, reason, m.cleanupVPCTaps,
		"Instance fenced: another node owns its volume, so the guest is being stopped here",
		"volumeId", volumeID)
}

// FenceIsolated stops a guest without a volume because this node has not been
// able to confirm its place in the cluster for longer than survivors wait
// before they may relaunch it. Same narrow teardown as FenceVolume.
//
// The kill comes before any state write, because a write to a cluster this
// node cannot reach can wait, and the guest must stop before a survivor may
// start it. The reason is set first so the crash handler leaves the exit alone.
func (m *Manager) FenceIsolated(ctx context.Context, instance *VM, reason string) string {
	if instance == nil {
		return ""
	}
	marked := false
	m.Inspect(instance, func(v *VM) {
		if v.Status != StateRunning || v.Instance == nil || IsolationFenced(v.Instance) {
			return
		}
		v.Instance.StateReason = &ec2.StateReason{
			Code:    aws.String(isolationFenceStateReasonCode),
			Message: aws.String(reason),
		}
		marked = true
	})
	if !marked {
		return ""
	}
	if !m.killFencedQEMU(ctx, instance) {
		// Cleared so the next check tries the kill again.
		m.Inspect(instance, func(v *VM) { v.Instance.StateReason = nil })
		return ""
	}
	slog.ErrorContext(ctx, "Instance fenced: this node is cut off from the cluster, so the guest is being stopped here",
		"instanceId", instance.ID, "reason", reason)
	// Before the state write, which can wait on a cluster this node cannot reach.
	m.cleanupVPCTaps(instance)

	// The management tap and address stay: a restart here reuses them, and the
	// rejoin teardown releases them if the guest moved.
	m.goroutineWg.Go(func() {
		if err := m.transitionWithPrecheck(instance, StateError); err != nil {
			slog.ErrorContext(ctx, "FenceIsolated transition failed", "instanceId", instance.ID, "err", err)
		}
		m.dropUEFIWriter(instance.ID, "fence", true)
		m.Inspect(instance, func(v *VM) { v.LastNode = m.deps.NodeID })
		if err := m.writeRunningState(); err != nil {
			slog.ErrorContext(ctx, "FenceIsolated: failed to persist state after fencing",
				"instanceId", instance.ID, "err", err)
		}
	})
	return instance.ID
}

// fenceLocal kills a guest, runs cleanupTaps and leaves it in StateError with
// code as its reason. Its volumes, ENIs and addresses are left to the owner.
func (m *Manager) fenceLocal(ctx context.Context, instance *VM, code, reason string,
	cleanupTaps func(*VM), msg string, attrs ...any) string {
	skip := false
	var observed InstanceState
	m.Inspect(instance, func(v *VM) {
		observed = v.Status
		if v.Status == StateError || v.Status == StateShuttingDown || v.Status == StateTerminated {
			skip = true
			return
		}
		if v.Instance != nil {
			v.Instance.StateReason = &ec2.StateReason{
				Code:    aws.String(code),
				Message: aws.String(reason),
			}
		}
		v.fenceSettling.Store(true)
	})
	if skip {
		slog.InfoContext(ctx, "Fence: instance already in a terminal state",
			append([]any{"instanceId", instance.ID, "status", string(observed)}, attrs...)...)
		return instance.ID
	}

	if err := m.transitionWithPrecheck(instance, StateError); err != nil {
		slog.ErrorContext(ctx, "FenceVolume transition failed", "instanceId", instance.ID, "err", err)
		if m.Status(instance) != StateError {
			m.Inspect(instance, func(v *VM) { v.fenceSettling.Store(false) })
			return instance.ID
		}
	}
	slog.ErrorContext(ctx, msg, append([]any{"instanceId", instance.ID, "reason", reason}, attrs...)...)

	m.goroutineWg.Go(func() {
		_, exited := m.stopFencedQEMU(ctx, instance)
		m.dropUEFIWriter(instance.ID, "fence", true)
		cleanupTaps(instance)
		// A process not shown gone keeps its charge, which a start or terminate settles.
		if exited {
			m.deallocateResources(instance)
		}
		m.Inspect(instance, func(v *VM) {
			v.LastNode = m.deps.NodeID
			if exited {
				v.CapacityReservationId = ""
			}
			v.fenceSettling.Store(false)
			// Only a guest whose exit is proven, with its taps removed, may restart in place.
			v.fenceSettled.Store(exited)
		})
		if err := m.writeRunningState(); err != nil {
			slog.ErrorContext(ctx, "FenceVolume: failed to persist state after fencing",
				"instanceId", instance.ID, "err", err)
		}
	})
	return instance.ID
}

// fencedQEMUKillTimeout bounds the wait for a SIGKILLed fenced guest to exit.
const fencedQEMUKillTimeout = 10 * time.Second

// killFencedQEMU ends a fenced guest without a powerdown, and reports whether
// the guest is gone. Its disk is gone, so a
// graceful shutdown has nothing to flush to, and while it waits the guest's taps
// and process outlive its ownership as a survivor starts it again.
func (m *Manager) killFencedQEMU(ctx context.Context, instance *VM) bool {
	stopped, _ := m.stopFencedQEMU(ctx, instance)
	return stopped
}

// stopFencedQEMU is killFencedQEMU that also reports whether the PID file
// proves the exit. An answered quit without a PID file stops the guest but
// proves nothing, since the process can still be running.
func (m *Manager) stopFencedQEMU(ctx context.Context, instance *VM) (stopped, exited bool) {
	if isContainer(instance) {
		gone := killContainer(ctx, instance)
		return gone, gone
	}
	pid, err := hostprocess.ReadGuestPid(instance.ID)
	if err != nil || pid <= 0 {
		// No PID to kill, so ask QEMU itself; quit skips the guest's shutdown.
		// Without a PID, only an answered quit shows the guest is going.
		if instance.QMPClient == nil || instance.QMPClient.Conn == nil {
			slog.WarnContext(ctx, "Fence: no PID file and no QMP connection, so the guest cannot be shown stopped",
				"instanceId", instance.ID)
			return false, false
		}
		if _, qerr := sendQMPCommandWithTimeout(ctx, instance.QMPClient,
			qmp.QMPCommand{Execute: "quit"}, instance.ID, qmpCommandTimeout); qerr != nil {
			slog.WarnContext(ctx, "FenceVolume: QMP quit failed (VM may already be stopped)",
				"instanceId", instance.ID, "err", qerr)
			return false, false
		}
		return true, false
	}
	if hostprocess.ProcessExited(pid) {
		_ = hostprocess.RemoveGuestPid(instance.ID)
		return true, true
	}
	if err := hostprocess.ForceKillProcess(pid, fencedQEMUKillTimeout); err != nil {
		slog.ErrorContext(ctx, "FenceVolume: failed to kill the fenced guest",
			"instanceId", instance.ID, "pid", pid, "err", err)
		return false, false
	}
	_ = hostprocess.RemoveGuestPid(instance.ID)
	return true, true
}

// instanceUsingVolume returns the local instance holding volumeID, or nil. The
// map is this node's own running set, so a hit means the guest is here.
func (m *Manager) instanceUsingVolume(volumeID string) *VM {
	var found *VM
	m.View(func(vms map[string]*VM) {
		for _, v := range vms {
			for _, req := range v.EBSRequests.Requests {
				if req.Name == volumeID {
					found = v
					return
				}
			}
		}
	})
	return found
}

// RelaunchIsolationFenced restarts in place a guest the isolation fence stopped.
// The caller has shown that the canonical record still assigns it here. Reports
// whether a restart was started.
//
// The guest keeps the admission the fence left it, and keeps its reason until
// the launch succeeds, so a failed launch returns it to StateError and the next
// reconcile pass tries again.
func (m *Manager) RelaunchIsolationFenced(instance *VM) bool {
	eligible := false
	m.Inspect(instance, func(v *VM) {
		eligible = v.Status == StateError && IsolationFenced(v.Instance) && !v.superseded.Load()
	})
	if !eligible {
		return false
	}
	var reason *ec2.StateReason
	m.Inspect(instance, func(v *VM) { reason = v.Instance.StateReason })
	if err := m.transitionWithPrecheck(instance, StatePending); err != nil {
		slog.Error("Could not move an isolation-fenced instance to pending", "instanceId", instance.ID, "err", err)
		// The local status can change before the journal write fails; the next pass needs error.
		m.Inspect(instance, func(v *VM) {
			if v.Status == StatePending {
				v.Status = StateError
			}
		})
		return false
	}
	m.goroutineWg.Go(func() {
		if err := m.Run(context.Background(), instance); err != nil {
			slog.Error("Restart of an isolation-fenced instance failed; the next reconcile tries again",
				"instanceId", instance.ID, "err", err)
			// The launch clears the reason before it can fail; the next pass needs it.
			m.Inspect(instance, func(v *VM) { v.Instance.StateReason = reason })
			if terr := m.transitionWithPrecheck(instance, StateError); terr != nil {
				slog.Error("Could not return a failed restart to error", "instanceId", instance.ID, "err", terr)
			}
			return
		}
		m.Inspect(instance, func(v *VM) {
			if IsolationFenced(v.Instance) {
				v.Instance.StateReason = nil
			}
		})
	})
	return true
}

// CanRelaunchVolumeFenced reports whether instance is a guest this process
// stopped with a volume fence and may restart in place: in error, wanted
// running here, its teardown finished, and no restart or teardown under way.
func (m *Manager) CanRelaunchVolumeFenced(instance *VM) bool {
	eligible := false
	m.Inspect(instance, func(v *VM) { eligible = volumeFenceRelaunchable(v) })
	return eligible
}

// volumeFenceRelaunchable is CanRelaunchVolumeFenced under the manager lock.
func volumeFenceRelaunchable(v *VM) bool {
	return v.Status == StateError && VolumeFenced(v.Instance) && v.fenceSettled.Load() &&
		v.DesiredState == DesiredRunning && !v.superseded.Load() && !v.fenceRelaunching.Load() &&
		!v.fenceStarting.Load()
}

// RelaunchVolumeFenced restarts in place a guest a volume fence stopped, once
// the caller has shown the record and every dirty marker still name this node.
// The mount takes each lease again by compare-and-set; a failure stays fenced.
func (m *Manager) RelaunchVolumeFenced(instance *VM) bool {
	// The claim is made under the lock a fenced detach decides under, and only
	// the claim: a detach after it sees the mark and refuses.
	var reason *ec2.StateReason
	eligible := false
	instance.attachMu.Lock()
	m.Inspect(instance, func(v *VM) {
		eligible = volumeFenceRelaunchable(v)
		if eligible {
			reason = v.Instance.StateReason
			v.stopAfterRelaunch.Store(false)
			v.fenceRelaunching.Store(true)
		}
	})
	instance.attachMu.Unlock()
	if !eligible {
		return false
	}
	charged, ok := m.takeFencedRestartCharge(instance)
	if !ok {
		m.Inspect(instance, func(v *VM) { v.fenceRelaunching.Store(false) })
		return false
	}
	if err := m.transitionWithPrecheck(instance, StatePending); err != nil {
		slog.Error("Could not move a volume-fenced instance to pending", "instanceId", instance.ID, "err", err)
		// A refused transition means another path, such as StartInstances, owns the state.
		raced := errors.Is(err, ErrInvalidTransition)
		m.Inspect(instance, func(v *VM) {
			if !raced && v.Status == StatePending {
				v.Status = StateError
			}
			v.fenceRelaunching.Store(false)
		})
		if charged && !raced {
			m.deallocateResources(instance)
		}
		return false
	}
	m.goroutineWg.Go(func() {
		m.finishVolumeFencedRelaunch(instance, reason, m.Run(context.Background(), instance))
	})
	return true
}

// takeFencedRestartCharge takes the vCPU and memory charge a fence returned, so
// the restarted guest is counted. ok is false, with nothing held, when the node
// cannot admit it; charged reports whether a charge was taken here.
func (m *Manager) takeFencedRestartCharge(instance *VM) (charged, ok bool) {
	need := false
	m.Inspect(instance, func(v *VM) { need = v.chargeReturned.Load() })
	if !need || m.deps.Resources == nil || instance.InstanceType == "" {
		return false, true
	}
	if !m.chargeForRestart(instance) {
		return false, false
	}
	return true, true
}

// finishVolumeFencedRelaunch settles a restart RelaunchVolumeFenced started.
// A failed launch goes back to StateError with the fence reason, so the next
// pass may try again; a stop that arrived during a launch that ran is done now.
func (m *Manager) finishVolumeFencedRelaunch(instance *VM, reason *ec2.StateReason, runErr error) {
	if runErr != nil {
		owned := false
		m.Inspect(instance, func(v *VM) {
			owned = v.Status == StatePending || v.Status == StateProvisioning || v.Status == StateRunning
		})
		if !owned {
			// A terminate or stop accepted during the launch owns the guest and its teardown.
			slog.Info("A failed fenced restart leaves the instance to the request that took it",
				"instanceId", instance.ID, "status", m.Status(instance), "err", runErr)
			m.Inspect(instance, func(v *VM) {
				v.fenceRelaunching.Store(false)
				v.stopAfterRelaunch.Store(false)
			})
			return
		}
		slog.Error("Restart of a volume-fenced instance failed; the next reconcile tries again",
			"instanceId", instance.ID, "err", runErr)
		m.Inspect(instance, func(v *VM) { v.Instance.StateReason = reason })
		gone := m.releaseFailedRestart(instance)
		if gone {
			m.deallocateResources(instance)
		}
		if err := m.transitionWithPrecheck(instance, StateError); err != nil {
			slog.Error("Could not return a failed restart to error", "instanceId", instance.ID, "err", err)
		}
		m.Inspect(instance, func(v *VM) {
			v.fenceSettled.Store(gone)
			v.fenceRelaunching.Store(false)
			v.stopAfterRelaunch.Store(false)
		})
		return
	}

	stop := false
	m.Inspect(instance, func(v *VM) {
		if VolumeFenced(v.Instance) && v.Status == StateRunning {
			v.Instance.StateReason = nil
		}
		v.fenceRelaunching.Store(false)
		v.fenceSettled.Store(false)
		stop = v.stopAfterRelaunch.Swap(false) && v.Status == StateRunning
	})
	if err := m.writeRunningState(); err != nil {
		slog.Error("Could not persist a restarted instance", "instanceId", instance.ID, "err", err)
	}
	if !stop {
		return
	}
	slog.Info("Stopping a restarted instance: a stop arrived during its restart", "instanceId", instance.ID)
	if err := m.Stop(instance.ID); err != nil {
		slog.Error("Could not stop an instance a stop arrived for during its restart",
			"instanceId", instance.ID, "err", err)
	}
}

// releaseFailedRestart undoes what a failed fenced restart left behind: a QEMU
// it started, its taps, and its exports, given up without a seal. It reports
// whether the guest is shown gone; if not, the exports stay and no retry runs.
func (m *Manager) releaseFailedRestart(instance *VM) bool {
	if pid, err := hostprocess.ReadGuestPid(instance.ID); err == nil && pid > 0 {
		if !hostprocess.ProcessExited(pid) {
			if kerr := hostprocess.ForceKillProcess(pid, fencedQEMUKillTimeout); kerr != nil {
				slog.Error("A failed fenced restart left a QEMU that would not exit; the operator decides",
					"instanceId", instance.ID, "pid", pid, "err", kerr)
				return false
			}
		}
		_ = hostprocess.RemoveGuestPid(instance.ID)
	} else if names, nerr := liveQEMUNames(qemuProcRoot); nerr != nil || names[instance.ID] {
		// No PID file to prove the exit, so a QEMU that names the guest keeps its exports.
		slog.Error("A failed fenced restart may have left a QEMU this node cannot show gone; the operator decides",
			"instanceId", instance.ID, "err", nerr)
		return false
	}
	m.cleanupVPCTaps(instance)
	if m.deps.VolumeMounter != nil {
		if err := m.deps.VolumeMounter.Abandon(context.Background(), instance, "fenced restart failed"); err != nil {
			slog.Warn("Could not give up the exports of a failed fenced restart; the next mount reuses them",
				"instanceId", instance.ID, "err", err)
		}
	}
	return true
}
