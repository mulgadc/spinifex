package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
)

// isolationFenceAfter is how long this node may go without an acknowledged
// heartbeat before it stops its guests that have no volume. Survivors cannot
// claim such a guest before recoveryVolumelessPasses stale passes.
const isolationFenceAfter = 30 * time.Second

// isolationCheckInterval is how often the isolation fence looks at the clock.
const isolationCheckInterval = 5 * time.Second

// isolationKillBound is the longest the fence waits for a killed guest to exit.
const isolationKillBound = 10 * time.Second

// isolationSkewMargin is the least gap kept between this node's latest stop
// and a survivor's earliest claim, for clock skew and a slow daemon.
const isolationSkewMargin = 30 * time.Second

// isolationRelaunchAfter is how long heartbeats must be acknowledged without a
// break before a guest the fence stopped restarts in place.
const isolationRelaunchAfter = 30 * time.Second

// heartbeatBreak is the gap between two acknowledged heartbeats that counts as
// a break in confirmation.
const heartbeatBreak = 2 * heartbeatInterval

// assignmentReconcileInterval is how often each local instance is compared with
// its canonical record.
const assignmentReconcileInterval = 15 * time.Second

// rejoinState is what the isolation fence and the rejoin reconcile share: when
// this node last showed it is part of the cluster, and a wake-up for the
// reconcile when that changes.
type rejoinState struct {
	confirmedAt    atomic.Int64 // send time of the last acknowledged heartbeat, unix ns
	confirmedSince atomic.Int64 // start of the current unbroken run of them, unix ns

	wakeOnce sync.Once
	wakeCh   chan struct{}
}

func (r *rejoinState) wake() chan struct{} {
	r.wakeOnce.Do(func() { r.wakeCh = make(chan struct{}, 1) })
	return r.wakeCh
}

// signal asks the reconcile for a pass now, without waiting for it.
func (r *rejoinState) signal() {
	select {
	case r.wake() <- struct{}{}:
	default:
	}
}

// confirmed records an acknowledged heartbeat sent at sent. The first one after
// a break starts a new run and wakes the reconcile.
func (r *rejoinState) confirmed(sent time.Time) {
	prev := r.confirmedAt.Load()
	if prev == 0 || sent.Sub(time.Unix(0, prev)) > heartbeatBreak {
		r.confirmedSince.Store(sent.UnixNano())
		if prev != 0 {
			r.signal()
		}
	}
	r.confirmedAt.Store(sent.UnixNano())
}

// unconfirmedFor is how long it has been since the last acknowledged heartbeat
// was sent, or zero before the first one.
func (r *rejoinState) unconfirmedFor(now time.Time) time.Duration {
	at := r.confirmedAt.Load()
	if at == 0 {
		return 0
	}
	return now.Sub(time.Unix(0, at))
}

// confirmedRun is how long heartbeats have been acknowledged without a break.
func (r *rejoinState) confirmedRun(now time.Time) time.Duration {
	since := r.confirmedSince.Load()
	if since == 0 || r.unconfirmedFor(now) > heartbeatBreak {
		return 0
	}
	return now.Sub(time.Unix(0, since))
}

// startIsolationFence runs the isolation check. It is inert below the cluster
// size at which recovery runs, because then no survivor relaunches anything.
func (d *Daemon) startIsolationFence() {
	if d.jsManager == nil || d.clusterConfig == nil || len(d.clusterConfig.Nodes) < recoveryMinimumNodes {
		return
	}
	d.shutdownWg.Go(func() {
		ticker := time.NewTicker(isolationCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-d.ctx.Done():
				return
			case now := <-ticker.C:
				d.checkIsolation(d.ctx, now)
			}
		}
	})
	slog.Info("Isolation fence started", "node", d.node,
		"fence_after_ms", otelsetup.Millis(isolationFenceAfter))
}

// checkIsolation stops every guest a survivor could relaunch and that no
// volume lease fences, once this node has gone isolationFenceAfter without an
// acknowledged heartbeat.
func (d *Daemon) checkIsolation(ctx context.Context, now time.Time) int {
	gap := d.rejoin.unconfirmedFor(now)
	if gap < isolationFenceAfter {
		return 0
	}
	reason := fmt.Sprintf("this node could not confirm its heartbeat for %s, so a survivor may run the instance", gap.Round(time.Second))
	var (
		fenced atomic.Int64
		wg     sync.WaitGroup
	)
	// Each kill waits up to isolationKillBound, so they run at once rather
	// than one after another.
	for _, instance := range d.vmMgr.Snapshot() {
		if !d.isolationFenceCandidate(instance) {
			continue
		}
		wg.Go(func() {
			if d.vmMgr.FenceIsolated(ctx, instance, reason) != "" {
				fenced.Add(1)
			}
		})
	}
	wg.Wait()
	return int(fenced.Load())
}

// isolationFenceCandidate is a running guest with no volume that recovery
// would take over from this node.
func (d *Daemon) isolationFenceCandidate(instance *vm.VM) bool {
	fenceable := false
	d.vmMgr.Inspect(instance, func(v *vm.VM) { fenceable = isolationFenceable(v, d.node) })
	return fenceable
}

// startAssignmentReconcile runs the rejoin reconcile on a timer and whenever a
// refused record write or a returning heartbeat asks for a pass.
func (d *Daemon) startAssignmentReconcile() {
	if d.jsManager == nil {
		return
	}
	wake := d.rejoin.wake()
	d.shutdownWg.Go(func() {
		ticker := time.NewTicker(assignmentReconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-d.ctx.Done():
				return
			case <-ticker.C:
			case <-wake:
			}
			d.reconcileAssignments(time.Now())
		}
	})
	slog.Info("Assignment reconcile started", "node", d.node,
		"interval_ms", otelsetup.Millis(assignmentReconcileInterval))
}

// reconcileAssignments compares each settled local instance with its record.
// A copy whose record names another node is torn down; a guest the isolation
// fence stopped restarts here only when the record still names this node.
// It is the only path that does either, so no two teardowns of one VM overlap.
func (d *Daemon) reconcileAssignments(now time.Time) (forgotten, relaunched int) {
	for _, instance := range d.vmMgr.Snapshot() {
		var (
			status   vm.InstanceState
			isolated bool
		)
		d.vmMgr.Inspect(instance, func(v *vm.VM) {
			status = v.Status
			isolated = vm.IsolationFenced(v.Instance)
		})
		if status != vm.StateRunning && status != vm.StateError {
			continue
		}

		assignment, err := d.jsManager.AssignmentOf(instance.ID)
		if err != nil {
			slog.Debug("Assignment reconcile could not read a record; keeping the local copy",
				"instanceId", instance.ID, "err", err)
			continue
		}
		if assignment.HeldElsewhere(d.node) {
			if d.forgetIfStillElsewhere(instance) {
				forgotten++
			}
			continue
		}
		if isolated && status == vm.StateError && d.relaunchIfStillHere(instance, assignment, now) {
			relaunched++
		}
	}
	if forgotten > 0 {
		if err := d.WriteState(); err != nil {
			slog.Error("Could not persist local state after dropping superseded instances", "err", err)
		}
	}
	return forgotten, relaunched
}

// forgetIfStillElsewhere reads the record a second time and checks the local
// entry is still this VM before it tears the copy down.
func (d *Daemon) forgetIfStillElsewhere(instance *vm.VM) bool {
	assignment, err := d.jsManager.AssignmentOf(instance.ID)
	if err != nil || !assignment.HeldElsewhere(d.node) {
		return false
	}
	if !d.vmMgr.ClaimSuperseded(instance) {
		return false
	}
	slog.Warn("Conflict: the record assigns this instance to another node, so the local copy is being stopped",
		"instanceId", instance.ID, "owner", assignment.Node, "node", d.node)
	// Out of the digest before the copy leaves the map, and the writer skips a
	// claimed copy, so no write in between can retire a record that a handback
	// made name this node again.
	d.jsManager.ForgetPublished(instance.ID)
	d.vmMgr.ForgetSuperseded(instance)
	return true
}

// relaunchIfStillHere restarts a guest the isolation fence stopped, after a
// compare-and-set that requires the record to name this node. A survivor's
// claim that read the record before that write then fails its own.
func (d *Daemon) relaunchIfStillHere(instance *vm.VM, assignment Assignment, now time.Time) bool {
	if !assignment.Present || assignment.Node != d.node || !assignment.DesiredRunning || assignment.Terminal {
		return false
	}
	if d.rejoin.confirmedRun(now) < isolationRelaunchAfter {
		return false
	}
	if err := d.jsManager.ReassertAssignment(instance.ID, d.node); err != nil {
		if !errors.Is(err, errRecordHeldElsewhere) {
			slog.Warn("Could not reassert an instance before restarting it here", "instanceId", instance.ID, "err", err)
		}
		return false
	}
	slog.Info("Restarting an instance the isolation fence stopped: the record still assigns it here",
		"instanceId", instance.ID, "node", d.node)
	return d.vmMgr.RelaunchIsolationFenced(instance)
}
