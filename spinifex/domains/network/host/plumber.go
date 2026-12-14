package host

import (
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	hostcommand "github.com/mulgadc/spinifex/spinifex/runtime/host/command"
)

// OVSPlumber implements vm.NetworkPlumber using system commands
// (ip, ovs-vsctl); tests use a mock satisfying the same interface.
type OVSPlumber struct{}

var _ vm.NetworkPlumber = (*OVSPlumber)(nil)
var _ vm.EndpointDemuxer = (*OVSPlumber)(nil)
var _ vm.VethPlumber = (*OVSPlumber)(nil)

// NewOVSPlumber returns the default plumber wired to hostcommand.SudoCommand.
func NewOVSPlumber() *OVSPlumber { return &OVSPlumber{} }

// deleteTapLink removes a tap by name. `ip link del` rather than `ip tuntap
// del`: the latter re-opens the device with TUNSETIFF and fails with EINVAL on
// a multi_queue tap unless the caller repeats the exact creation flags, which
// a delete-by-name path does not know. RTM_DELLINK is flag-agnostic.
func deleteTapLink(name string) *exec.Cmd {
	return hostcommand.SudoCommand("ip", "link", "del", "dev", name)
}

// SetupTap creates the kernel tap, brings it up, and attaches it to spec.Bridge.
// Pre-create del-port is unconditional: OVS conf.db survives reboot but kernel
// taps don't, and --may-exist would silently keep stale external_ids.
func (p *OVSPlumber) SetupTap(spec vm.TapSpec) error {
	removeStaleLink(spec)

	// Non-root daemon: QEMU inherits the uid without CAP_NET_ADMIN, so the tap
	// must be owned by the calling euid (kernel TUNSETIFF check). Use numeric
	// uid/gid to avoid NSS lookup failures in hardened systemd units.
	addArgs := []string{"tuntap", "add", "dev", spec.Name, "mode", "tap"}
	// multi_queue must be set at creation: QEMU opens the tap once per queue
	// and each TUNSETIFF has to carry IFF_MULTI_QUEUE, which a single-queue
	// tap rejects. The flag is inert for a netdev that asks for one queue.
	if spec.Queues > 1 {
		addArgs = append(addArgs, "multi_queue")
	}
	if uid := os.Geteuid(); uid != 0 {
		addArgs = append(addArgs, "user", strconv.Itoa(uid), "group", strconv.Itoa(os.Getegid()))
	}
	if out, err := hostcommand.SudoCommand("ip", addArgs...).CombinedOutput(); err != nil {
		return fmt.Errorf("create tap %s: %s: %w", spec.Name, strings.TrimSpace(string(out)), err)
	}
	return bringUpAndAttach(spec)
}

// SetupVeth creates a veth pair whose host end takes spec.Name and joins
// spec.Bridge as a tap would. The peer stays in the host namespace until the
// guest runtime moves it into the guest's network namespace.
func (p *OVSPlumber) SetupVeth(spec vm.TapSpec, peer string) error {
	removeStaleLink(spec)
	if _, err := os.Stat("/sys/class/net/" + peer); err == nil {
		if err := deleteTapLink(peer).Run(); err != nil {
			slog.Warn("Pre-create veth peer del failed (continuing)", "peer", peer, "err", err)
		}
	}
	if out, err := hostcommand.SudoCommand("ip", "link", "add", spec.Name, "type", "veth", "peer", "name", peer).CombinedOutput(); err != nil {
		return fmt.Errorf("create veth %s: %s: %w", spec.Name, strings.TrimSpace(string(out)), err)
	}
	return bringUpAndAttach(spec)
}

// SetupVethInNetns makes the peer in the namespace at netnsPath in the same
// call, so no setns is needed, which the daemon's seccomp filter refuses.
func (p *OVSPlumber) SetupVethInNetns(spec vm.TapSpec, peer, netnsPath, peerMAC string) error {
	removeStaleLink(spec)
	args := []string{"link", "add", spec.Name, "type", "veth", "peer", "name", peer, "address", peerMAC}
	if spec.MTU > 0 {
		args = append(args, "mtu", strconv.Itoa(spec.MTU))
	}
	args = append(args, "netns", netnsPath)
	if out, err := hostcommand.SudoCommand("ip", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("create veth %s with peer in %s: %s: %w", spec.Name, netnsPath, strings.TrimSpace(string(out)), err)
	}
	return bringUpAndAttach(spec)
}

// removeStaleLink drops a port and link left by an earlier launch. OVS
// conf.db survives reboot but kernel links don't, and --may-exist would keep
// stale external_ids.
func removeStaleLink(spec vm.TapSpec) {
	// No bridge argument: a port left on another bridge, such as br-int before a
	// hot ENI moved to br-imds, must also go, or add-port fails.
	if err := hostcommand.SudoCommand("ovs-vsctl", "--if-exists", "del-port", spec.Name).Run(); err != nil {
		slog.Warn("Pre-create del-port failed (continuing)", "tap", spec.Name, "bridge", spec.Bridge, "err", err)
	}
	if _, err := os.Stat("/sys/class/net/" + spec.Name); err == nil {
		if err := deleteTapLink(spec.Name).Run(); err != nil {
			slog.Warn("Pre-create tap del failed (continuing)", "tap", spec.Name, "err", err)
		}
	}
}

// bringUpAndAttach brings the host link up and adds it to spec.Bridge,
// deleting the link if either step fails.
func bringUpAndAttach(spec vm.TapSpec) error {
	// MTU is set in the same call as bring-up so a fabric that cannot carry the
	// requested size fails the launch here, rather than leaving the tap at 1500
	// while the guest believes it has more and blackholes every large frame.
	upArgs := []string{"link", "set", spec.Name, "up"}
	if spec.MTU > 0 {
		upArgs = append(upArgs, "mtu", strconv.Itoa(spec.MTU))
	}
	if out, err := hostcommand.SudoCommand("ip", upArgs...).CombinedOutput(); err != nil {
		if cleanErr := deleteTapLink(spec.Name).Run(); cleanErr != nil {
			slog.Warn("Failed to clean up tap after bring-up failure", "tap", spec.Name, "err", cleanErr)
		}
		return fmt.Errorf("bring up tap %s: %s: %w", spec.Name, strings.TrimSpace(string(out)), err)
	}

	addPortArgs := []string{"add-port", spec.Bridge, spec.Name}
	if len(spec.ExternalIDs) > 0 {
		addPortArgs = append(addPortArgs, "--", "set", "Interface", spec.Name)
		// Sort keys for deterministic command construction (test assertions, log readability).
		keys := slices.Sorted(maps.Keys(spec.ExternalIDs))
		for _, k := range keys {
			addPortArgs = append(addPortArgs, fmt.Sprintf("external_ids:%s=%s", k, spec.ExternalIDs[k]))
		}
	}
	if out, err := hostcommand.SudoCommand("ovs-vsctl", addPortArgs...).CombinedOutput(); err != nil {
		if cleanErr := deleteTapLink(spec.Name).Run(); cleanErr != nil {
			slog.Warn("Failed to clean up tap after OVS failure", "tap", spec.Name, "err", cleanErr)
		}
		return fmt.Errorf("add tap %s to %s: %s: %w", spec.Name, spec.Bridge, strings.TrimSpace(string(out)), err)
	}

	slog.Info("Tap plumbing complete", "tap", spec.Name, "bridge", spec.Bridge, "external_ids", spec.ExternalIDs)
	return nil
}

// CleanupTap removes the named tap from OVS (any bridge) and the kernel.
// Idempotent: callers may invoke for an instance that never reached SetupTap
// (e.g. terminate that races mid-launch).
func (p *OVSPlumber) CleanupTap(name string) error {
	if out, err := hostcommand.SudoCommand("ovs-vsctl", "--if-exists", "del-port", name).CombinedOutput(); err != nil {
		slog.Warn("Failed to remove tap from OVS", "tap", name, "err", err, "out", strings.TrimSpace(string(out)))
	}

	if _, err := os.Stat("/sys/class/net/" + name); os.IsNotExist(err) {
		slog.Info("Tap already absent", "tap", name)
		return nil
	}

	if out, err := deleteTapLink(name).CombinedOutput(); err != nil {
		return fmt.Errorf("delete tap %s: %s: %w", name, strings.TrimSpace(string(out)), err)
	}

	slog.Info("Tap cleanup complete", "tap", name)
	return nil
}
