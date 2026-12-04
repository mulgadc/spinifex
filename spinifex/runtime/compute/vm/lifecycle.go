package vm

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	telemetryv1 "github.com/mulgadc/spinifex/contracts/telemetry/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instance/uefistore"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instancetypes"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/nbd"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// vmTracerName is the stable instrumentation scope for VM lifecycle traces.
// It intentionally survives this package relocation so existing dashboards
// and alerts do not split their trace series.
const vmTracerName = "github.com/mulgadc/spinifex/spinifex/vm"

// noTraceKey marks a context whose QMP commands should not open spans —
// used by the heartbeat poller, which would otherwise root a trace per tick.
type noTraceKey struct{}

// endSpanWithError records err (if any) on span and ends it.
func endSpanWithError(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// recordInstanceFailure surfaces a reaped-launch as an APM error event on the
// active span so the failure reason is queryable in the error stream,
// correlated by trace id. No-op when ctx carries no recording span.
func recordInstanceFailure(ctx context.Context, instanceID, reason string) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	span.RecordError(fmt.Errorf("instance %s launch failed: %s", instanceID, reason),
		trace.WithAttributes(
			attribute.String("instance.id", instanceID),
			attribute.String("failure.reason", reason),
		))
}

// RG-4 guest OOM tiers: user guests are reaped first; system instances (ELBv2,
// EKS) rank above user guests but below infra (OOMScoreAdjust=-500).
const (
	oomScoreUserGuest      = 500 // ManagedBy == "" — customer instance, reaped first
	oomScoreSystemInstance = 0   // ManagedBy != "" — elbv2 / eks, protected above user guests
)

// guestOOMScore returns the oom_score_adj per the RG-4 ladder.
// Pure function; split out for unit-testability.
func guestOOMScore(managedBy string) int {
	if managedBy == "" {
		return oomScoreUserGuest
	}
	return oomScoreSystemInstance
}

// Run launches a VM: validate state, mount volumes, exec QEMU, attach QMP,
// transition to Running, fire OnInstanceUp. Inserts the instance before
// transitioning. Used by RunInstances, start-stopped handler, restore, and crash recovery.
func (m *Manager) Run(ctx context.Context, instance *VM) error {
	return m.launch(ctx, instance, nil)
}

// Start re-launches a stopped instance by id. Returns ErrInstanceNotFound when
// id is unknown so callers can map the failure to InvalidInstanceID.NotFound.
func (m *Manager) Start(ctx context.Context, id string) error {
	instance, ok := m.Get(id)
	if !ok {
		return fmt.Errorf("%w: %s", ErrInstanceNotFound, id)
	}
	// Only the rejoin reconcile may restart it: it checks the record still assigns it here.
	isolated := false
	m.Inspect(instance, func(v *VM) { isolated = IsolationFenced(v.Instance) })
	if isolated {
		return fmt.Errorf("%w: %s was stopped by the isolation fence", ErrInvalidTransition, id)
	}
	rec, err := m.checkUEFIVarStore(ctx, instance)
	if err != nil {
		return err
	}
	// StateError is rejected by launchStillValid; move to Pending first so
	// launch proceeds (resource re-allocation is the caller's responsibility).
	if m.Status(instance) == StateError && m.deps.TransitionState != nil {
		if err := m.deps.TransitionState(instance, StatePending); err != nil {
			return err
		}
	}
	return m.launch(ctx, instance, &uefiPrecheck{rec: rec})
}

// uefiPrecheck is a variable store check a caller of launch already made,
// so launch does not read the store record again.
type uefiPrecheck struct {
	rec *uefistore.UEFIStoreRecord
}

// launchStillValid returns true when status is still pending/stopped/provisioning.
// Returns false if a concurrent terminate took ownership; launch must bail.
func (m *Manager) launchStillValid(instance *VM) bool {
	if instance.superseded.Load() {
		slog.Info("Launch aborted: another node holds the instance", "instanceId", instance.ID)
		return false
	}
	status := m.Status(instance)
	if status == StatePending || status == StateStopped || status == StateProvisioning {
		return true
	}
	slog.Info("Launch aborted by concurrent terminate", "instanceId", instance.ID, "status", string(status))
	return false
}

// launch is the orchestrator: pid check, mount volumes, exec QEMU, attach
// QMP, fire OnInstanceUp, transition to Running. A nil pre checks the
// variable store here.
func (m *Manager) launch(ctx context.Context, instance *VM, pre *uefiPrecheck) (err error) {
	ctx, span := otel.Tracer(vmTracerName).Start(ctx, "vm.launch",
		trace.WithAttributes(
			attribute.String("instance.id", instance.ID),
			attribute.String("instance.type", instance.InstanceType),
		))
	defer func() { endSpanWithError(span, err) }()

	if !m.launchStillValid(instance) {
		return nil
	}

	// Before the reason below is cleared, so a refused start changes nothing.
	if pre == nil {
		rec, err := m.checkUEFIVarStore(ctx, instance)
		if err != nil {
			slog.ErrorContext(ctx, "Refusing to launch a UEFI instance without a variable store",
				"instanceId", instance.ID, "err", err)
			return err
		}
		pre = &uefiPrecheck{rec: rec}
	}

	// A reason left by the stop, or by a restore that found this node could not
	// schedule the instance, describes a state the instance is now leaving.
	// Clearing it here keeps the node the only writer of the field.
	m.Inspect(instance, func(v *VM) {
		if v.Instance != nil {
			v.Instance.StateReason = nil
			v.Instance.StateTransitionReason = nil
		}
	})

	pid, _ := hostprocess.ReadPidFile(instance.ID)
	if pid > 0 {
		process, err := os.FindProcess(pid)
		if err != nil {
			return err
		}
		if err := process.Signal(syscall.Signal(0)); err == nil {
			slog.ErrorContext(ctx, "Instance is already running", "InstanceID", instance.ID, "pid", pid)
			return errors.New("instance is already running")
		}
	}

	// Before the mount, so a store this node cannot boot fails the launch
	// with nothing to roll back but the claim, which a launch that fails
	// before QEMU starts gives back.
	uefiCtx, uefiSpan := otel.Tracer(vmTracerName).Start(ctx, "vm.launch.uefi_var_store")
	uefiHeld, uefiErr := m.prepareUEFIVarStore(uefiCtx, instance, pre.rec)
	endSpanWithError(uefiSpan, uefiErr)
	guestMayHaveRun := false
	defer func() {
		switch {
		case !guestMayHaveRun:
			m.dropUEFIWriter(instance.ID, "rollback", false)
			if err != nil {
				m.releaseUEFIClaim(ctx, instance.ID, uefiHeld)
			}
		case err != nil:
			m.settleFailedUEFILaunch(instance)
		}
	}()
	if uefiErr != nil {
		slog.ErrorContext(ctx, "Failed to prepare the UEFI variable store", "instanceId", instance.ID, "err", uefiErr)
		return uefiErr
	}

	// A detach that unplugged a disk but failed its write left the mapping
	// marked; a fresh guest must not get that disk back.
	m.dropDetachingVolumes(instance)

	_, mountSpan := otel.Tracer(vmTracerName).Start(ctx, "vm.launch.mount_volumes")
	mountErr := m.deps.VolumeMounter.Mount(ctx, instance)
	endSpanWithError(mountSpan, mountErr)
	if mountErr != nil {
		slog.ErrorContext(ctx, "Failed to mount volumes", "err", mountErr)
		return mountErr
	}

	// Re-check status — Mount can take 30+s on cold AMIs, and a terminate may
	// race in during that window; bail to avoid resource contention.
	if !m.launchStillValid(instance) {
		return nil
	}

	// Make the routing record durable before QEMU can write. If persistence
	// fails, unmounting seals the untouched backend and keeps the launch from
	// exposing a writer that snapshots would classify as available.
	if stateErr := m.markAttachedVolumesInUse(instance); stateErr != nil {
		if unmountErr := m.unmountVolumes(ctx, instance); unmountErr != nil {
			return errors.Join(
				fmt.Errorf("persist attached volume state: %w", stateErr),
				fmt.Errorf("rollback mounted volumes: %w", unmountErr),
			)
		}
		return fmt.Errorf("persist attached volume state: %w", stateErr)
	}

	_, qemuSpan := otel.Tracer(vmTracerName).Start(ctx, "vm.launch.start_qemu")
	m.startUEFIWriter(instance.ID, uefiHeld != nil && uefiHeld.reused)
	qemuErr := m.startQEMU(instance)
	guestMayHaveRun = !errors.Is(qemuErr, errQEMUNotStarted)
	endSpanWithError(qemuSpan, qemuErr)
	if qemuErr != nil {
		slog.ErrorContext(ctx, "Failed to launch instance", "err", qemuErr)
		return qemuErr
	}

	_, qmpSpan := otel.Tracer(vmTracerName).Start(ctx, "vm.launch.qmp_connect")
	qmpClient, err := newQMPClientWithHandshake(ctx, instance)
	endSpanWithError(qmpSpan, err)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create QMP client", "err", err)
		// QEMU started but QMP handshake failed. Kill it synchronously so the
		// VFIO device is released before the caller frees the GPU pool entry;
		// otherwise the next Claim gets the same PCI address while QEMU still
		// holds /dev/vfio/<group>, causing "device or resource busy".
		if pid, pidErr := hostprocess.ReadPidFile(instance.ID); pidErr == nil && pid > 0 {
			if proc, procErr := os.FindProcess(pid); procErr == nil {
				_ = proc.Signal(syscall.SIGKILL)
			}
			_ = hostprocess.WaitForProcessExit(pid, 10*time.Second)
		}
		return err
	}
	instance.QMPClient = qmpClient
	go m.qmpHeartbeat(instance)
	// QEMU answers its monitor only after opening every drive.
	if m.deps.Resources != nil {
		m.deps.Resources.ExportOpened(instance.ID)
	}

	m.Insert(instance)

	// Final race check — a concurrent terminate may have already transitioned to
	// shutting-down; let that goroutine own cleanup.
	if !m.launchStillValid(instance) {
		return nil
	}

	// Cleared before the running state is written, so the record that says
	// running never also says the instance may be terminated on a failure.
	m.Inspect(instance, func(v *VM) { v.FirstLaunch = false })

	if m.deps.TransitionState != nil {
		_, stateSpan := otel.Tracer(vmTracerName).Start(ctx, "vm.launch.persist_state")
		transitionErr := m.deps.TransitionState(instance, StateRunning)
		endSpanWithError(stateSpan, transitionErr)
		if transitionErr != nil {
			slog.ErrorContext(ctx, "Failed to transition instance to running", "instanceId", instance.ID, "err", transitionErr)
			return transitionErr
		}
	}

	if m.deps.Hooks.OnInstanceUp != nil {
		// Launch path: per-instance subscribe failures are logged and the
		// launch still succeeds. The instance is reachable via cluster
		// fan-out (DescribeInstances) and the next OnInstanceUp on a
		// state-touching event will reinstall the subs idempotently.
		if err := m.deps.Hooks.OnInstanceUp(instance); err != nil {
			slog.ErrorContext(ctx, "OnInstanceUp hook reported error during launch",
				"instance", instance.ID, "err", err)
		}
	}

	return nil
}

// markAttachedVolumesInUse persists routing state for every attached EBS
// volume before a launch exposes them to QEMU. Callers must abort or fail
// recovery when an update fails; logging and continuing would let snapshots
// mistake a live writer for an available volume.
func (m *Manager) markAttachedVolumesInUse(instance *VM) error {
	instance.EBSRequests.Mu.Lock()
	requests := append([]EBSRequest(nil), instance.EBSRequests.Requests...)
	instance.EBSRequests.Mu.Unlock()

	for _, ebsReq := range requests {
		if ebsReq.Detaching {
			continue
		}
		if m.deps.VolumeStateUpdater == nil {
			return errors.New("volume state updater not wired")
		}
		attachment := VolumeAttachment{InstanceID: instance.ID, AttachedAt: time.Now().UTC()}
		if _, err := m.deps.VolumeStateUpdater.MarkVolumeAttached(instance.AccountID, ebsReq.Name, ebsReq.DeviceName, attachment); err != nil {
			return fmt.Errorf("persist in-use state for volume %s: %w", ebsReq.Name, err)
		}
	}
	return nil
}

// dropDetachingVolumes removes each mapping whose detach began, so a launch
// publishes and plugs none of them.
func (m *Manager) dropDetachingVolumes(instance *VM) {
	var detaching []string
	instance.EBSRequests.Mu.Lock()
	for _, req := range instance.EBSRequests.Requests {
		if req.Detaching {
			detaching = append(detaching, req.Name)
		}
	}
	instance.EBSRequests.Mu.Unlock()
	for _, volumeID := range detaching {
		m.dropVolumeMapping(instance, volumeID)
	}
}

const (
	nbdReadyTimeout    = 5 * time.Second
	qemuStartupTimeout = 5 * time.Second
	// launcherReapGrace bounds how long the timeout path waits for the
	// killed launch's exit status before falling back to the timeout error:
	// a SIGKILLed child is reaped in milliseconds, and the grace exists so
	// the timeout never hangs the request.
	launcherReapGrace = 5 * time.Second
)

// waitForNBDReady is a test seam over nbd.WaitForNBDReady.
var waitForNBDReady = nbd.WaitForNBDReady

// qemuStderrLevel reports the level a QEMU stderr line belongs at. QEMU
// announces its own exit on stderr, so the notice for the signal a stop sends
// it is the shutdown working rather than a fault.
func qemuStderrLevel(line string) slog.Level {
	if strings.Contains(line, "terminating on signal") {
		return slog.LevelInfo
	}
	return slog.LevelError
}

// errQEMUNotStarted wraps a startQEMU failure from before the QEMU process
// started, so no guest can have run.
var errQEMUNotStarted = errors.New("qemu process was not started")

// startQEMU launches the QEMU process for instance and waits for startup to
// confirm. The console log is opened in append mode, so a replacement process
// keeps what the guest printed before it.
func (m *Manager) startQEMU(instance *VM) (err error) {
	started := false
	defer func() {
		if err != nil && !started {
			err = fmt.Errorf("%w: %w", errQEMUNotStarted, err)
		}
	}()
	pidFile, err := hostprocess.GeneratePidFile(instance.ID)
	if err != nil {
		slog.Error("Failed to generate PID file", "err", err)
		return err
	}

	if m.deps.InstanceTypes == nil {
		return fmt.Errorf("InstanceTypeResolver not wired")
	}
	spec, ok := m.deps.InstanceTypes.Resolve(instance.InstanceType)
	if !ok {
		return fmt.Errorf("instance type %s not found", instance.InstanceType)
	}

	runtimeDir := hostprocess.RuntimeDir()
	consoleLogPath := filepath.Join(runtimeDir, fmt.Sprintf("console-%s.log", instance.ID))
	serialSocket := filepath.Join(runtimeDir, fmt.Sprintf("serial-%s.sock", instance.ID))

	// Writes to the VM record below are under the manager lock, because the
	// daemon persists the record under it.
	if instance.DirectBoot {
		// Direct-boot (microvm) path: vm.Config was pre-built by the launcher.
		// Only fill in the runtime-generated paths that are not known until now.
		// SerialSocket is intentionally omitted: microvm uses a file chardev
		// so kernel output is captured without a socket client.
		m.Inspect(instance, func(v *VM) {
			v.Config.PIDFile = pidFile
			v.Config.ConsoleLogPath = consoleLogPath
		})
	} else {
		base := buildBaseVMConfig(instance.ID, instance.InstanceType, pidFile, consoleLogPath, serialSocket, spec.Architecture, instance.BootMode, spec.VCPUs, spec.MemoryMiB)
		m.Inspect(instance, func(v *VM) { v.Config = base })
		m.initENIRequests(instance)

		instance.EBSRequests.Mu.Lock()
		driveCfg, err := buildDiskBootDrives(instance.EBSRequests.Requests, spec.VCPUs, instance.Config.MachineType)
		instance.EBSRequests.Mu.Unlock()
		if err != nil {
			return err
		}
		m.Inspect(instance, func(v *VM) {
			v.Config.Drives = append(v.Config.Drives, driveCfg.Drives...)
			v.Config.IOThreads = append(v.Config.IOThreads, driveCfg.IOThreads...)
			v.Config.Devices = append(v.Config.Devices, driveCfg.Devices...)
			v.Config.Blockdevs = append(v.Config.Blockdevs, driveCfg.Blockdevs...)
		})

		varsDrive, err := m.uefiVarsDrive(instance)
		if err != nil {
			return err
		}
		if varsDrive != nil {
			m.Inspect(instance, func(v *VM) { v.Config.Drives = append(v.Config.Drives, *varsDrive) })
		}
	}

	if instance.DirectBoot {
		// Direct-boot (microvm) path: NetDevs and Devices are already set in
		// the pre-built Config. Only create host-side tap devices for VPC ENIs
		// so the kernel tap interfaces exist before QEMU opens them.
		if instance.ENIId != "" && m.deps.NetworkPlumber != nil {
			// Primary tap goes on br-imds (so its egress meets the IMDS demux
			// flows); the bridge must exist before SetupTap can attach to it.
			if err := m.deps.NetworkPlumber.EnsureIMDSDatapathBridge(); err != nil {
				slog.Error("Failed to ensure IMDS bridge (direct-boot)", "eni", instance.ENIId, "err", err)
				return fmt.Errorf("ensure IMDS bridge: %w", err)
			}
			// Single-queue: the pre-built Config's netdevs come from the
			// launcher, and a tap with more queues than its netdev asks for
			// would leave the extra queues unopened.
			tapSpec := IMDSPrimaryTapSpec(instance.ENIId, 1, m.deps.GuestMTU)
			if err := m.deps.NetworkPlumber.SetupTap(tapSpec); err != nil {
				slog.Error("Failed to set up tap device (direct-boot)", "eni", instance.ENIId, "err", err)
				return fmt.Errorf("setup tap device: %w", err)
			}
			slog.Info("VPC tap configured (direct-boot)", "tap", tapSpec.Name, "bridge", tapSpec.Bridge, "eni", instance.ENIId, "mac", instance.ENIMac)
			if err := m.attachPrimaryIMDSDatapath(instance); err != nil {
				return err
			}
			for _, extra := range instance.ExtraENIs {
				extraSpec := VPCTapSpec(extra.ENIID, extra.ENIMac, 1, m.deps.GuestMTU)
				if err := m.deps.NetworkPlumber.SetupTap(extraSpec); err != nil {
					slog.Error("Failed to set up extra ENI tap (direct-boot)", "eni", extra.ENIID, "err", err)
					return fmt.Errorf("setup tap device for extra ENI %s: %w", extra.ENIID, err)
				}
			}
		}
		if instance.MgmtMAC != "" && m.deps.NetworkPlumber != nil {
			mgmtTap := MgmtTapName(instance.ID)
			mgmtBridge := "br-mgmt"
			if err := m.deps.NetworkPlumber.SetupTap(TapSpec{Name: mgmtTap, Bridge: mgmtBridge}); err != nil {
				slog.Error("Failed to set up mgmt tap (direct-boot)", "tap", mgmtTap, "err", err)
				return fmt.Errorf("setup mgmt tap: %w", err)
			}
			slog.Info("Mgmt tap configured (direct-boot)", "tap", mgmtTap, "mac", instance.MgmtMAC, "ip", instance.MgmtIP, "instanceId", instance.ID)
		}
	} else {
		if instance.ENIId != "" && m.deps.NetworkPlumber != nil {
			// Primary tap goes on br-imds (so its egress meets the IMDS demux
			// flows); the bridge must exist before SetupTap can attach to it.
			if err := m.deps.NetworkPlumber.EnsureIMDSDatapathBridge(); err != nil {
				slog.Error("Failed to ensure IMDS bridge", "eni", instance.ENIId, "err", err)
				return fmt.Errorf("ensure IMDS bridge: %w", err)
			}
			queues := NICQueues(instance.Config.CPUCount)
			spec := IMDSPrimaryTapSpec(instance.ENIId, queues, m.deps.GuestMTU)
			if err := m.deps.NetworkPlumber.SetupTap(spec); err != nil {
				slog.Error("Failed to set up tap device", "eni", instance.ENIId, "err", err)
				return fmt.Errorf("setup tap device: %w", err)
			}
			tapName := spec.Name

			m.Inspect(instance, func(v *VM) {
				v.Config.NetDevs = append(v.Config.NetDevs, TapNetDev("net0", tapName, queues))
				v.Config.Devices = append(v.Config.Devices, NetDevice(v.Config.MachineType, "net0", v.ENIMac, queues, m.deps.GuestMTU))
			})
			slog.Info("VPC networking configured", "tap", tapName, "bridge", spec.Bridge, "eni", instance.ENIId, "mac", instance.ENIMac, "queues", queues)
			if err := m.attachPrimaryIMDSDatapath(instance); err != nil {
				return err
			}

			if err := m.setupExtraENINICs(instance); err != nil {
				return err
			}

			if m.deps.DevNetworking {
				m.appendDevHostfwdNIC(instance)
			}
		} else {
			sshDebugAddr, err := findFreePort()
			if err != nil {
				slog.Error("Failed to find free port", "err", err)
				return err
			}
			_, sshDebugPort, err := net.SplitHostPort(sshDebugAddr)
			if err != nil {
				slog.Error("Failed to parse port from address", "addr", sshDebugAddr, "err", err)
				return fmt.Errorf("parse port from %s: %w", sshDebugAddr, err)
			}

			bindIP := m.deps.BindHost
			if bindIP == "" || bindIP == "0.0.0.0" {
				bindIP = "127.0.0.1"
			}
			m.Inspect(instance, func(v *VM) {
				v.Config.NetDevs = append(v.Config.NetDevs, NetDev{
					Value: fmt.Sprintf("user,id=net0,hostfwd=tcp:%s:%s-:22", bindIP, sshDebugPort),
				})
				v.Config.Devices = append(v.Config.Devices, NetDevice(v.Config.MachineType, "net0", "", 0, m.deps.GuestMTU))
			})
		}

		if instance.MgmtMAC != "" {
			mgmtTap := MgmtTapName(instance.ID)
			// Pre-create the mgmt tap owned by the daemon euid, mirroring the
			// direct-boot branch above. The non-root daemon has no CAP_NET_ADMIN,
			// so QEMU can only attach a tap it already owns; without this the
			// disk-boot/restart path fails with /dev/net/tun: Operation not
			// permitted (blocks stopped-instance restart incl. EKS CP recovery).
			if m.deps.NetworkPlumber != nil {
				if err := m.deps.NetworkPlumber.SetupTap(TapSpec{Name: mgmtTap, Bridge: "br-mgmt"}); err != nil {
					slog.Error("Failed to set up mgmt tap", "tap", mgmtTap, "err", err)
					return fmt.Errorf("setup mgmt tap: %w", err)
				}
			}
			// Single-queue: the mgmt NIC carries control-plane traffic only, so
			// it takes vhost but not the per-queue kernel threads.
			m.Inspect(instance, func(v *VM) {
				v.Config.NetDevs = append(v.Config.NetDevs, TapNetDev("mgmt0", mgmtTap, 1))
				v.Config.Devices = append(v.Config.Devices, NetDevice(v.Config.MachineType, "mgmt0", v.MgmtMAC, 1, 0))
			})
			if err := m.appendSystemNetcfgFwCfg(instance); err != nil {
				return fmt.Errorf("attach system netcfg: %w", err)
			}
			slog.Info("Management NIC configured", "tap", mgmtTap, "mac", instance.MgmtMAC, "ip", instance.MgmtIP, "instanceId", instance.ID)
		}

		m.Inspect(instance, func(v *VM) { v.Config.Devices = append(v.Config.Devices, RngDevice(v.Config.MachineType)) })
	}

	for i, att := range instance.GPUAttachments {
		var devSpec string
		if att.MdevPath != "" {
			devSpec = fmt.Sprintf("vfio-pci,sysfsdev=%s,id=gpu%d,x-vga=off", att.MdevPath, i)
			slog.Info("MIG device configured", "mdev", att.MdevPath, "index", i, "instanceId", instance.ID)
		} else {
			xvga := "off"
			if att.XVGAEnabled {
				xvga = "on"
			}
			devSpec = fmt.Sprintf("vfio-pci,host=%s,id=gpu%d,x-vga=%s", att.PCIAddress, i, xvga)
			slog.Info("GPU passthrough device configured",
				"pci", att.PCIAddress, "index", i, "instanceId", instance.ID, "xvga", xvga)
		}
		m.Inspect(instance, func(v *VM) { v.Config.Devices = append(v.Config.Devices, Device{Value: devSpec}) })
	}

	qmpSocket, err := nbd.GenerateSocketFile(fmt.Sprintf("qmp-%s", instance.ID))
	if err != nil {
		slog.Error("Failed to generate QMP socket", "err", err)
		return err
	}
	m.Inspect(instance, func(v *VM) { v.Config.QMPSocket = qmpSocket })

	// A predecessor QEMU killed with SIGKILL (crash/etcd-reset restart) leaves its
	// qmp-<id>.sock inode behind. QEMU rebinds the socket, but the stale inode
	// makes the startup os.Stat probe and the QMP dial race a dead listener
	// (connection refused). Unlink it so the socket that appears is the fresh
	// QEMU's. The launch pid-check above already ruled out a live owner.
	if err := removeStaleQMPSocket(qmpSocket); err != nil {
		slog.Warn("Failed to remove stale QMP socket", "path", qmpSocket, "err", err)
	}

	// Second QMP monitor for the metrics collector; a stale socket from a
	// SIGKILLed QEMU is unlinked so the fresh process can bind. Telemetry
	// never blocks a launch — failures degrade to no metrics for this VM.
	if telemetrySocket, terr := nbd.GenerateSocketFile(telemetryv1.QMPTelemetryPrefix + instance.ID); terr != nil {
		slog.Warn("Failed to generate telemetry QMP socket", "instanceId", instance.ID, "err", terr)
	} else {
		_ = os.Remove(telemetrySocket)
		m.Inspect(instance, func(v *VM) { v.Config.TelemetryQMPSocket = telemetrySocket })
		refreshTelemetryMeta(instance)
	}

	// One snapshot feeds both the readiness probes and the direct-boot command,
	// so a concurrent remount cannot launch an endpoint that was never checked.
	instance.EBSRequests.Mu.Lock()
	requests := slices.Clone(instance.EBSRequests.Requests)
	instance.EBSRequests.Mu.Unlock()

	// A direct-boot Config is the launcher's saved base, so mounted data volumes
	// go on a launch-only copy and their current endpoints are never saved.
	launchCfg := &instance.Config
	if instance.DirectBoot && len(requests) > 0 {
		composed, err := directBootLaunchConfig(instance.Config, requests, instance.Config.CPUCount)
		if err != nil {
			return err
		}
		launchCfg = &composed
	}

	// An NBD export is waited on until it accepts connections; a block export
	// is local to the host and only has to exist. An invalid request has no
	// endpoint to probe (buildDrives rejects it on the command-line path).
	nbdEndpoints := make([]struct{ name, uri string }, 0, len(requests))
	var blockDevices []struct{ name, path string }
	for _, req := range requests {
		switch kind, _ := classifyVolumeExport(req); kind {
		case volumeExportNBD:
			nbdEndpoints = append(nbdEndpoints, struct{ name, uri string }{req.Name, req.NBDURI})
		case volumeExportBlock:
			blockDevices = append(blockDevices, struct{ name, path string }{req.Name, req.BlockDevice})
		case volumeExportInvalid:
			// Nothing to probe; buildDrives rejects it.
		}
	}
	for _, ep := range nbdEndpoints {
		if err := waitForNBDReady(ep.uri, nbdReadyTimeout); err != nil {
			return fmt.Errorf("nbd endpoint not ready for %s: %w", ep.name, err)
		}
	}
	for _, dev := range blockDevices {
		if err := checkBlockDevice(dev.path); err != nil {
			return fmt.Errorf("block device not present for %s: %w", dev.name, err)
		}
	}

	// The launch's retained identity, not its bare pid: the handle pins
	// every later signal to the launch it belongs to, where a fresh
	// FindProcess on a reused pid could signal a replacement process, and
	// the start time the kernel recorded at birth is what tells a later
	// /proc read at that pid whether it still describes the launch.
	processChan := make(chan *launchIdentity, 1)
	exitChan := make(chan int, 1)
	startupConfirmed := make(chan bool, 1)
	// The cause of a launch that never started a process travels here, so
	// the caller receives the reason — a missing wrapper, a failed pipe —
	// and not a generic failure; the deferred wrap still classifies it as
	// not-started, which keeps the UEFI rollback.
	startErr := make(chan error, 1)
	// The wrapper's own diagnostic is the positive evidence that a launch
	// failure happened before QEMU exec'd: setpriv prefixes every failure it
	// reports with its name, and QEMU's stderr never carries that prefix.
	// The stderr reader sends the first diagnostic line here and closes done
	// when the stream ends, so the startup race reads it after the child is
	// reaped and the stream has drained.
	wrapperDiag := make(chan string, 1)
	wrapperDone := make(chan struct{})

	go func() {
		cmd, err := launchCfg.Execute()
		if err != nil {
			slog.Error("Failed to execute VM", "err", err)
			startErr <- err
			processChan <- nil
			return
		}

		stdout, err := cmd.StdoutPipe()
		if err != nil {
			slog.Error("Failed to pipe STDOUT VM", "err", err)
			startErr <- err
			processChan <- nil
			return
		}

		// The stderr pipe is owned here, not by exec.Cmd: StderrPipe closes
		// its read end at Wait, which can drop data the child wrote but the
		// scanner has not read yet — including the wrapper diagnostic a
		// pre-exec failure depends on. An os.Pipe whose write end the parent
		// closes after Start drains fully: EOF arrives when the child exits
		// and its copy closes, so the reader sees every line before done.
		stderrR, stderrW, err := os.Pipe()
		if err != nil {
			slog.Error("Failed to pipe STDERR VM", "err", err)
			startErr <- err
			processChan <- nil
			return
		}
		cmd.Stderr = stderrW

		if err := cmd.Start(); err != nil {
			slog.Error("Failed to start VM", "err", err)
			_ = stderrW.Close()
			_ = stderrR.Close()
			startErr <- err
			processChan <- nil
			return
		}

		slog.Info("VM started successfully", "pid", cmd.Process.Pid)
		instance.qemuPID.Store(int64(cmd.Process.Pid))

		// The parent's write-end copy closes now: the child holds its own
		// dup, so the reader sees EOF only when the child exits, after every
		// line it wrote has drained.
		_ = stderrW.Close()

		oomScore := guestOOMScore(instance.ManagedBy)
		if err := hostprocess.SetOOMScore(cmd.Process.Pid, oomScore); err != nil {
			slog.Warn("Failed to set QEMU OOM score", "pid", cmd.Process.Pid, "score", oomScore, "err", err)
		}

		go func() {
			scanner := bufio.NewScanner(stdout)
			for scanner.Scan() {
				slog.Info("[qemu]", "line", scanner.Text())
			}
		}()
		go func() {
			scanner := bufio.NewScanner(stderrR)
			slog.Info("QEMU stderr reader started")
			for scanner.Scan() {
				line := scanner.Text()
				if wrapperDiagLine(line) {
					select {
					case wrapperDiag <- line:
					default:
					}
				}
				slog.Log(context.Background(), qemuStderrLevel(line), "[qemu-stderr]", "line", line)
			}
			close(wrapperDone)
			_ = stderrR.Close()
		}()

		// The start time is read at birth: it is the identity the kill-time
		// state read is validated against, and a read this early cannot fail
		// while the process exists. A failure is carried as zero ticks,
		// which refuses the kill-time override for lack of identity.
		startTicks, tickErr := procStartTicks(cmd.Process.Pid)
		if tickErr != nil {
			slog.Warn("Cannot read the launch's start time; the kill-time state read will not override the marker", "err", tickErr)
		}
		processChan <- &launchIdentity{proc: cmd.Process, startTicks: startTicks}

		waitErr := cmd.Wait()
		if waitErr != nil {
			slog.Error("VM process exited", "instance", instance.ID, "err", waitErr)
		}

		// The real exit status survives to the startup race: a pre-exec
		// wrapper failure (setpriv exits 126 or 127 without having exec'd
		// QEMU) must reach the not-started classification, while a QEMU that
		// exec'd and exited keeps the may-have-run semantics.
		code := 0
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			code = exitErr.ExitCode()
		}

		select {
		case exitChan <- code:
		default:
		}

		confirmed := <-startupConfirmed
		if !confirmed {
			return
		}

		// A reboot ends this process on purpose and starts its replacement, so
		// the exit belongs to the reboot rather than to crash recovery.
		if instance.qemuPID.Load() != int64(cmd.Process.Pid) {
			slog.Info("Replaced VM process exited", "instance", instance.ID, "pid", cmd.Process.Pid, "err", waitErr)
			return
		}
		m.HandleQEMUExit(instance, waitErr)
	}()

	launchID := <-processChan
	if launchID == nil {
		// The cause — a missing wrapper, a failed pipe — reaches the caller
		// wrapped as not-started by the defer above, so the UEFI rollback
		// runs and the log names the reason.
		return <-startErr
	}
	started = true

	// Race QMP-socket appearance against early process exit; SIGKILL on timeout
	// so a wedged QEMU does not orphan its tap / volumes.
	timeoutTimer := time.NewTimer(qemuStartupTimeout)
	defer timeoutTimer.Stop()
	pollTicker := time.NewTicker(20 * time.Millisecond)
	defer pollTicker.Stop()
	// classifyLaunchExit turns a launcher exit status into the startup
	// error, shared by the raced-exit branch and the timeout branch: the
	// exec-status marker and the wrapper's diagnostic decide, so a wrapper
	// that failed before exec classifies as not-started wherever the exit
	// is observed from. deadlineExpired says the startup deadline already
	// fired and was consumed by the outer select — the classifier must not
	// wait on the drained timer, or a descendant holding stderr open would
	// hang the timeout path. killedBeforeExec says the launch was frozen at
	// the wrapper when the kill was decided — a stopped process cannot exec,
	// so the exec never completed, whatever the marker written before it
	// says.
	classifyLaunchExit := func(code int, deadlineExpired, killedBeforeExec bool) error {
		// The reader usually terminates right after the child is
		// reaped: the parent's write end closed at Start and the
		// child's closes at exit. A descendant that inherited stderr
		// can hold it open past the child, so the drain is bounded by
		// the startup deadline — the classification below does not
		// depend on it.
		diag := ""
		select {
		case d := <-wrapperDiag:
			diag = d
		default:
			if !deadlineExpired {
				select {
				case <-wrapperDone:
					select {
					case d := <-wrapperDiag:
						diag = d
					default:
					}
				case <-timeoutTimer.C:
				}
			}
		}
		// The exec-status marker is the classification evidence: the
		// shell between setpriv and QEMU writes it after setpriv's
		// privilege setup succeeded and before it execs QEMU. A launch
		// whose marker is absent at exit never reached QEMU's exec, so
		// no guest can have run and the not-started classification
		// holds — no QEMU exit path touches the file, a stale marker
		// was removed before the command was built, and the script's
		// own exec failure removes it. Without a QMP socket there is no
		// marker and the exit stays ambiguous on the may-have-run path.
		// The wrapper's own diagnostic, when the bounded stderr drain
		// caught it, names the cause.
		wrapperNeverExeced := killedBeforeExec
		if instance.Config.QMPSocket != "" {
			_, statErr := os.Stat(instance.Config.QMPSocket + ".execed")
			switch {
			case statErr == nil:
				// The marker is present: the launch belonged to QEMU
				// from the moment the shell wrote it — unless the
				// launch was frozen at the wrapper when the kill was
				// decided, which is killedBeforeExec's evidence and
				// overrides the marker: the exec never completed.
			case errors.Is(statErr, os.ErrNotExist):
				// Definitively absent: the shell never completed its
				// write, so QEMU was never exec'd. The script's control
				// flow makes this positive evidence, and every pre-exec
				// failure it can produce leaves the cause on stderr.
				wrapperNeverExeced = true
			default:
				// The lookup itself failed — an unreadable directory, a
				// dying filesystem. The launch status is ambiguous, so
				// pending writes are preserved rather than rolled back.
				slog.Warn("Cannot read the exec-status marker; treating the launch as possibly run",
					"instance", instance.ID, "err", statErr)
			}
			// The marker's purpose is served once it is read: remove it so
			// a classified launch leaves nothing behind for the runtime
			// directory to accumulate.
			_ = os.Remove(instance.Config.QMPSocket + ".execed")
		}
		errorMsg := wrapperExitError(code, diag, wrapperNeverExeced)
		slog.Error("Failed to launch qemu", "err", errorMsg, "instanceId", instance.ID)
		return errorMsg
	}

	for {
		if _, err := os.Stat(instance.Config.QMPSocket); err == nil {
			startupConfirmed <- true
			// Startup succeeded: the marker's evidence was consumed and the
			// instance is running, so nothing of the launch needs to be
			// left in the runtime directory.
			_ = os.Remove(instance.Config.QMPSocket + ".execed")
			slog.Info("QEMU started successfully and is running",
				"console_log", instance.Config.ConsoleLogPath,
				"serial_socket", instance.Config.SerialSocket)
			break
		}
		select {
		case code := <-exitChan:
			startupConfirmed <- false
			return classifyLaunchExit(code, false, false)
		case <-timeoutTimer.C:
			startupConfirmed <- false
			// Freeze the launch before reading its state and killing it: a
			// stopped process cannot exec, so the program the kernel records
			// at this pid cannot change between the read and the kill — the
			// window the marker alone leaves open, where the kill lands
			// between the marker's rename and the exec and a launch that
			// never ran QEMU carries its marker down the writeback path. A
			// launch frozen at the wrapper has not exec'd, whatever the
			// marker says; a launch already at QEMU, or one whose state
			// cannot be read, leaves the decision to the marker. Both
			// signals go through the retained handle: a launch the launcher
			// already reaped reports ErrProcessDone instead of letting a
			// signal reach a replacement process on a reused pid.
			name, killedBeforeExec := frozenLaunchComm(launchID)
			if killedBeforeExec {
				slog.Warn("The launch was killed before QEMU exec'd; the exec-status marker does not stand for a started QEMU",
					"instance", instance.ID, "process", name)
			}
			_ = launchID.proc.Signal(syscall.SIGKILL)
			// The kill makes the launcher's Wait return and its exit
			// status land on exitChan shortly, so the same launch-status
			// check a raced exit gets decides here too: a wrapper that
			// failed before exec must still roll back, and the timeout
			// must not mask it. A launch that had run — the marker
			// present and no frozen-wrapper evidence — keeps the timeout
			// error and preserves the guest's pending writes. The
			// deadline is passed as already expired, so the classifier
			// never waits on the drained timer.
			select {
			case code := <-exitChan:
				if err := classifyLaunchExit(code, true, killedBeforeExec); errors.Is(err, errQEMUNotStarted) {
					return err
				}
				return fmt.Errorf("timeout waiting for QMP socket %s", instance.Config.QMPSocket)
			case <-time.After(launcherReapGrace):
				return fmt.Errorf("timeout waiting for QMP socket %s", instance.Config.QMPSocket)
			}
		case <-pollTicker.C:
		}
	}

	// Wait for the pidfile so we don't tear down the tap before QEMU finishes
	// attaching to it (can lag under post-reboot recovery load).
	if _, err := hostprocess.WaitForPidFile(instance.ID, 3*time.Second); err != nil {
		slog.Error("Failed to read PID file", "err", err)
		return err
	}

	return nil
}

// wrapperDiagLine reports whether a stderr line is one of the launch
// wrapper's own diagnostics: setpriv prefixes every failure it reports with
// its name, and the exec-status script prefixes its pre-exec failures — an
// invalid QEMU binary, a failed marker write — with spx-launch. QEMU's
// stderr never carries either prefix, so a captured line is positive
// evidence the failure happened before QEMU ran.
func wrapperDiagLine(line string) bool {
	return strings.HasPrefix(line, "setpriv:") || strings.HasPrefix(line, "spx-launch:")
}

// launchIdentity is the launch's retained handle and the start time the
// kernel recorded for it at birth. Together they are the evidence that a
// later /proc read at that pid still describes the launch and not a
// replacement process the kernel reused the pid for.
type launchIdentity struct {
	proc       *os.Process
	startTicks uint64
}

// procStartTicks reads the kernel's start time for a pid — field 22 of
// /proc/<pid>/stat, after the comm that can contain spaces and parens; a var
// so tests can stand in for /proc.
var procStartTicks = func(pid int) (uint64, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, err
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i == -1 {
		return 0, fmt.Errorf("no comm field in /proc/%d/stat", pid)
	}
	fields := strings.Fields(s[i+1:])
	// The fields after the comm start at field 3, so field 22 is index 19.
	if len(fields) < 20 {
		return 0, fmt.Errorf("short /proc/%d/stat", pid)
	}
	return strconv.ParseUint(fields[19], 10, 64)
}

// wrapperCommNames are the comm values of the wrapper chain between setpriv
// and QEMU: setpriv itself, and the launch shell under the names its distro
// gives it. A launch frozen at one of these has not exec'd QEMU; the
// kernel truncates comm at fifteen bytes, so QEMU's own
// "qemu-system-x86_64" reads "qemu-system-x86" and never matches.
var wrapperCommNames = map[string]bool{
	"setpriv": true,
	"sh":      true,
	"bash":    true,
	"dash":    true,
}

// launchComm reads the kernel's record of the program running at a pid; a
// var so tests can stand in for /proc.
var launchComm = func(pid int) (string, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// launchStopConfirm bounds how long the stop confirmation waits: a stop
// signal is accepted, not delivered, and the confirmation is near-instant on
// a live process. A launch that has not stopped within it — already dead, or
// wedged — leaves the decision to the marker.
var launchStopConfirm = 50 * time.Millisecond

// procState reads the process state letter from /proc/<pid>/status: T for
// stopped, Z for zombie, R, S or D otherwise; a var so tests can stand in
// for /proc.
var procState = func(pid int) (string, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "State:"); ok {
			fields := strings.Fields(v)
			if len(fields) > 0 {
				return fields[0], nil
			}
		}
	}
	return "", fmt.Errorf("no State field in /proc/%d/status", pid)
}

// frozenLaunchComm stops the launch through its retained process handle,
// waits until the kernel reports it stopped, then reads what the kernel
// records at its pid and reports whether that program is still the wrapper
// chain — which means QEMU was never exec'd, whatever the exec-status marker
// written before it says.
//
// The handle is the point: a signal through a fresh FindProcess could reach
// a replacement process once the kernel reuses the pid, while a handle whose
// child the launcher already reaped reports ErrProcessDone instead of
// signalling anything. A confirmed stop keeps the child ours until the kill
// — a stopped process is not reaped by Wait, so the pid cannot be reused
// between the stop and the kill. A launch the kernel no longer records, one
// already at QEMU, or one that never confirms stopped reports false and
// leaves the decision to the marker.
func frozenLaunchComm(launch *launchIdentity) (string, bool) {
	if err := launch.proc.Signal(syscall.SIGSTOP); err != nil {
		// Reaped already, or gone: the exit status and the marker decide,
		// and no signal has reached anything but this launch.
		return "", false
	}
	// The stop is accepted; now confirm the process at this pid is still the
	// launch the stop belongs to. A child the kernel killed and reaped after
	// the stop — the OOM killer takes stopped processes — frees the pid for
	// reuse, and a name read past that would classify a replacement shell as
	// the launcher and discard a guest's pending writes on the rollback. The
	// birth start time is the identity that survives reuse: a mismatch, an
	// unreadable record, or a birth read that failed leaves the decision to
	// the marker.
	if launch.startTicks == 0 {
		return "", false
	}
	ticks, err := procStartTicks(launch.proc.Pid)
	if err != nil || ticks != launch.startTicks {
		return "", false
	}
	deadline := time.Now().Add(launchStopConfirm)
	for {
		state, err := procState(launch.proc.Pid)
		if err != nil {
			// Died before stopping: the exit status and the marker decide.
			return "", false
		}
		if state == "T" {
			break
		}
		if time.Now().After(deadline) {
			return "", false
		}
		time.Sleep(time.Millisecond)
	}
	name, err := launchComm(launch.proc.Pid)
	if err != nil {
		return "", false
	}
	return name, wrapperCommNames[name]
}

// wrapperExitError classifies a startup exit. The exec-status marker is the
// deterministic evidence: the shell between setpriv and QEMU validates the
// QEMU binary, writes the marker, then execs QEMU — every pre-exec failure
// (a setpriv rejection, an invalid binary, a failed marker write) exits a
// dedicated code before QEMU could start, so a marker absent at exit is
// positive evidence the guest never ran and the error carries
// errQEMUNotStarted for the UEFI rollback. An exit that cannot be tied to
// the wrapper — no marker configured, or one present — stays on the
// may-have-run path, preserving every pending write; the wrapper's own
// diagnostic, when the stderr drain caught it, names the cause.
func wrapperExitError(code int, diag string, wrapperNeverExeced bool) error {
	if !wrapperNeverExeced {
		return fmt.Errorf("qemu exited during startup (code=%d)", code)
	}
	if diag != "" {
		return fmt.Errorf("%w: the launch wrapper failed before QEMU exec'd (exit %d): %s", errQEMUNotStarted, code, diag)
	}
	return fmt.Errorf("%w: the launch wrapper failed before QEMU exec'd (exit %d)", errQEMUNotStarted, code)
}

// findFreePort is a var so tests can swap in a stub to reach callers' failure
// paths without depending on the OS allocator.
var findFreePort = allocateFreePort

// allocateFreePort asks the OS for an available loopback TCP port. The listener
// is closed before returning, so callers must still handle a subsequent bind
// race in the usual way.
func allocateFreePort() (string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer listener.Close()
	return listener.Addr().String(), nil
}

// appendDevHostfwdNIC adds a user-mode NIC with SSH hostfwd for dev access.
func (m *Manager) appendDevHostfwdNIC(instance *VM) {
	sshDebugAddr, err := findFreePort()
	if err != nil {
		slog.Warn("DEV_NETWORKING: failed to find free port for dev NIC", "err", err)
		return
	}
	_, sshDebugPort, err := net.SplitHostPort(sshDebugAddr)
	if err != nil {
		slog.Warn("DEV_NETWORKING: failed to parse port from address", "addr", sshDebugAddr, "err", err)
		return
	}
	bindIP := m.deps.BindHost
	if bindIP == "" || bindIP == "0.0.0.0" {
		bindIP = "127.0.0.1"
	}
	var nb strings.Builder
	fmt.Fprintf(&nb, "user,id=dev0,hostfwd=tcp:%s:%s-:22", bindIP, sshDebugPort)

	// The map is what this launch observed, so it is rebuilt rather than
	// updated: a port that bound on a previous launch but not on this one must
	// not still be advertised.
	var portMap map[int]int
	for _, guestPort := range instance.HostfwdPorts {
		fwdAddr, fwdErr := findFreePort()
		if fwdErr != nil {
			slog.Warn("DEV_NETWORKING: failed to find free port for extra hostfwd", "guestPort", guestPort, "err", fwdErr)
			continue
		}
		_, hostPort, splitErr := net.SplitHostPort(fwdAddr)
		if splitErr != nil {
			slog.Warn("DEV_NETWORKING: failed to parse extra hostfwd address", "fwdAddr", fwdAddr, "err", splitErr)
			continue
		}
		hostPortInt, convErr := strconv.Atoi(hostPort)
		if convErr != nil {
			slog.Warn("DEV_NETWORKING: failed to convert extra hostfwd port", "hostPort", hostPort, "err", convErr)
			continue
		}
		fmt.Fprintf(&nb, ",hostfwd=tcp:%s:%s-:%d", bindIP, hostPort, guestPort)
		if portMap == nil {
			portMap = make(map[int]int, len(instance.HostfwdPorts))
		}
		portMap[guestPort] = hostPortInt
		slog.Info("DEV_NETWORKING: extra hostfwd", "guestPort", guestPort, "hostPort", hostPort, "instanceId", instance.ID)
	}

	devMac := GenerateDevMAC(instance.ID)
	m.Inspect(instance, func(v *VM) {
		v.HostfwdPortMap = portMap
		v.Config.NetDevs = append(v.Config.NetDevs, NetDev{Value: nb.String()})
		v.Config.Devices = append(v.Config.Devices, NetDevice(v.Config.MachineType, "dev0", devMac, 0, 0))
	})
	slog.Info("DEV_NETWORKING: added dev NIC with SSH hostfwd",
		"bindIP", bindIP, "port", sshDebugPort, "mac", devMac, "instanceId", instance.ID)
}

// AttachQMP connects a QMP client to an already-running QEMU process and
// starts the heartbeat goroutine. Used by reconnect callers on daemon restart.
func (m *Manager) AttachQMP(instance *VM) error {
	// Reconnect path runs outside any request; not request-scoped.
	client, err := newQMPClientWithHandshake(context.Background(), instance)
	if err != nil {
		return err
	}
	instance.QMPClient = client
	go m.qmpHeartbeat(instance)
	return nil
}

const (
	// qmpDialTimeout bounds how long the QMP dial retries a transient connect
	// failure after a QEMU relaunch before giving up.
	qmpDialTimeout = 3 * time.Second
	// qmpDialRetryInterval is the backoff between QMP connect retries.
	qmpDialRetryInterval = 50 * time.Millisecond
)

// qmpSocketWaitTimeout bounds how long newQMPClientWithHandshake waits for the
// QMP socket inode to appear before dialling. Mirrors qmpDialTimeout; a test
// seam overrides it to keep dial-failure tests off the wall clock.
var qmpSocketWaitTimeout = 3 * time.Second

const (
	// qmpVFIOGreetingBase is the fixed VFIO startup overhead before RAM pinning
	// dominates (IOMMU domain setup, device realize). The RAM term is added on
	// top; the result is floored so small guests keep the proven deadline.
	qmpVFIOGreetingBase = 30 * time.Second
	// qmpVFIOGreetingPerGiB is the wait added per GiB of guest RAM: the VFIO pin
	// is synchronous and its cost grows ~linearly with RAM and host memory
	// pressure, so a flat deadline under-waits large guests and SIGKILLs a QEMU
	// that would have come up. Generous to cover a loaded host.
	qmpVFIOGreetingPerGiB = 8 * time.Second
	// qmpVFIOGreetingFloor is the minimum VFIO greeting wait. QEMU must
	// lock+DMA-map the whole guest RAM before the monitor answers, which far
	// exceeds the plain-VM default even for a small guest (a 16GB EKS GPU worker
	// takes >30s on wattle). Small guests land here.
	qmpVFIOGreetingFloor = 180 * time.Second
	// qmpGreetingCap bounds the whole wait so a mis-sized guest cannot wedge a
	// launch indefinitely. It has to clear the sum of the two floors with room
	// to spare, or it would clip a guest that has both costs before either had
	// been waited out.
	qmpGreetingCap = 900 * time.Second

	// qmpNBDGreetingTimeout is the deadline for a guest whose drives are
	// network-backed. QEMU opens every drive before its monitor answers, and a
	// cold volume open reads its state out of the object store — which is
	// slowest precisely when a node has just been lost and the store is serving
	// degraded reads. Measured at 35s with one node of three away, against a 30s
	// deadline that killed the guest five seconds short of ready and then did it
	// again on every retry.
	qmpNBDGreetingTimeout = 180 * time.Second
)

// qmpGreetingTimeout is how long QEMU may take to answer its monitor. Both
// costs it allows for exist for the same reason: QEMU does work synchronously
// before the monitor answers, and a deadline shorter than that work SIGKILLs a
// guest that would have come up.
//
// They are added, not chosen between, because a GPU guest booting from a network
// drive pays both — QEMU opens every drive over the object store and pins the
// whole of guest RAM, one after the other. Taking whichever is larger would give
// such a guest a deadline that cannot cover what it has to do, and the symptom
// would be a GPU instance that is killed on every attempt while its plain
// sibling launches, which reads as a GPU fault rather than a deadline.
//
// The VFIO term scales with RAM because the pin is synchronous and grows with
// it; the drive term does not, because opening a volume's state out of the store
// costs the same whatever the guest is.
func qmpGreetingTimeout(v *VM) time.Duration {
	deadline := qmp.DefaultGreetingTimeout
	if hasNetworkBackedDrive(v) {
		deadline = qmpNBDGreetingTimeout
	}
	if len(v.GPUAttachments) > 0 {
		memGiB := v.Config.Memory / 1024
		deadline += max(qmpVFIOGreetingBase+time.Duration(memGiB)*qmpVFIOGreetingPerGiB, qmpVFIOGreetingFloor)
	}
	return min(deadline, qmpGreetingCap)
}

// hasNetworkBackedDrive reports whether any of the guest's drives is served
// over NBD, and so has to be opened across the object store before QEMU's
// monitor answers. A host block device opens locally and does not count.
func hasNetworkBackedDrive(v *VM) bool {
	return slices.ContainsFunc(v.EBSRequests.Requests, func(req EBSRequest) bool {
		kind, _ := classifyVolumeExport(req)
		return kind == volumeExportNBD
	})
}

// removeStaleQMPSocket unlinks a leftover QMP socket inode from a prior QEMU so
// the startup probe and QMP dial cannot race a dead listener. A missing file is
// not an error.
func removeStaleQMPSocket(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// dialQMPWithRetry redials the QMP socket until the connect+greeting succeeds or
// the deadline passes. A just-relaunched QEMU can present the socket inode a beat
// before it listen()s, and a stale inode from a SIGKILLed predecessor refuses the
// first connect; a fresh QEMU also accepts the connect then resets mid-greeting
// while it initialises. A single dial then loses the race. Only transient connect
// or reset errors are retried — a decode/handshake failure from a settled QEMU
// surfaces immediately.
func dialQMPWithRetry(path string, greetingTimeout time.Duration) (*qmp.QMPClient, error) {
	deadline := time.Now().Add(qmpDialTimeout)
	for {
		client, err := qmpDial(path, greetingTimeout)
		if err == nil {
			return client, nil
		}
		if time.Now().After(deadline) || !isTransientDialError(err) {
			return nil, err
		}
		time.Sleep(qmpDialRetryInterval)
	}
}

// qmpDial is a test seam over the single QMP connect+greeting attempt, so a
// test can count how many times dialQMPWithRetry dialled.
var qmpDial = qmp.NewQMPClientWithGreetingTimeout

// isTransientDialError reports whether a QMP connect failed because the listener
// is not up yet: connection refused (bound but pre-listen, or a stale dead
// inode), the socket momentarily absent between unlink and rebind, or the peer
// tearing the connection down mid-greeting (reset/broken pipe) — a fresh QEMU
// that accepts then resets before it can service the monitor. Each clears once
// QEMU finishes initialising, so the dial is retried rather than surfaced.
func isTransientDialError(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// newQMPClientWithHandshake dials the QMP socket and runs the qmp_capabilities
// handshake. The caller is responsible for starting the heartbeat goroutine.
func newQMPClientWithHandshake(ctx context.Context, v *VM) (*qmp.QMPClient, error) {
	// QMP socket bind lags the pidfile under recovery load; wait for the
	// socket inode to exist before dialling to avoid an ENOENT race.
	if err := hostprocess.WaitForUnixSocket(v.Config.QMPSocket, qmpSocketWaitTimeout); err != nil {
		return nil, fmt.Errorf("connect QMP socket %s: %w", v.Config.QMPSocket, err)
	}
	client, err := dialQMPWithRetry(v.Config.QMPSocket, qmpGreetingTimeout(v))
	if err != nil {
		return nil, fmt.Errorf("connect QMP socket %s: %w", v.Config.QMPSocket, err)
	}
	// A VFIO guest greets before its RAM pin completes, then cannot service
	// qmp_capabilities until the pin finishes — which scales with guest RAM and
	// host memory pressure. Give the handshake the same budget as the greeting so
	// the reply is not decode-timed-out and the launch SIGKILLed mid-pin.
	if _, err := sendQMPCommandWithTimeout(ctx, client, qmp.QMPCommand{Execute: "qmp_capabilities"}, v.ID, qmpGreetingTimeout(v)); err != nil {
		_ = client.Conn.Close()
		return nil, err
	}
	slog.DebugContext(ctx, "QMP handshake complete", "instance", v.ID)
	return client, nil
}

const (
	// qmpHeartbeatInterval is the QMP query-status poll period.
	qmpHeartbeatInterval = 30 * time.Second
	// QMPMaxConsecutiveFailures is how many back-to-back query-status failures
	// mark an instance impaired and trigger a process-liveness check (90s of
	// unresponsiveness). Exported so DescribeInstanceStatus uses the same gate.
	QMPMaxConsecutiveFailures = 3
	// qmpStatusIOError is the run state QEMU reports for a VM paused by
	// werror=stop or rerror=stop.
	qmpStatusIOError = "io-error"
	// qmpMaxIOErrorResumes is how many cont attempts are made at heartbeat rate
	// before the instance is called impaired. It is a reporting threshold, not
	// a stopping one: QEMU holds the failed request for as long as the guest
	// exists, so there is always something to recover.
	qmpMaxIOErrorResumes = 10
	// qmpIOErrorLogEvery is the heartbeat count between log lines once the
	// instance is impaired. Only the logging slows: a retry costs one replayed
	// I/O, and a guest that waited minutes to find out its backend had returned
	// was paying far more for it than the retry ever saved.
	qmpIOErrorLogEvery = 10
)

// qmpHeartbeat polls query-status every qmpHeartbeatInterval. A dead process
// triggers recovery; a live but non-running QEMU remains impaired for operators.
func (m *Manager) qmpHeartbeat(instance *VM) {
	for {
		time.Sleep(qmpHeartbeatInterval)

		status := m.Status(instance)
		if status == StateStopping || status == StateStopped ||
			status == StateShuttingDown || status == StateTerminated || status == StateError {
			slog.Info("QMP heartbeat exiting - instance not running", "instance", instance.ID, "status", status)
			if instance.QMPClient != nil && instance.QMPClient.Conn != nil {
				if err := instance.QMPClient.Conn.Close(); err != nil {
					slog.Error("Failed to close QMP connection", "instance", instance.ID, "err", err)
				}
			}
			return
		}

		if !m.qmpHeartbeatPoll(instance) {
			return
		}
	}
}

// qmpHeartbeatPoll performs one status check and returns false after crash
// recovery takes ownership.
func (m *Manager) qmpHeartbeatPoll(instance *VM) bool {
	// A reboot ends and replaces this QEMU, so the socket going away and the
	// guest sitting powered off are both expected. Reboot bounds its own window.
	if instance.rebooting.Load() {
		return true
	}

	slog.Debug("QMP heartbeat", "instance", instance.ID)
	ctx := context.WithValue(context.Background(), noTraceKey{}, true)
	qmpStatus, err := queryQMPStatus(ctx, instance, qmpCommandTimeout)

	// A VM paused by werror=stop is not a failure to recover from: the guest is
	// intact and its failed request is still held, so the answer is to re-submit
	// it once the backend is back rather than to count it as unresponsive.
	if err == nil && qmpStatus.Status == qmpStatusIOError && m.Status(instance) == StateRunning {
		m.resumeAfterIOError(ctx, instance)
		return true
	}

	// A guest that powered itself off leaves QEMU paused rather than gone.
	// Nobody is rebooting this one, so close it: quit lets the process exit and
	// recovery proceed as before.
	if err == nil && qmpStatus.Status == qmpStatusShutdown &&
		m.Status(instance) == StateRunning {
		slog.InfoContext(ctx, "Guest powered itself off, ending QEMU", "instance", instance.ID)
		instance.guestPoweroff.Store(true)
		if _, quitErr := sendQMPCommand(ctx, instance.QMPClient,
			qmp.QMPCommand{Execute: "quit"}, instance.ID); quitErr != nil {
			slog.WarnContext(ctx, "QMP quit failed after guest shutdown",
				"instance", instance.ID, "err", quitErr)
		}
		return true
	}

	if err == nil && !qmpStatus.Running && m.Status(instance) == StateRunning {
		err = fmt.Errorf("QMP reported non-running status %q", qmpStatus.Status)
	}
	if err != nil {
		failures := m.recordQMPFailure(instance)
		slog.Warn("QMP heartbeat failed", "instance", instance.ID, "consecutiveFailures", failures, "err", err)
		if failures < QMPMaxConsecutiveFailures {
			return true
		}
		if !isInstanceProcessRunning(instance) {
			slog.Error("QEMU process dead and QMP unhealthy, triggering crash recovery",
				"instance", instance.ID, "consecutiveFailures", failures)
			m.HandleCrash(instance, fmt.Errorf("qmp unhealthy (%d failures), process dead: %w", failures, err))
			return false
		}
		slog.Error("QEMU process alive but QMP unhealthy", "instance", instance.ID, "consecutiveFailures", failures)
		return true
	}

	if qmpStatus.Running {
		m.recordQMPSuccess(instance)
	}
	slog.Debug("QMP status", "instance", instance.ID, "status", qmpStatus.Status, "running", qmpStatus.Running)
	return true
}

// resumeAfterIOError re-submits the held request on a VM that werror=stop
// paused. cont replays the failed I/O rather than discarding it, so a backend
// that has come back leaves the guest with nothing to notice but latency.
//
// Retries run at heartbeat rate for as long as the guest exists. After
// qmpMaxIOErrorResumes the instance is reported impaired and the log line is
// throttled, but the attempts are not: a cont costs one replayed I/O, so
// retrying a backend that is still down is nearly free, while a guest still
// paused minutes after its backend returned is an outage of our own making.
func (m *Manager) resumeAfterIOError(ctx context.Context, instance *VM) {
	// A fenced guest's disk belongs to another node, and the heartbeat may have
	// read Running just before the fence landed. Resuming it serves nobody.
	var stopped bool
	m.Inspect(instance, func(v *VM) { stopped = v.Status != StateRunning || VolumeFenced(v.Instance) })
	if stopped {
		slog.InfoContext(ctx, "Not resuming a guest that is fenced or no longer running", "instance", instance.ID)
		return
	}

	var attempt int
	m.UpdateState(instance.ID, func(v *VM) {
		v.Health.IOErrorResumes++
		attempt = v.Health.IOErrorResumes
		if attempt == 1 {
			v.Health.IOErrorSince = time.Now()
		}
		if attempt == qmpMaxIOErrorResumes {
			v.Health.ImpairedSince = time.Now()
		}
	})

	if attempt == qmpMaxIOErrorResumes {
		slog.Error("Guest still paused on I/O error; reporting impaired and slowing retries",
			"instance", instance.ID, "attempts", attempt)
	}
	// A paused guest is polled for as long as it exists, so logging every
	// attempt would bury the transition that matters in copies of itself.
	if attempt <= qmpMaxIOErrorResumes || attempt%qmpIOErrorLogEvery == 0 {
		slog.Warn("Guest paused on a backend I/O error, resuming",
			"instance", instance.ID, "attempt", attempt)
	}
	if _, err := sendQMPCommandWithTimeout(ctx, instance.QMPClient,
		qmp.QMPCommand{Execute: "cont"}, instance.ID, qmpCommandTimeout); err != nil {
		slog.Error("Failed to resume guest after I/O error", "instance", instance.ID, "err", err)
	}
}

// queryQMPStatus decodes query-status so monitor responsiveness is not
// mistaken for a running guest.
func queryQMPStatus(ctx context.Context, instance *VM, timeout time.Duration) (qmp.Status, error) {
	resp, err := sendQMPCommandWithTimeout(ctx, instance.QMPClient,
		qmp.QMPCommand{Execute: "query-status"}, instance.ID, timeout)
	if err != nil {
		return qmp.Status{}, err
	}
	var status qmp.Status
	if err := json.Unmarshal(resp.Return, &status); err != nil {
		return qmp.Status{}, fmt.Errorf("decode query-status response: %w", err)
	}
	if status.Status == "" {
		return qmp.Status{}, fmt.Errorf("decode query-status response: missing status")
	}
	return status, nil
}

// recordQMPFailure increments the consecutive QMP failure counter, stamping
// ImpairedSince when the count first reaches QMPMaxConsecutiveFailures. Returns
// the new count.
func (m *Manager) recordQMPFailure(instance *VM) int {
	var count int
	m.UpdateState(instance.ID, func(v *VM) {
		v.Health.QMPConsecutiveFailures++
		count = v.Health.QMPConsecutiveFailures
		if count == QMPMaxConsecutiveFailures {
			v.Health.ImpairedSince = time.Now()
		}
	})
	return count
}

// recordQMPSuccess clears the failure counter and impaired marker after a
// healthy poll and records the success time.
func (m *Manager) recordQMPSuccess(instance *VM) {
	m.UpdateState(instance.ID, func(v *VM) {
		v.Health.QMPConsecutiveFailures = 0
		v.Health.ImpairedSince = time.Time{}
		v.Health.LastQMPSuccess = time.Now()
		v.Health.IOErrorResumes = 0
		v.Health.IOErrorSince = time.Time{}
	})
}

// qmpCommandTimeout bounds a QMP command's response decode for a running guest.
// The handshake on a VFIO launch needs longer (the monitor greets before the RAM
// pin finishes, then stalls the qmp_capabilities reply) and passes its own value.
const qmpCommandTimeout = 30 * time.Second

// sendQMPCommand encodes cmd and decodes the response, skipping event messages.
func sendQMPCommand(ctx context.Context, q *qmp.QMPClient, cmd qmp.QMPCommand, instanceID string) (*qmp.QMPResponse, error) {
	return sendQMPCommandWithTimeout(ctx, q, cmd, instanceID, qmpCommandTimeout)
}

// sendQMPCommandWithTimeout is sendQMPCommand with an explicit response deadline,
// re-armed after each interleaved event. VFIO handshakes pass a RAM-scaled value.
func sendQMPCommandWithTimeout(ctx context.Context, q *qmp.QMPClient, cmd qmp.QMPCommand, instanceID string, timeout time.Duration) (_ *qmp.QMPResponse, err error) {
	if ctx.Value(noTraceKey{}) == nil {
		var span trace.Span
		_, span = otel.Tracer(vmTracerName).Start(ctx, "qmp "+cmd.Execute,
			trace.WithAttributes(
				attribute.String("qmp.command", cmd.Execute),
				attribute.String("instance.id", instanceID),
			))
		defer func() { endSpanWithError(span, err) }()
	}

	if q == nil || q.Encoder == nil || q.Decoder == nil {
		return nil, fmt.Errorf("QMP client is not initialized")
	}

	q.Mu.Lock()
	defer q.Mu.Unlock()

	// A prior timed-out decode leaves the shared Decoder mid-message, wedging
	// every subsequent command (a single contention spike would otherwise break
	// EBS attach/detach on this instance for the VM's lifetime). Redial first.
	if q.Dead {
		if err := reconnectQMP(q, instanceID); err != nil {
			return nil, fmt.Errorf("reconnect wedged QMP client: %w", err)
		}
	}

	if err := q.Conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, fmt.Errorf("set read deadline: %w", err)
	}
	defer func() { _ = q.Conn.SetReadDeadline(time.Time{}) }()

	if err := q.Encoder.Encode(cmd); err != nil {
		q.Dead = true
		return nil, fmt.Errorf("encode error: %w", err)
	}

	for {
		var msg map[string]any
		if err := q.Decoder.Decode(&msg); err != nil {
			// The stream position is now unknown; force a reconnect next call.
			q.Dead = true
			return nil, fmt.Errorf("decode error: %w", err)
		}
		if _, ok := msg["event"]; ok {
			slog.InfoContext(ctx, "QMP event", "event", msg["event"], "instanceId", instanceID)
			if err := q.Conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
				return nil, fmt.Errorf("set read deadline: %w", err)
			}
			continue
		}
		if errObj, ok := msg["error"].(map[string]any); ok {
			return nil, fmt.Errorf("QMP error: %s: %s", errObj["class"], errObj["desc"])
		}
		if _, ok := msg["return"]; ok {
			respBytes, err := json.Marshal(msg)
			if err != nil {
				return nil, fmt.Errorf("marshal QMP response: %w", err)
			}
			var resp qmp.QMPResponse
			if err := json.Unmarshal(respBytes, &resp); err != nil {
				return nil, fmt.Errorf("unmarshal error: %w", err)
			}
			return &resp, nil
		}
	}
}

// reconnectQMP redials a wedged QMP client's socket and re-runs the
// qmp_capabilities handshake in place, so the cached *qmp.QMPClient pointer the
// instance holds stays valid. The caller must hold q.Mu. The capabilities
// exchange runs inline rather than via sendQMPCommand because the lock is held.
func reconnectQMP(q *qmp.QMPClient, instanceID string) error {
	if q.Path == "" {
		return fmt.Errorf("QMP client has no socket path")
	}

	// QEMU's monitor is a single-client `server,nowait` listener: the old
	// connection must be closed before redialing, or it still holds the
	// only client slot and the fresh dial gets no greeting, blocking until
	// NewQMPClient's read deadline expires. dialQMPWithRetry absorbs the
	// brief post-close ECONNREFUSED window while the listener re-arms.
	if q.Conn != nil {
		_ = q.Conn.Close()
	}

	// A reconnect targets an already-running QEMU whose RAM is long pinned, so
	// the greeting returns promptly — the plain default deadline is enough.
	fresh, err := dialQMPWithRetry(q.Path, qmp.DefaultGreetingTimeout)
	if err != nil {
		return fmt.Errorf("redial QMP socket %s: %w", q.Path, err)
	}
	// QEMU starts in Negotiation mode and rejects every command until
	// qmp_capabilities completes, so run it before swapping the client in.
	if err := fresh.Conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		_ = fresh.Conn.Close()
		return fmt.Errorf("set capabilities deadline: %w", err)
	}
	if err := fresh.Encoder.Encode(qmp.QMPCommand{Execute: "qmp_capabilities"}); err != nil {
		_ = fresh.Conn.Close()
		return fmt.Errorf("encode qmp_capabilities: %w", err)
	}
	for {
		var msg map[string]any
		if err := fresh.Decoder.Decode(&msg); err != nil {
			_ = fresh.Conn.Close()
			return fmt.Errorf("decode qmp_capabilities: %w", err)
		}
		if _, ok := msg["event"]; ok {
			continue
		}
		if errObj, ok := msg["error"].(map[string]any); ok {
			_ = fresh.Conn.Close()
			return fmt.Errorf("qmp_capabilities error: %v: %v", errObj["class"], errObj["desc"])
		}
		if _, ok := msg["return"]; ok {
			break
		}
	}
	_ = fresh.Conn.SetReadDeadline(time.Time{})

	q.Conn = fresh.Conn
	q.Decoder = fresh.Decoder
	q.Encoder = fresh.Encoder
	q.Dead = false
	slog.Info("QMP client reconnected after wedged stream", "instance", instanceID, "socket", q.Path)
	return nil
}

// EBSHotPlugSlotCount is the fixed number of PCIe root ports pre-allocated for
// EBS hot-plug, matching the /dev/sd[f-p] range. Cannot grow without QEMU restart.
const EBSHotPlugSlotCount = 11

// appendSystemNetcfgFwCfg attaches an fw_cfg netcfg blob describing a multi-NIC
// BootAMI system VM's interfaces so the guest brings them up deterministically
// by MAC. The EKS control plane is the case: cloud-init on a stock Alpine guest
// cannot reliably pick the right NIC out of two, so it must be told which is
// which. The primary data ENI is marked DHCP (OVN serves it; it carries the
// default route, and bringing it up before cloud-init's network stage is what
// lets the Ec2 datasource reach IMDS — without it cloud-init brings up the mgmt
// NIC instead and falls to DataSourceNone). Every extra ENI is static when a
// prefix and gateway were resolved at launch (an RDS DB VM's customer ENI is
// the case): DHCP would depend on the OVN lease being renewed, which nothing
// does, and the NIC goes address-less an hour after boot. mgmt0 lives on
// br-mgmt with no DHCP, so its static address is delivered here too; neither
// it nor an extra ENI is ever the default route. The blob must name every NIC
// QEMU is given: the guest configures by MAC, so a NIC the blob omits is left
// down and address-less, unreachable at its own VPC IP. The blob key format
// matches daemon.buildNetcfgBlob and build/microvm/init.sh. No-op without a
// mgmt NIC, so single-NIC guests are untouched — cloud-init brings their one
// NIC up.
func (m *Manager) appendSystemNetcfgFwCfg(instance *VM) error {
	if instance.MgmtMAC == "" || instance.MgmtIP == "" {
		return nil
	}
	var b strings.Builder
	n := 0
	// Primary data ENI: DHCP (OVN-served) + default route.
	if instance.ENIMac != "" {
		fmt.Fprintf(&b, "NIC%d_MAC=%s\nNIC%d_DHCP=1\nNIC%d_DEFAULT=1\n", n, instance.ENIMac, n, n)
		n++
	}
	// Additional VPC ENIs: an RDS DB VM's customer-VPC NIC is the case. Static
	// when the launcher resolved a prefix and gateway, so it never depends on
	// the OVN lease being renewed. Falls back to DHCP for an extra ENI that
	// predates this field or whose subnet could not be resolved. None may take
	// the default route — that stays with the primary ENI, which carries the
	// IMDS path.
	for _, extra := range instance.ExtraENIs {
		if extra.ENIMac == "" {
			continue
		}
		if extra.ENICIDRPrefix > 0 && extra.Gateway != "" {
			fmt.Fprintf(&b, "NIC%d_MAC=%s\nNIC%d_CIDR=%s/%d\nNIC%d_GW=%s\nNIC%d_DEFAULT=0\n",
				n, extra.ENIMac, n, extra.ENIIP, extra.ENICIDRPrefix, n, extra.Gateway, n)
		} else {
			fmt.Fprintf(&b, "NIC%d_MAC=%s\nNIC%d_DHCP=1\nNIC%d_DEFAULT=0\n", n, extra.ENIMac, n, n)
		}
		n++
	}
	// Management NIC: static, off br-mgmt, never the default route.
	fmt.Fprintf(&b, "NIC%d_MAC=%s\nNIC%d_CIDR=%s/24\nNIC%d_DEFAULT=0\n", n, instance.MgmtMAC, n, instance.MgmtIP, n)

	path := filepath.Join(hostprocess.RuntimeDir(), fmt.Sprintf("fwcfg-%s-netcfg.tmp", instance.ID))
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		return fmt.Errorf("write system netcfg blob: %w", err)
	}
	m.Inspect(instance, func(v *VM) {
		v.Config.FwCfg = append(v.Config.FwCfg, FwCfgEntry{Name: "opt/spinifex/netcfg", File: path})
	})
	return nil
}

// ec2SMBIOSUUID derives a deterministic, "ec2"-prefixed system UUID from the
// instance ID so cloud-init's Ec2 datasource activates (stable across reboot).
func ec2SMBIOSUUID(instanceID string) string {
	sum := sha256.Sum256([]byte("ec2-smbios:" + instanceID))
	h := "ec2" + hex.EncodeToString(sum[:])[3:32]
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// buildBaseVMConfig creates a Config with base QEMU settings and two pre-allocated
// PCIe root-port pools: hotplug-ebs{1..N} for EBS (/dev/sd[f-p]) and
// hotplug-eni{1..M} for ENI hot-plug. bootMode "uefi"/"uefi-preferred" sets UseUEFI.
func buildBaseVMConfig(instanceID, instanceType, pidFile, consoleLogPath, serialSocket, architecture, bootMode string, vCPUs, memoryMiB int) Config {
	cfg := Config{
		Name:           instanceID,
		PIDFile:        pidFile,
		EnableKVM:      true,
		NoGraphic:      true,
		MachineType:    "q35",
		ConsoleLogPath: consoleLogPath,
		SerialSocket:   serialSocket,
		CPUType:        "host",
		Memory:         memoryMiB,
		CPUCount:       vCPUs,
		Architecture:   architecture,
		InstanceType:   instanceType,
		UseUEFI:        isUEFIBootMode(bootMode),

		// Present EC2-shaped DMI so stock cloud-init activates the Ec2 datasource.
		SMBIOSUUID:         ec2SMBIOSUUID(instanceID),
		SMBIOSManufacturer: "Amazon EC2",
		SMBIOSAssetTag:     "Amazon EC2",
	}

	for i := 1; i <= EBSHotPlugSlotCount; i++ {
		cfg.Devices = append(cfg.Devices, Device{
			Value: fmt.Sprintf("pcie-root-port,id=hotplug-ebs%d,chassis=%d,slot=0", i, i),
		})
	}

	eniSlots := instancetypes.HotPlugENISlotsForType(instanceType)
	for i := 1; i <= eniSlots; i++ {
		chassis := EBSHotPlugSlotCount + i
		cfg.Devices = append(cfg.Devices, Device{
			Value: fmt.Sprintf("pcie-root-port,id=hotplug-eni%d,chassis=%d,slot=0", i, chassis),
		})
	}

	return cfg
}

// initENIRequests resets the per-VM ENI slot free-list to mirror the
// hotplug-eni{1..N} root ports in buildBaseVMConfig. AttachedByENIID is
// preserved across restart; on a cold boot it starts empty.
func (m *Manager) initENIRequests(instance *VM) {
	eniSlots := instancetypes.HotPlugENISlotsForType(instance.InstanceType)
	slots := make([]int, 0, eniSlots)
	for i := 1; i <= eniSlots; i++ {
		slots = append(slots, i)
	}
	m.Inspect(instance, func(v *VM) {
		v.ENIRequests.Mu.Lock()
		defer v.ENIRequests.Mu.Unlock()
		v.ENIRequests.AvailableSlots = slots
		if v.ENIRequests.AttachedByENIID == nil {
			v.ENIRequests.AttachedByENIID = make(map[string]int)
		}
	})
}

// driveConfig is buildDrives' output: the QEMU drive/iothread/device/blockdev
// entries derived from one instance's EBS requests.
type driveConfig struct {
	Drives    []Drive
	IOThreads []IOThread
	Devices   []Device
	Blockdevs []Blockdev
}

// directBootLaunchConfig returns a launch-only copy of a clean direct-boot base
// with the mounted data volumes appended after its devices. Neither input is
// modified, so composing again from the same base never accumulates entries.
func directBootLaunchConfig(base Config, requests []EBSRequest, cpuCount int) (Config, error) {
	if !IsMicrovm(base.MachineType) {
		return Config{}, fmt.Errorf("direct-boot launch config needs a microvm base, got machine type %q", base.MachineType)
	}
	for _, r := range requests {
		if r.Boot || r.EFI {
			return Config{}, fmt.Errorf("volume %s: a direct-boot microvm takes data volumes only", r.Name)
		}
	}
	drives, err := buildDrives(slices.Clone(requests), cpuCount, base.MachineType)
	if err != nil {
		return Config{}, err
	}
	cfg := base
	cfg.Drives = slices.Clone(base.Drives)
	cfg.NetDevs = slices.Clone(base.NetDevs)
	cfg.FwCfg = slices.Clone(base.FwCfg)
	cfg.IOThreads = append(slices.Clone(base.IOThreads), drives.IOThreads...)
	cfg.Blockdevs = append(slices.Clone(base.Blockdevs), drives.Blockdevs...)
	cfg.Devices = append(slices.Clone(base.Devices), drives.Devices...)
	return cfg, nil
}

// buildDiskBootDrives is buildDrives for a guest that boots from a volume: a
// request list with no boot volume is refused, as QEMU would start with
// nothing to boot from and the guest would never come up.
func buildDiskBootDrives(requests []EBSRequest, cpuCount int, machineType string) (driveConfig, error) {
	if !slices.ContainsFunc(requests, func(r EBSRequest) bool { return r.Boot }) {
		return driveConfig{}, errors.New("no boot volume among the instance's EBS requests")
	}
	return buildDrives(requests, cpuCount, machineType)
}

// buildDrives converts EBS requests into QEMU drive/iothread/device/blockdev
// configs. Returns an error if any volume has no valid export (see
// classifyVolumeExport), or if the EBS hot-plug port pool is exhausted while
// allocating one for a data volume.
//
// The boot volume is a -blockdev node named "os" under a bootindex=1 device
// that carries werror/rerror; it is never detached, so it keeps fixed names.
// The UEFI variable store is not a volume: uefiVarsDrive adds it as pflash
// unit=1, Config.Execute adds the CODE blob (unit=0), and an EFI request is
// refused rather than attached as a data volume.
//
// Every other (data) volume is given the same named node-name/device-id/
// iothread-id shape AttachVolume's hot-plug path uses, via a -blockdev entry
// and a matching -device, instead of the old bare -drive with no id and no
// node-name. Without this a relaunched (stop/start, reboot, resize) data
// volume was undetachable: device_del/blockdev-del had nothing to address,
// so DetachVolume could never complete and the NBD socket stayed open until
// the unmount burned its full kill grace.
//
// requests is mutated in place: a data volume with no persisted HotplugPort
// (state written before hot-plug port accounting existed, or a volume
// attached at RunInstances time) gets one allocated and written back, so a
// later relaunch reuses the same port instead of reallocating it.
func buildDrives(requests []EBSRequest, cpuCount int, machineType string) (driveConfig, error) {
	var cfg driveConfig

	for i := range requests {
		v := &requests[i]
		kind, err := classifyVolumeExport(*v)
		if err != nil {
			return driveConfig{}, err
		}

		switch {
		case v.EFI:
			return driveConfig{}, fmt.Errorf("volume %s: %w", v.Name, ErrUEFIEFIVolume)

		case v.Boot:
			blockdev, err := exportBlockdev(*v, kind, bootNodeName, bootNBDBlockdev)
			if err != nil {
				return driveConfig{}, err
			}

			// The boot disk's virtqueues are spread across a pool rather than
			// all served by one host thread. A pool of 1 keeps the scalar
			// iothread= form, which is every guest below 4 vCPUs.
			pool := BlkIOThreadPoolSize(cpuCount)
			for i := range pool {
				cfg.IOThreads = append(cfg.IOThreads, IOThread{ID: BlkIOThreadID("ioth-os", i, pool)})
			}
			dev, err := BlkDeviceMapped(machineType, bootNodeName, "ioth-os", cpuCount, 1, pool)
			if err != nil {
				return driveConfig{}, fmt.Errorf("boot volume %s: %w", v.Name, err)
			}
			cfg.Blockdevs = append(cfg.Blockdevs, blockdev)
			cfg.Devices = append(cfg.Devices, dev)

		default:
			// microvm has no PCIe root ports, so its data volumes take none.
			microvm := IsMicrovm(machineType)
			// A data (non-boot) volume. Allocate a stable hot-plug
			// port when the persisted state predates port accounting, or the
			// volume was attached at RunInstances time without one;
			// freeHotplugEBSPort re-scans requests as mutated so far in this
			// loop, so two unset data volumes in one call cannot collide.
			if v.HotplugPort == 0 && !microvm {
				port := freeHotplugEBSPort(requests)
				if port == 0 {
					return driveConfig{}, fmt.Errorf("no free EBS hot-plug port for volume %s", v.Name)
				}
				v.HotplugPort = port
			}

			nodeName := VolumeNodeName(v.Name)
			iothreadID := VolumeIOThreadID(v.Name)

			blockdev, err := exportBlockdev(*v, kind, nodeName, VolumeBlockdev)
			if err != nil {
				return driveConfig{}, err
			}

			cfg.IOThreads = append(cfg.IOThreads, IOThread{ID: iothreadID})
			cfg.Blockdevs = append(cfg.Blockdevs, blockdev)
			switch {
			case IsMMIO(machineType):
				cfg.Devices = append(cfg.Devices, volumeMMIOBlkDevice(v.Name, nodeName, iothreadID))
			case microvm:
				cfg.Devices = append(cfg.Devices, volumeMicrovmPCIBlkDevice(v.Name, nodeName, iothreadID))
			default:
				cfg.Devices = append(cfg.Devices, VolumeBlkDevice(v.Name, nodeName, iothreadID, HotplugEBSBus(v.HotplugPort)))
			}
			// Deliberately no entry in cfg.Drives: the bare anonymous -drive
			// this case used to emit (no id=, no node-name=) is exactly what
			// left the volume undetachable.
		}

		if kind == volumeExportBlock {
			slog.Info("Using block device for drive", "volume", v.Name, "device", v.BlockDevice, "size_bytes", v.BlockSizeBytes)
		} else {
			slog.Info("Using NBD URI for drive", "volume", v.Name, "uri", v.NBDURI)
		}
	}

	return cfg, nil
}
