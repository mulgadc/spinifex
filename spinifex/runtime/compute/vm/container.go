package vm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instancetypes"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/guestctr"
	hostcommand "github.com/mulgadc/spinifex/spinifex/runtime/host/command"
	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
)

// GuestCtlPath is the root-owned helper the daemon may run with sudo to
// control a container guest's systemd unit.
const GuestCtlPath = "/usr/local/lib/spinifex/spx-guest-ctl"

const (
	containerStopTimeout  = 90 * time.Second
	containerPollInterval = 2 * time.Second
	containerStartTimeout = 60 * time.Second
	// Exit codes of runc when the guest's init is killed by the kernel after
	// reboot(2) in its PID namespace: SIGHUP for restart, SIGINT for power-off.
	containerExitReboot   = 128 + 1
	containerExitPoweroff = 128 + 2
)

// guestUnit is what spx-guest-ctl show reports for a guest unit.
type guestUnit struct {
	ActiveState    string
	ExecMainStatus int
	MainPID        int
}

func (u guestUnit) active() bool {
	return u.ActiveState == "active" || u.ActiveState == "activating" || u.ActiveState == "reloading"
}

// runGuestCtl runs one spx-guest-ctl verb. A test seam.
var runGuestCtl = func(ctx context.Context, verb, id string) (string, error) {
	out, err := hostcommand.SudoCommandContext(ctx, GuestCtlPath, verb, id).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("spx-guest-ctl %s %s: %w: %s", verb, id, err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func isContainer(v *VM) bool { return instancetypes.IsContainerTypeName(v.InstanceType) }

// IsContainer reports whether v runs as a system container under runc.
func IsContainer(v *VM) bool { return isContainer(v) }

func showGuestUnit(ctx context.Context, id string) (guestUnit, error) {
	out, err := runGuestCtl(ctx, "show", id)
	if err != nil {
		return guestUnit{}, err
	}
	var u guestUnit
	for line := range strings.SplitSeq(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "ActiveState":
			u.ActiveState = v
		case "ExecMainStatus":
			u.ExecMainStatus, _ = strconv.Atoi(v)
		case "MainPID":
			u.MainPID, _ = strconv.Atoi(v)
		}
	}
	if u.ActiveState == "" {
		return guestUnit{}, fmt.Errorf("spx-guest-ctl show %s: no ActiveState in %q", id, out)
	}
	return u, nil
}

// containerActive reports whether the guest unit runs. An unreadable unit is
// reported as running, so no caller relaunches a guest that may still be up.
func containerActive(id string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	u, err := showGuestUnit(ctx, id)
	if err != nil {
		slog.Warn("Cannot read container guest unit, treating it as running", "instanceId", id, "err", err)
		return true
	}
	return u.active()
}

// launchContainer is launch for a container guest: mount the volumes, plumb
// the veth, write the parameters, start the unit, and report running.
func (m *Manager) launchContainer(ctx context.Context, instance *VM) error {
	m.Inspect(instance, func(v *VM) {
		if v.Instance != nil {
			v.Instance.StateReason = nil
			v.Instance.StateTransitionReason = nil
		}
	})
	if containerActive(instance.ID) {
		return errors.New("instance is already running")
	}
	if err := containerShapeAllowed(instance); err != nil {
		return err
	}
	if err := m.initContainerENISlots(instance); err != nil {
		return err
	}
	m.dropDetachingVolumes(instance)
	if err := m.deps.VolumeMounter.Mount(ctx, instance); err != nil {
		slog.ErrorContext(ctx, "Failed to mount volumes", "err", err)
		return err
	}
	if !m.launchStillValid(instance) {
		return nil
	}
	if err := m.markAttachedVolumesInUse(instance); err != nil {
		if unmountErr := m.unmountVolumes(ctx, instance); unmountErr != nil {
			return errors.Join(fmt.Errorf("persist attached volume state: %w", err),
				fmt.Errorf("rollback mounted volumes: %w", unmountErr))
		}
		return fmt.Errorf("persist attached volume state: %w", err)
	}
	if err := m.startContainer(ctx, instance); err != nil {
		slog.ErrorContext(ctx, "Failed to start container guest", "instanceId", instance.ID, "err", err)
		m.stopContainerUnit(instance)
		m.cleanupVPCTaps(instance)
		if unmountErr := m.unmountVolumes(ctx, instance); unmountErr != nil {
			return errors.Join(err, fmt.Errorf("rollback mounted volumes: %w", unmountErr))
		}
		return err
	}
	m.Insert(instance)
	if !m.launchStillValid(instance) {
		return nil
	}
	m.Inspect(instance, func(v *VM) { v.FirstLaunch = false })
	if m.deps.TransitionState != nil {
		if err := m.deps.TransitionState(instance, StateRunning); err != nil {
			slog.ErrorContext(ctx, "Failed to transition instance to running", "instanceId", instance.ID, "err", err)
			return err
		}
	}
	if m.deps.Hooks.OnInstanceUp != nil {
		if err := m.deps.Hooks.OnInstanceUp(instance); err != nil {
			slog.ErrorContext(ctx, "OnInstanceUp hook reported error during launch", "instance", instance.ID, "err", err)
		}
	}
	return nil
}

// containerShapeAllowed refuses what a container guest cannot have yet: more
// than one network interface, or a volume other than its root volume.
func containerShapeAllowed(instance *VM) error {
	if instance.ENIId == "" {
		return errors.New("a container guest needs a VPC network interface")
	}
	if len(instance.ExtraENIs) > 0 {
		return errors.New("a container guest supports one network interface only")
	}
	instance.EBSRequests.Mu.Lock()
	defer instance.EBSRequests.Mu.Unlock()
	for _, r := range instance.EBSRequests.Requests {
		if !r.Boot && !r.EFI && !r.Detaching {
			return fmt.Errorf("a container guest supports its root volume only, not %s", r.Name)
		}
	}
	return nil
}

// bootNBDSocket returns the file name of the root volume's NBD socket, which
// must be in the directory the root-run steps accept.
func bootNBDSocket(instance *VM) (string, error) {
	instance.EBSRequests.Mu.Lock()
	defer instance.EBSRequests.Mu.Unlock()
	for _, r := range instance.EBSRequests.Requests {
		if !r.Boot {
			continue
		}
		u, err := url.Parse(r.NBDURI)
		if err != nil || u.Scheme != "nbd+unix" {
			return "", fmt.Errorf("root volume %s is not a Unix-socket NBD export (%q)", r.Name, r.NBDURI)
		}
		sock := u.Query().Get("socket")
		if filepath.Dir(sock) != guestctr.NBDSocketDir {
			return "", fmt.Errorf("root volume socket %q is not in %s", sock, guestctr.NBDSocketDir)
		}
		return filepath.Base(sock), nil
	}
	return "", errors.New("instance has no root volume")
}

// startContainer plumbs the guest's network and starts its unit.
func (m *Manager) startContainer(ctx context.Context, instance *VM) error {
	sock, err := bootNBDSocket(instance)
	if err != nil {
		return err
	}
	if err := m.plumbContainerNetwork(instance); err != nil {
		return err
	}
	p, err := m.containerParams(instance, sock)
	if err != nil {
		return err
	}
	if err := guestctr.WriteParams(hostprocess.RuntimeDir(), p); err != nil {
		return fmt.Errorf("write guest params: %w", err)
	}
	// spx guest run writes the console here, where QEMU writes its own.
	consoleLog := filepath.Join(hostprocess.RuntimeDir(), fmt.Sprintf("console-%s.log", instance.ID))
	m.Inspect(instance, func(v *VM) { v.Config.ConsoleLogPath = consoleLog })
	return m.startContainerUnit(ctx, instance)
}

func (m *Manager) plumbContainerNetwork(instance *VM) error {
	plumber, ok := m.deps.NetworkPlumber.(VethPlumber)
	if !ok {
		return errors.New("network plumber cannot create a veth pair")
	}
	if err := m.deps.NetworkPlumber.EnsureIMDSDatapathBridge(); err != nil {
		return fmt.Errorf("ensure IMDS bridge: %w", err)
	}
	spec := IMDSPrimaryTapSpec(instance.ENIId, 1, m.deps.GuestMTU)
	if err := plumber.SetupVeth(spec, guestctr.VethPeerName(instance.ID)); err != nil {
		return fmt.Errorf("setup veth: %w", err)
	}
	slog.Info("VPC veth configured", "veth", spec.Name, "bridge", spec.Bridge, "eni", instance.ENIId, "mac", instance.ENIMac)
	return m.attachPrimaryIMDSDatapath(instance)
}

func (m *Manager) containerParams(instance *VM, sock string) (guestctr.Params, error) {
	if m.deps.InstanceTypes == nil {
		return guestctr.Params{}, errors.New("InstanceTypeResolver not wired")
	}
	spec, ok := m.deps.InstanceTypes.Resolve(instance.InstanceType)
	if !ok {
		return guestctr.Params{}, fmt.Errorf("instance type %s not found", instance.InstanceType)
	}
	mtu := m.deps.GuestMTU
	if mtu == 0 {
		mtu = 1500
	}
	return guestctr.Params{
		InstanceID:  instance.ID,
		CPUs:        m.pickContainerCPUs(instance.ID, spec.VCPUs),
		MemoryBytes: int64(spec.MemoryMiB) << 20,
		UIDBase:     guestctr.UIDBaseFor(instance.ID),
		Hostname:    containerHostname(instance),
		NBDSocket:   sock,
		VethPeer:    guestctr.VethPeerName(instance.ID),
		MAC:         strings.ToLower(instance.ENIMac),
		MTU:         mtu,
		SMBIOSUUID:  ec2SMBIOSUUID(instance.ID),
	}, nil
}

// containerHostname is the EC2 resource name ip-a-b-c-d, so the guest has its
// final name before cloud-init sets it from IMDS.
func containerHostname(instance *VM) string {
	if instance.Instance != nil {
		if ip := aws.StringValue(instance.Instance.PrivateIpAddress); ip != "" {
			return "ip-" + strings.ReplaceAll(ip, ".", "-")
		}
	}
	return strings.TrimPrefix(instance.ID, "i-")
}

// pickContainerCPUs gives the guest n CPUs, highest first, that no other
// container guest on this node holds. When too few are free, CPUs are shared.
func (m *Manager) pickContainerCPUs(id string, n int) []int {
	host := runtime.NumCPU()
	n = max(1, min(n, host))
	used := map[int]bool{}
	for _, v := range m.Snapshot() {
		if v.ID == id || !isContainer(v) {
			continue
		}
		p, err := guestctr.ReadParams(guestctr.ParamsPath(hostprocess.RuntimeDir(), v.ID), v.ID, host)
		if err != nil {
			continue
		}
		for _, c := range p.CPUs {
			used[c] = true
		}
	}
	var cpus []int
	for c := host - 1; c >= 0 && len(cpus) < n; c-- {
		if !used[c] {
			cpus = append(cpus, c)
		}
	}
	for c := host - 1; c >= 0 && len(cpus) < n; c-- {
		if !slices.Contains(cpus, c) {
			cpus = append(cpus, c)
		}
	}
	slices.Sort(cpus)
	return cpus
}

// startContainerUnit starts the unit, waits for it to run, records its main
// PID as the guest PID file, and watches it.
func (m *Manager) startContainerUnit(ctx context.Context, instance *VM) error {
	startCtx, cancel := context.WithTimeout(ctx, containerStartTimeout)
	defer cancel()
	if _, err := runGuestCtl(startCtx, "start", instance.ID); err != nil {
		return err
	}
	u, err := showGuestUnit(startCtx, instance.ID)
	if err != nil {
		return err
	}
	if u.ActiveState != "active" || u.MainPID <= 0 {
		return fmt.Errorf("guest unit is %s after start (exit status %d)", u.ActiveState, u.ExecMainStatus)
	}
	if err := writeGuestPid(instance.ID, u.MainPID); err != nil {
		return err
	}
	m.watchContainer(instance, u.MainPID)
	slog.Info("Container guest started", "instanceId", instance.ID, "pid", u.MainPID)
	return nil
}

func writeGuestPid(id string, pid int) error {
	path, err := hostprocess.GuestPidFile(id)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strconv.Itoa(pid)), 0o640) //nolint:gosec // same mode as the QEMU pidfile
}

// watchContainer polls the unit until it stops. A stop the daemon asked for
// moves the PID file first, so the watcher sees it and leaves the exit alone.
func (m *Manager) watchContainer(instance *VM, pid int) {
	instance.qemuPID.Store(int64(pid))
	interval := m.deps.ContainerPollInterval
	if interval <= 0 {
		interval = containerPollInterval
	}
	m.goroutineWg.Go(func() {
		for {
			time.Sleep(interval)
			if instance.qemuPID.Load() != int64(pid) {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			u, err := showGuestUnit(ctx, instance.ID)
			cancel()
			if err != nil || u.active() {
				continue
			}
			m.handleContainerExit(instance, pid, u.ExecMainStatus)
			return
		}
	})
}

func (m *Manager) handleContainerExit(instance *VM, pid, status int) {
	instance.relaunchMu.Lock()
	current := instance.qemuPID.CompareAndSwap(int64(pid), 0)
	instance.relaunchMu.Unlock()
	if !current {
		return
	}
	_ = hostprocess.RemoveGuestPid(instance.ID)
	switch status {
	case containerExitPoweroff:
		slog.Info("Container guest powered itself off, stopping instance", "instance", instance.ID)
		m.UpdateState(instance.ID, func(v *VM) { v.DesiredState = DesiredStopped })
		if err := m.Stop(instance.ID); err != nil {
			slog.Error("Stop after guest poweroff failed", "instance", instance.ID, "err", err)
		}
	case containerExitReboot:
		slog.Info("Container guest rebooted itself, starting it again", "instance", instance.ID)
		if err := m.relaunchContainer(context.Background(), instance); err != nil {
			slog.Error("Container guest restart failed", "instance", instance.ID, "err", err)
			m.HandleCrash(instance, err)
		}
	default:
		err := fmt.Errorf("container guest exited with status %d", status)
		if m.deps.CrashHandler != nil {
			m.deps.CrashHandler(instance, err)
		}
	}
}

// relaunchContainer starts a fresh unit on the same mounted volumes. The old
// unit's cleanup removed the guest's network namespace and its veth.
func (m *Manager) relaunchContainer(ctx context.Context, instance *VM) error {
	instance.relaunchMu.Lock()
	defer instance.relaunchMu.Unlock()
	if status := m.Status(instance); status != StateRunning {
		return fmt.Errorf("%w: restart of %s interrupted in state %s", ErrInvalidTransition, instance.ID, status)
	}
	m.stopContainerUnit(instance)
	return m.startContainer(ctx, instance)
}

// stopContainerUnit stops the unit, which powers the guest down and runs its
// cleanup. The watcher is retired first so the exit is not taken as the guest's.
func (m *Manager) stopContainerUnit(instance *VM) {
	instance.qemuPID.Store(0)
	ctx, cancel := context.WithTimeout(context.Background(), containerStopTimeout+30*time.Second)
	defer cancel()
	if _, err := runGuestCtl(ctx, "stop", instance.ID); err != nil {
		slog.Warn("Container guest did not stop cleanly, killing it", "instanceId", instance.ID, "err", err)
		killCtx, killCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer killCancel()
		if _, err := runGuestCtl(killCtx, "kill", instance.ID); err != nil {
			slog.Error("Failed to kill container guest", "instanceId", instance.ID, "err", err)
			return
		}
	}
	_ = hostprocess.RemoveGuestPid(instance.ID)
	removeGuestParams(instance.ID)
}

// removeGuestParams removes the parameter file of a stopped guest, which
// marks the instance as a container guest to the console log reaper.
func removeGuestParams(id string) {
	dir := filepath.Dir(guestctr.ParamsPath(hostprocess.RuntimeDir(), id))
	if err := os.RemoveAll(dir); err != nil {
		slog.Warn("Failed to remove container guest params", "instanceId", id, "err", err)
	}
}

// killContainer ends the guest without a powerdown and reports whether its
// unit is proven stopped.
func killContainer(ctx context.Context, instance *VM) bool {
	instance.qemuPID.Store(0)
	if _, err := runGuestCtl(ctx, "kill", instance.ID); err != nil {
		slog.Error("Failed to kill container guest", "instanceId", instance.ID, "err", err)
		return false
	}
	u, err := showGuestUnit(ctx, instance.ID)
	if err != nil || u.active() {
		return false
	}
	_ = hostprocess.RemoveGuestPid(instance.ID)
	removeGuestParams(instance.ID)
	return true
}

// adoptContainer watches the running unit of a guest found after a restart.
func (m *Manager) adoptContainer(instance *VM) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	u, err := showGuestUnit(ctx, instance.ID)
	if err != nil {
		return fmt.Errorf("read container guest unit: %w", err)
	}
	if u.ActiveState != "active" || u.MainPID <= 0 {
		return fmt.Errorf("container guest unit is %s", u.ActiveState)
	}
	if err := writeGuestPid(instance.ID, u.MainPID); err != nil {
		return err
	}
	m.watchContainer(instance, u.MainPID)
	return nil
}
