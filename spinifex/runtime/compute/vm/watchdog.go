package vm

import (
	"context"
	"github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	"log/slog"
	"time"
)

const (
	// PendingWatchdogInterval is the polling cadence for the stuck-in-pending
	// watchdog. Exported so tests can match production's window without
	// repeating the literal.
	PendingWatchdogInterval = 60 * time.Second
	// PendingWatchdogTimeout is how long a plain first launch may stay in
	// Pending/Provisioning before the watchdog marks it failed. A launch with a
	// longer QMP greeting allowance gets the extra time on top.
	PendingWatchdogTimeout = 5 * time.Minute
)

// StartPendingWatchdog spawns a goroutine that marks instances stuck in
// Pending/Provisioning beyond PendingWatchdogTimeout as failed. Exits when
// ctx is cancelled. Call once per Manager to avoid duplicating the goroutine.
func (m *Manager) StartPendingWatchdog(ctx context.Context) {
	ticker := time.NewTicker(PendingWatchdogInterval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.scanAndMarkStuckPending(time.Now())
			}
		}
	}()
}

// scanAndMarkStuckPending runs one pass of the watchdog body with a
// caller-supplied "now". Extracted so tests can drive the body
// deterministically without waiting for the production tick interval.
//
// Only a first launch is marked failed. A relaunch of an instance that has run
// is bounded by its own owner, which ends it stopped with its data kept.
func (m *Manager) scanAndMarkStuckPending(now time.Time) {
	stuck := m.Filter(func(v *VM) bool {
		return v.FirstLaunch &&
			(v.Status == StatePending || v.Status == StateProvisioning) &&
			v.Instance != nil && v.Instance.LaunchTime != nil &&
			now.Sub(*v.Instance.LaunchTime) > pendingWatchdogBound(v)
	})

	for _, instance := range stuck {
		slog.Warn("Instance stuck in pending, marking failed",
			"instanceId", instance.ID, "status", instance.Status,
			"elapsed_ms", otelsetup.Millis(now.Sub(*instance.Instance.LaunchTime)))
		m.MarkFailed(context.Background(), instance, "launch_timeout")
	}
}

// pendingWatchdogBound is how long v may stay pending: the plain bound, plus
// the QMP greeting time its launch is allowed beyond the default. Called under
// the manager lock; a held request lock means a mount is busy, so assume the cap.
func pendingWatchdogBound(v *VM) time.Duration {
	greeting := qmpGreetingCap
	if v.EBSRequests.Mu.TryLock() {
		greeting = qmpGreetingTimeout(v)
		v.EBSRequests.Mu.Unlock()
	}
	return PendingWatchdogTimeout + greeting - qmp.DefaultGreetingTimeout
}
