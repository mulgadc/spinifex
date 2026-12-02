package vm

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/gpu"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

// pendingInstance returns a first launch in the supplied state with LaunchTime
// set to launched. now is the synthetic clock used by scanAndMarkStuckPending
// in tests.
func pendingInstance(id string, state InstanceState, launched time.Time) *VM {
	return &VM{
		ID:          id,
		Status:      state,
		FirstLaunch: true,
		Instance: &ec2.Instance{
			LaunchTime: &launched,
		},
	}
}

func TestScanAndMarkStuckPending_EmptyMap(t *testing.T) {
	m, _, rt, _ := crashTestManager(t)
	m.scanAndMarkStuckPending(time.Now())
	assert.Empty(t, rt.snapshot(), "empty map must not invoke any transitions")
}

func TestScanAndMarkStuckPending_FreshPending_NotMarked(t *testing.T) {
	m, _, rt, _ := crashTestManager(t)

	now := time.Now()
	v := pendingInstance("i-fresh", StatePending, now)
	m.Insert(v)

	m.scanAndMarkStuckPending(now)

	assert.Empty(t, rt.snapshot(),
		"fresh pending instance (elapsed=0) must not be marked failed")
	assert.Equal(t, StatePending, m.Status(v))
}

func TestScanAndMarkStuckPending_BoundaryNotStuck(t *testing.T) {
	m, _, rt, _ := crashTestManager(t)

	now := time.Now()
	// Exactly at the timeout boundary — strict ">" comparison means equal
	// is not yet stuck.
	v := pendingInstance("i-boundary", StatePending, now.Add(-PendingWatchdogTimeout))
	m.Insert(v)

	m.scanAndMarkStuckPending(now)

	assert.Empty(t, rt.snapshot(),
		"instance exactly at the timeout boundary must not be marked stuck")
}

func TestScanAndMarkStuckPending_StuckPending_MarkedFailed(t *testing.T) {
	defer goleak.VerifyNone(t)
	m, _, rt, _ := crashTestManager(t)

	now := time.Now()
	v := pendingInstance("i-stuck", StatePending, now.Add(-PendingWatchdogTimeout-time.Minute))
	m.Insert(v)

	terminated := rt.waitFor(v.ID, StateTerminated)
	m.scanAndMarkStuckPending(now)

	assertStuckMarkedFailed(t, m, rt, v, terminated)
}

// A GPU guest may wait far longer than the plain bound for QEMU to pin its RAM,
// so the watchdog must wait out that allowance before it fails the launch.
func TestScanAndMarkStuckPending_GPULaunchWithinGreetingAllowance(t *testing.T) {
	defer goleak.VerifyNone(t)
	m, _, rt, _ := crashTestManager(t)

	now := time.Now()
	v := pendingInstance("i-gpu", StatePending, now)
	v.GPUAttachments = []gpu.GPUAttachment{{PCIAddress: "0000:5e:00.0"}}
	v.Config.Memory = 64 * 1024
	require.Greater(t, qmpGreetingTimeout(v), PendingWatchdogTimeout,
		"the guest must be one whose greeting allowance alone exceeds the plain bound")
	m.Insert(v)

	m.scanAndMarkStuckPending(now.Add(qmpGreetingTimeout(v) + time.Minute))
	assert.Empty(t, rt.snapshot(),
		"a GPU first launch still inside its QMP greeting allowance must not be marked failed")
	assert.Equal(t, StatePending, m.Status(v))

	terminated := rt.waitFor(v.ID, StateTerminated)
	m.scanAndMarkStuckPending(now.Add(qmpGreetingTimeout(v) + PendingWatchdogTimeout))
	assertStuckMarkedFailed(t, m, rt, v, terminated)
}

func TestScanAndMarkStuckPending_StuckProvisioning_MarkedFailed(t *testing.T) {
	defer goleak.VerifyNone(t)
	m, _, rt, _ := crashTestManager(t)

	now := time.Now()
	v := pendingInstance("i-prov-stuck", StateProvisioning, now.Add(-PendingWatchdogTimeout-time.Second))
	m.Insert(v)

	terminated := rt.waitFor(v.ID, StateTerminated)
	m.scanAndMarkStuckPending(now)

	assertStuckMarkedFailed(t, m, rt, v, terminated)
}

func TestScanAndMarkStuckPending_NoLaunchTime_NotMarked(t *testing.T) {
	m, _, rt, _ := crashTestManager(t)

	v := &VM{
		ID:     "i-no-launchtime",
		Status: StatePending,
		// Instance is nil → predicate must short-circuit safely.
	}
	m.Insert(v)

	m.scanAndMarkStuckPending(time.Now())

	assert.Empty(t, rt.snapshot(),
		"instance without LaunchTime must not be marked stuck")
}

func TestScanAndMarkStuckPending_OnlyPendingStatesScanned(t *testing.T) {
	m, _, rt, _ := crashTestManager(t)

	now := time.Now()
	long := now.Add(-PendingWatchdogTimeout - time.Hour)

	for _, state := range []InstanceState{StateRunning, StateStopped, StateStopping, StateTerminated} {
		v := pendingInstance("i-"+string(state), state, long)
		m.Insert(v)
	}

	m.scanAndMarkStuckPending(now)

	assert.Empty(t, rt.snapshot(),
		"non-pending states must not be marked stuck regardless of LaunchTime")
}

func TestStartPendingWatchdog_CtxCancelStopsGoroutine(t *testing.T) {
	// goleak fails the test if the watchdog goroutine outlives ctx.
	// Without this, a regression that ignored ctx.Done would still pass:
	// the harness reaps the leaked goroutine on test process exit.
	defer goleak.VerifyNone(t)

	m, _, _, _ := crashTestManager(t)

	ctx, cancel := context.WithCancel(t.Context())
	m.StartPendingWatchdog(ctx)
	cancel()
}

func assertStuckMarkedFailed(t *testing.T, m *Manager, rt *recordedTransitions, v *VM, terminated <-chan struct{}) {
	t.Helper()

	// MarkFailed transitions Pending/Provisioning → ShuttingDown
	// synchronously, then runs terminateCleanup + finalizeTerminated in a
	// goroutine. Block on the chan recordedTransitions closes once the
	// Terminated transition has landed and Status is published.
	select {
	case <-terminated:
	case <-time.After(10 * time.Second):
		t.Fatalf("stuck instance %s did not reach Terminated within 10s", v.ID)
	}

	assert.Equal(t, StateTerminated, m.Status(v))
	targets := rt.targets(v.ID)
	require.NotEmpty(t, targets)
	assert.Equal(t, StateShuttingDown, targets[0],
		"first transition must be ShuttingDown (set by MarkFailed)")
	assert.Contains(t, targets, StateTerminated,
		"terminal transition must land in Terminated")
}

// deepRecurse recurses past the 100 frames runtime.Stack keeps before it
// collapses the rest into a literal "...N frames elided..." line. Kept
// non-inlinable so the recursion reaches the goroutine's stack trace.
//
//go:noinline
func deepRecurse(n int, ready chan<- struct{}, block <-chan struct{}) int {
	if n <= 0 {
		close(ready)
		<-block
		return 0
	}
	return deepRecurse(n-1, ready, block) + n
}

// TestGoleakParsesElidedFrameStacks guards against goleak's stack parser
// panicking on the "...N frames elided..." line runtime.Stack emits for
// goroutines parked past 100 frames deep. v1.3.0 reads it as a function name.
func TestGoleakParsesElidedFrameStacks(t *testing.T) {
	ready := make(chan struct{})
	block := make(chan struct{})
	done := make(chan struct{})

	// 200 frames guarantees the elided-frames line regardless of the
	// runtime's exact truncation threshold, while the goroutine stays
	// parked on <-block so its stack is captured mid-recursion.
	go func() {
		defer close(done)
		deepRecurse(200, ready, block)
	}()
	<-ready

	assert.NotPanics(t, func() {
		// Ignoring the parked goroutine still parses its whole stack, but stops
		// Find retrying it as a leak; only an escaping panic is a failure here.
		_ = goleak.Find(goleak.IgnoreAnyFunction("github.com/mulgadc/spinifex/spinifex/runtime/compute/vm.deepRecurse"))
	})

	close(block)
	<-done
}
