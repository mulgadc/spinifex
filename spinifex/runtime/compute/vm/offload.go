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

// OffloadSuppression carries the probed suppression property sets for the two
// emitted device models. A property an older QEMU lacks on one model stays
// suppressed on the model that has it, instead of being dropped for every
// device because one model cannot honor it. A nil OffloadSuppression — the
// policy default — emits today's devices unchanged.
type OffloadSuppression struct {
	PCI  []string // for virtio-net-pci emissions
	MMIO []string // for virtio-net-device emissions
}

// pciSet returns the suppression set for virtio-net-pci emissions, nil-safe.
func (s *OffloadSuppression) pciSet() []string {
	if s == nil {
		return nil
	}
	return s.PCI
}

// mmioSet returns the suppression set for virtio-net-device emissions,
// nil-safe.
func (s *OffloadSuppression) mmioSet() []string {
	if s == nil {
		return nil
	}
	return s.MMIO
}

// fullSuppression returns the canonical set for both models.
func fullSuppression() *OffloadSuppression {
	return &OffloadSuppression{PCI: guestOffloadSuppressionProps, MMIO: guestOffloadSuppressionProps}
}

// filterSuppressionProps returns the canonical properties the provided
// `-device <model>,help` outputs all accept, in canonical order. Outputs for
// one model across several probed QEMU binaries intersect, so a set built for
// a model works whatever arch's binary creates it.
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

// offloadSuppressionFromHelps filters per model and fails closed: help output
// that names none of the canonical properties is unrecognized, not an empty
// contract, so the second return is false and the caller keeps the full set.
func offloadSuppressionFromHelps(pciHelps, mmioHelps []string) (*OffloadSuppression, bool) {
	s := &OffloadSuppression{
		PCI:  filterSuppressionProps(pciHelps...),
		MMIO: filterSuppressionProps(mmioHelps...),
	}
	if len(s.PCI) == 0 || len(s.MMIO) == 0 {
		return fullSuppression(), false
	}
	return s, true
}

// The probe runs once per process: QEMU does not change under a running
// daemon, and the result feeds every emission site from daemon startup
// through hot-plug. guestOffloadProbe is the seam tests reseat.
var (
	guestOffloadProbeOnce sync.Once
	guestOffloadProbeSet  *OffloadSuppression
	guestOffloadProbe     = probeGuestOffloadSuppression
)

// ProbeGuestOffloadSuppression returns the per-model offload suppression sets
// the installed QEMU accepts, probed once per process and logged. A probe
// that cannot run — no QEMU binary, an exec failure, or help output that
// names none of the canonical properties — returns the full canonical set:
// an unprobed host gets the strict set rather than a silently offered
// offload.
func ProbeGuestOffloadSuppression() *OffloadSuppression {
	guestOffloadProbeOnce.Do(func() { guestOffloadProbeSet = guestOffloadProbe() })
	return guestOffloadProbeSet
}

func probeGuestOffloadSuppression() *OffloadSuppression {
	var pciHelps, mmioHelps []string
	for _, arch := range []string{"x86_64", "arm64"} {
		binary, err := resolveQEMUBinary(arch)
		if err != nil {
			continue // that arch's QEMU is not installed; the other arch decides
		}
		pci, err := exec.Command(binary, "-device", "virtio-net-pci,help").Output()
		if err != nil {
			slog.Warn("guest offload probe: QEMU device help failed; keeping the full suppression set",
				"qemu", binary, "model", "virtio-net-pci", "err", err)
			return fullSuppression()
		}
		mmio, err := exec.Command(binary, "-device", "virtio-net-device,help").Output()
		if err != nil {
			slog.Warn("guest offload probe: QEMU device help failed; keeping the full suppression set",
				"qemu", binary, "model", "virtio-net-device", "err", err)
			return fullSuppression()
		}
		pciHelps = append(pciHelps, string(pci))
		mmioHelps = append(mmioHelps, string(mmio))
	}
	if len(pciHelps) == 0 {
		slog.Warn("guest offload probe: no QEMU binary found; keeping the full suppression set")
		return fullSuppression()
	}
	s, ok := offloadSuppressionFromHelps(pciHelps, mmioHelps)
	if !ok {
		slog.Warn("guest offload probe: device help named none of the canonical properties; keeping the full suppression set")
		return s
	}
	if len(s.PCI) < len(guestOffloadSuppressionProps) || len(s.MMIO) < len(guestOffloadSuppressionProps) {
		slog.Info("guest offload probe: QEMU accepts a reduced suppression set",
			"pci", len(s.PCI), "mmio", len(s.MMIO), "canonical", len(guestOffloadSuppressionProps))
	} else {
		slog.Info("guest offload probe: QEMU accepts the full suppression set on both device models")
	}
	return s
}

// virtioNetDeviceArgs builds the QMP device_add argument map for a
// hot-plugged virtio-net NIC — the same contract NetDevice emits on the
// command line. suppression is the probed PCI offload set; every property
// lands as false, the QMP form of the CLI's prop=off.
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
