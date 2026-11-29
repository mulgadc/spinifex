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

// ModelSets is one QEMU binary's suppression property sets for the two
// emitted device models.
type ModelSets struct {
	PCI  []string // for virtio-net-pci emissions
	MMIO []string // for virtio-net-device emissions
}

// OffloadSuppression carries the probed suppression sets per installed QEMU
// binary: the set used at emission is the one probed from the binary that
// will actually create the NIC, so a property an older binary lacks weakens
// only that binary's guests, never a newer binary's. A nil OffloadSuppression
// — the policy default — emits today's devices unchanged.
type OffloadSuppression struct {
	byArch map[string]ModelSets
}

// forArch returns the per-model suppression sets for the QEMU binary that
// resolves for this architecture. An architecture whose binary was not
// probed — absent, or appearing after the probe — gets the full canonical
// set: fail closed rather than emit offload-capable devices unverified.
func (s *OffloadSuppression) forArch(arch string) ModelSets {
	if s != nil {
		if sets, ok := s.byArch[arch]; ok {
			return sets
		}
	}
	return ModelSets{PCI: guestOffloadSuppressionProps, MMIO: guestOffloadSuppressionProps}
}

// NewOffloadSuppression builds a suppression from per-arch per-model sets.
// The daemon uses the probed form; this constructor exists for callers that
// assemble sets directly, such as tests.
func NewOffloadSuppression(byArch map[string]ModelSets) *OffloadSuppression {
	return &OffloadSuppression{byArch: byArch}
}

// fullModelSets returns the canonical contract for both device models.
func fullModelSets() ModelSets {
	return ModelSets{PCI: guestOffloadSuppressionProps, MMIO: guestOffloadSuppressionProps}
}

// filterSuppressionProps returns the canonical properties a `-device
// <model>,help` output accepts, in canonical order.
func filterSuppressionProps(help string) []string {
	accepted := make([]string, 0, len(guestOffloadSuppressionProps))
	for _, prop := range guestOffloadSuppressionProps {
		if deviceHelpAccepts(help, prop) {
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

// offloadSuppressionFromHelps filters one binary's help outputs per model and
// fails closed: help output that names none of the canonical properties is
// unrecognized, not an empty contract, so the second return is false and the
// caller keeps the full set for that binary.
func offloadSuppressionFromHelps(pciHelp, mmioHelp string) (ModelSets, bool) {
	sets := ModelSets{
		PCI:  filterSuppressionProps(pciHelp),
		MMIO: filterSuppressionProps(mmioHelp),
	}
	if len(sets.PCI) == 0 || len(sets.MMIO) == 0 {
		return fullModelSets(), false
	}
	return sets, true
}

// The probe runs once per process: QEMU does not change under a running
// daemon, and the result feeds every emission site from daemon startup
// through hot-plug. guestOffloadProbe is the seam tests reseat.
var (
	guestOffloadProbeOnce sync.Once
	guestOffloadProbeSet  *OffloadSuppression
	guestOffloadProbe     = probeGuestOffloadSuppression
)

// ProbeGuestOffloadSuppression returns the per-binary, per-model offload
// suppression sets the installed QEMU binaries accept, probed once per
// process and logged. A probe that cannot run — no QEMU binary, an exec
// failure, or help output that names none of the canonical properties —
// keeps the full canonical set for that binary: an unprobed host gets the
// strict set rather than a silently offered offload.
func ProbeGuestOffloadSuppression() *OffloadSuppression {
	guestOffloadProbeOnce.Do(func() { guestOffloadProbeSet = guestOffloadProbe() })
	return guestOffloadProbeSet
}

func probeGuestOffloadSuppression() *OffloadSuppression {
	s := &OffloadSuppression{byArch: map[string]ModelSets{}}
	for _, arch := range []string{"x86_64", "arm64"} {
		binary, err := resolveQEMUBinary(arch)
		if err != nil {
			continue // that arch's QEMU is not installed; its guests get the full set
		}
		pci, err := exec.Command(binary, "-device", "virtio-net-pci,help").Output()
		if err != nil {
			slog.Warn("guest offload probe: QEMU device help failed; keeping the full suppression set for this binary",
				"qemu", binary, "model", "virtio-net-pci", "err", err)
			continue
		}
		mmio, err := exec.Command(binary, "-device", "virtio-net-device,help").Output()
		if err != nil {
			slog.Warn("guest offload probe: QEMU device help failed; keeping the full suppression set for this binary",
				"qemu", binary, "model", "virtio-net-device", "err", err)
			continue
		}
		sets, ok := offloadSuppressionFromHelps(string(pci), string(mmio))
		if !ok {
			slog.Warn("guest offload probe: device help named none of the canonical properties; keeping the full suppression set for this binary",
				"qemu", binary)
			s.byArch[arch] = sets
			continue
		}
		if len(sets.PCI) < len(guestOffloadSuppressionProps) || len(sets.MMIO) < len(guestOffloadSuppressionProps) {
			slog.Info("guest offload probe: QEMU accepts a reduced suppression set",
				"qemu", binary, "pci", len(sets.PCI), "mmio", len(sets.MMIO),
				"canonical", len(guestOffloadSuppressionProps))
		}
		s.byArch[arch] = sets
	}
	if len(s.byArch) == 0 {
		slog.Warn("guest offload probe: no QEMU binary probed; every arch keeps the full suppression set")
	} else {
		slog.Info("guest offload probe: suppression sets recorded per installed binary",
			"binaries", len(s.byArch))
	}
	return s
}

// virtioNetDeviceArgs builds the QMP device_add argument map for a
// hot-plugged virtio-net NIC — the same contract NetDevice emits on the
// command line. suppression is the probed PCI offload set for the binary
// that runs the VM; every property lands as false, the QMP form of the
// CLI's prop=off.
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

// reapplyGuestOffloadPolicy rewrites a saved direct-boot Config's virtio-net
// device strings with the current offload policy: suppression entries an
// earlier policy left on the saved strings are stripped and the current
// policy's set is applied, so a VM restarted after the policy changed creates
// its NICs under the policy in force rather than the arguments it was born
// with. A nil policy strips only — the on-policy emission.
func (m *Manager) reapplyGuestOffloadPolicy(cfg *Config) {
	for i, dev := range cfg.Devices {
		if !isVirtioNetDevice(dev.Value) {
			continue
		}
		cfg.Devices[i].Value = applyOffloadSuppression(dev.Value, cfg.Architecture, m.deps.GuestOffloadSuppression)
	}
}

// isVirtioNetDevice reports whether a device string is an emitted virtio-net
// NIC, in either transport.
func isVirtioNetDevice(value string) bool {
	return strings.HasPrefix(value, "virtio-net-pci,") || strings.HasPrefix(value, "virtio-net-device,")
}

// applyOffloadSuppression rewrites one device string: every canonical offload
// property the saved string carries at off is stripped, then the current
// policy's set for the device's model is appended. The model comes from the
// string's own driver, so one helper covers both transports.
func applyOffloadSuppression(value, arch string, s *OffloadSuppression) string {
	for _, prop := range guestOffloadSuppressionProps {
		value = strings.ReplaceAll(value, ","+prop+"=off", "")
	}
	if s == nil {
		return value
	}
	sets := s.forArch(arch)
	props := sets.PCI
	if strings.HasPrefix(value, "virtio-net-device,") {
		props = sets.MMIO
	}
	for _, prop := range props {
		value += "," + prop + "=off"
	}
	return value
}
