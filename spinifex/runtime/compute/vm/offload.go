package vm

import (
	"log/slog"
	"os/exec"
	"strings"
	"sync"
)

// guestOffloadSuppressionProps is the canonical SEC-021 suppression contract:
// no checksum or segmentation offload offered to the guest in either
// direction, plus the control-channel switch so a guest cannot re-enable any
// of them through the virtio control queue. The set is verified against
// `-device virtio-net-pci,help` and `-device virtio-net-device,help` — QEMU
// 8.2.2 accepts all of it on both models, and `guest_rsc_ext` already
// defaults off.
var guestOffloadSuppressionProps = []string{
	"csum", "guest_csum", "gso", "guest_tso4", "guest_tso6", "guest_ecn",
	"guest_ufo", "guest_uso4", "guest_uso6",
	"host_tso4", "host_tso6", "host_ecn", "host_ufo", "host_uso",
	"ctrl_guest_offloads",
}

// filterSuppressionProps returns the canonical properties every provided
// `-device <model>,help` output accepts, in canonical order. One suppression
// set feeds both the PCI and the MMIO emission, so a model that lacks a
// property shrinks the set for both: a device that fails to create helps
// nobody, and the stable core set still closes the common path.
func filterSuppressionProps(helpOutputs ...string) []string {
	accepted := make([]string, 0, len(guestOffloadSuppressionProps))
	for _, prop := range guestOffloadSuppressionProps {
		ok := true
		for _, out := range helpOutputs {
			if !deviceHelpAccepts(out, prop) {
				ok = false
				break
			}
		}
		if ok {
			accepted = append(accepted, prop)
		}
	}
	return accepted
}

// deviceHelpAccepts reports whether a -device help output declares the
// property. Help lines look like `  csum=<bool>            - on/off (default: true)`.
func deviceHelpAccepts(help, prop string) bool {
	for _, line := range strings.Split(help, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), prop+"=") {
			return true
		}
	}
	return false
}

// The probe runs once per process: QEMU does not change under a running
// daemon, and the result feeds every emission site from daemon startup
// through hot-plug. guestOffloadProbe is the seam tests reseat.
var (
	guestOffloadProbeOnce sync.Once
	guestOffloadProbeSet  []string
	guestOffloadProbe     = probeGuestOffloadSuppression
)

// ProbeGuestOffloadSuppression returns the offload property set the installed
// QEMU accepts on both emitted device models, probed once per process and
// logged. A probe that cannot run — no QEMU binary, or an exec failure —
// returns the full canonical set: an unprobed host gets the strict set rather
// than a silently offered offload.
func ProbeGuestOffloadSuppression() []string {
	guestOffloadProbeOnce.Do(func() { guestOffloadProbeSet = guestOffloadProbe() })
	return guestOffloadProbeSet
}

func probeGuestOffloadSuppression() []string {
	var helps []string
	for _, arch := range []string{"x86_64", "arm64"} {
		binary, err := resolveQEMUBinary(arch)
		if err != nil {
			continue // that arch's QEMU is not installed; the other arch decides
		}
		for _, model := range []string{"virtio-net-pci", "virtio-net-device"} {
			out, err := exec.Command(binary, "-device", model+",help").Output()
			if err != nil {
				slog.Warn("guest offload probe: QEMU device help failed; keeping the full suppression set",
					"qemu", binary, "model", model, "err", err)
				return guestOffloadSuppressionProps
			}
			helps = append(helps, string(out))
		}
	}
	if len(helps) == 0 {
		slog.Warn("guest offload probe: no QEMU binary found; keeping the full suppression set")
		return guestOffloadSuppressionProps
	}
	set := filterSuppressionProps(helps...)
	if len(set) < len(guestOffloadSuppressionProps) {
		slog.Info("guest offload probe: QEMU accepts a reduced suppression set",
			"accepted", len(set), "canonical", len(guestOffloadSuppressionProps))
	} else {
		slog.Info("guest offload probe: QEMU accepts the full suppression set",
			"properties", len(set))
	}
	return set
}

// virtioNetDeviceArgs builds the QMP device_add argument map for a
// hot-plugged virtio-net NIC — the same contract NetDevice emits on the
// command line. suppression is the probed offload set; every property lands
// as false, the QMP form of the CLI's prop=off.
func virtioNetDeviceArgs(deviceID, busID, netdevID, mac string, queues int, suppression []string) map[string]any {
	args := map[string]any{
		"driver": "virtio-net-pci",
		"id":     deviceID,
		"bus":    busID,
		"netdev": netdevID,
		"mac":    mac,
	}
	if queues > 1 {
		args["mq"] = true
		args["vectors"] = 2*queues + 2
	}
	for _, prop := range suppression {
		args[prop] = false
	}
	return args
}
