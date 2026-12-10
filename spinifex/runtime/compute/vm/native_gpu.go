package vm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
)

// NativeGPUExecutor runs a native-GPU lab instance in place of QEMU.
type NativeGPUExecutor interface {
	// Launch creates and starts the instance. nil means the executor itself
	// reported the instance running.
	Launch(ctx context.Context, instanceID string) error
	// Remove deletes the instance. nil means a fresh inspection found it
	// absent. Removing an absent instance returns nil.
	Remove(ctx context.Context, instanceID string) error
}

var (
	// ErrNativeGPUUncertain wraps an executor error from a mutating call that
	// may still take effect, so absence observed later is no proof.
	ErrNativeGPUUncertain = errors.New("native-GPU executor outcome unknown")
	// ErrNativeGPUUnavailable means no executor is wired on this node.
	ErrNativeGPUUnavailable = errors.New("native-GPU executor not available")
	// ErrNativeGPUUnresolved means an earlier mutating call has an unknown
	// outcome, so the instance keeps its slot until an operator resolves it.
	ErrNativeGPUUnresolved = errors.New("native-GPU instance has an unresolved executor call")
)

// nativeGPUUnresolved reads the unresolved mark under the manager lock.
func (m *Manager) nativeGPUUnresolved(instance *VM) string {
	var op string
	m.Inspect(instance, func(v *VM) {
		if v.NativeGPU != nil {
			op = v.NativeGPU.Unresolved
		}
	})
	return op
}

// markNativeGPUUnresolved records that a mutating call has an unknown outcome
// and persists it, so a restart keeps the slot held too.
func (m *Manager) markNativeGPUUnresolved(instance *VM, op string, cause error) {
	m.Inspect(instance, func(v *VM) {
		if v.NativeGPU != nil && v.NativeGPU.Unresolved == "" {
			v.NativeGPU.Unresolved = op
		}
	})
	slog.Error("Native-GPU executor call outcome unknown; slot held until an operator resolves it",
		"instanceId", instance.ID, "op", op, "err", cause)
	if err := m.writeRunningState(); err != nil {
		slog.Error("Failed to persist unresolved native-GPU instance", "instanceId", instance.ID, "err", err)
	}
}

// launchNativeGPU is launch for a native-GPU lab instance. It never mounts
// volumes, claims a passthrough GPU or starts QEMU. Running is written only
// after the executor reports the instance running.
func (m *Manager) launchNativeGPU(ctx context.Context, instance *VM) error {
	exec := m.deps.NativeGPU
	if exec == nil {
		return ErrNativeGPUUnavailable
	}
	m.nativeMu.Lock()
	defer m.nativeMu.Unlock()

	if !m.launchStillValid(instance) {
		return nil
	}
	if op := m.nativeGPUUnresolved(instance); op != "" {
		return fmt.Errorf("%w: %s", ErrNativeGPUUnresolved, op)
	}

	if err := exec.Launch(ctx, instance.ID); err != nil {
		if errors.Is(err, ErrNativeGPUUncertain) {
			m.markNativeGPUUnresolved(instance, "launch", err)
		}
		return err
	}

	m.Insert(instance)
	// A terminate that won the race waits on nativeMu and removes the
	// instance once this returns.
	if !m.launchStillValid(instance) {
		return nil
	}
	m.Inspect(instance, func(v *VM) { v.FirstLaunch = false })
	if m.deps.TransitionState != nil {
		if err := m.deps.TransitionState(instance, StateRunning); err != nil {
			slog.ErrorContext(ctx, "Failed to transition native-GPU instance to running", "instanceId", instance.ID, "err", err)
			return err
		}
	}
	if m.deps.Hooks.OnInstanceUp != nil {
		if err := m.deps.Hooks.OnInstanceUp(instance); err != nil {
			slog.ErrorContext(ctx, "OnInstanceUp hook reported error during native-GPU launch",
				"instance", instance.ID, "err", err)
		}
	}
	return nil
}

// removeNativeGPU deletes the executor's instance and frees the slot only
// when the executor confirms it absent. On any other result the slot stays
// held and the instance stays shutting-down.
func (m *Manager) removeNativeGPU(instance *VM) error {
	m.nativeMu.Lock()
	defer m.nativeMu.Unlock()

	if op := m.nativeGPUUnresolved(instance); op != "" {
		return fmt.Errorf("%w: %s", ErrNativeGPUUnresolved, op)
	}
	exec := m.deps.NativeGPU
	if exec == nil {
		return ErrNativeGPUUnavailable
	}
	if err := exec.Remove(context.Background(), instance.ID); err != nil {
		if errors.Is(err, ErrNativeGPUUncertain) {
			m.markNativeGPUUnresolved(instance, "remove", err)
		}
		return err
	}
	m.deallocateResources(instance)
	return nil
}

// terminateNativeGPU finishes a terminate of a shutting-down native-GPU
// instance. A failed removal leaves the record shutting-down with its slot.
func (m *Manager) terminateNativeGPU(instance *VM) error {
	if err := m.removeNativeGPU(instance); err != nil {
		slog.Error("Native-GPU instance not confirmed removed; keeping it shutting-down with its slot",
			"instanceId", instance.ID, "err", err)
		return err
	}
	return m.finalizeTerminated(instance)
}

// restoreNativeGPU classifies a native-GPU record at daemon start. It holds
// the slot for every such record and never touches QEMU. Only a running record
// is known to have no executor call in flight. Any other record may hide a
// create the executor still runs, so it is marked unresolved and kept.
func (m *Manager) restoreNativeGPU(instance *VM) {
	if m.deps.Resources != nil && instance.InstanceType != "" {
		if err := m.deps.Resources.Allocate(instance.InstanceType); err != nil {
			slog.Error("Native-GPU instance restored without a free slot; its state is kept",
				"instanceId", instance.ID, "err", err)
		}
	}

	if instance.Status == StateRunning {
		if m.deps.Hooks.OnInstanceUp != nil {
			if err := m.deps.Hooks.OnInstanceUp(instance); err != nil {
				slog.Error("OnInstanceUp hook failed for restored native-GPU instance",
					"instanceId", instance.ID, "err", err)
			}
		}
		return
	}

	if instance.NativeGPU.Unresolved == "" {
		instance.NativeGPU.Unresolved = "restart:" + string(instance.Status)
	}
	slog.Error("Native-GPU instance was mid-transition at restart; slot held until an operator resolves it",
		"instanceId", instance.ID, "status", string(instance.Status), "unresolved", instance.NativeGPU.Unresolved)
	if instance.Status != StateShuttingDown && instance.Status != StateError {
		instance.Status = StateError
		if instance.Instance != nil {
			instance.Instance.StateReason = &ec2.StateReason{
				Code:    aws.String("Server.InternalError"),
				Message: aws.String("native_gpu_launch_interrupted"),
			}
		}
	}
	if m.deps.Hooks.OnInstanceRecovering != nil {
		m.deps.Hooks.OnInstanceRecovering(instance)
	}
}
