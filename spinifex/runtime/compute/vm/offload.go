package vm

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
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

// fullModelSets returns the canonical contract for both device models.
func fullModelSets() ModelSets {
	return ModelSets{PCI: guestOffloadSuppressionProps, MMIO: guestOffloadSuppressionProps}
}

// probeBinary is the seam tests reseat to count or stub probes; the real
// implementation execs -device help for both models.
var probeBinary = probeBinaryImpl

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

// binaryIdentity identifies one QEMU executable for the probe cache: path,
// size and modification time. A package change alters at least one.
type binaryIdentity struct {
	path  string
	size  int64
	mtime int64
}

func identifyBinary(path string) (binaryIdentity, error) {
	info, err := os.Stat(path)
	if err != nil {
		return binaryIdentity{}, err
	}
	return binaryIdentity{path: path, size: info.Size(), mtime: info.ModTime().UnixNano()}, nil
}

// OffloadSuppression caches the probed suppression sets per architecture,
// keyed by the resolved QEMU executable's identity: a package change makes
// the next emission re-probe that binary, so launches never carry a stale set
// across an upgrade or a downgrade. A nil OffloadSuppression — the policy
// default — emits today's devices unchanged.
type OffloadSuppression struct {
	mu     sync.Mutex
	byArch map[string]cachedSets
}

type cachedSets struct {
	identity binaryIdentity
	sets     ModelSets
}

// NewOffloadSuppression returns an empty probe cache; emission populates it
// per architecture from the resolved QEMU binary, and Prime logs the probe at
// daemon startup.
func NewOffloadSuppression() *OffloadSuppression {
	return &OffloadSuppression{byArch: map[string]cachedSets{}}
}

// Prime probes the given architectures now, so the probe result is logged at
// daemon startup; later emissions reuse the cached sets until the executable
// changes.
func (s *OffloadSuppression) Prime(archs ...string) {
	for _, arch := range archs {
		s.forArch(arch)
	}
}

// guestOffloadProbeTimeout bounds one probe: a QEMU whose -device help never
// answers must not hold up a launch, and the full-set fallback covers it. A
// var so tests can shorten it.
var guestOffloadProbeTimeout = 10 * time.Second

// forArch returns the per-model suppression sets for the QEMU binary that
// resolves for this architecture, re-probing when the executable changed
// since the last probe. An architecture whose binary cannot be resolved or
// stat'd gets the full canonical set: fail closed rather than emit
// offload-capable devices unverified. The probe runs without the cache lock
// and under a deadline, so a stalled QEMU never holds up other launches; a
// timed-out probe is not cached, so the next emission retries.
func (s *OffloadSuppression) forArch(arch string) ModelSets {
	binary, err := resolveQEMUBinary(arch)
	if err != nil {
		return fullModelSets()
	}
	identity, err := identifyBinary(binary)
	if err != nil {
		return fullModelSets()
	}
	s.mu.Lock()
	cached, ok := s.byArch[arch]
	s.mu.Unlock()
	if ok && cached.identity == identity {
		return cached.sets
	}
	ctx, cancel := context.WithTimeout(context.Background(), guestOffloadProbeTimeout)
	defer cancel()
	sets, err := probeBinary(ctx, binary)
	if err != nil {
		// Models whose probes completed keep their results; the timed-out
		// model carries the full canonical set. The result is cached for
		// this executable's identity: every NIC of a launch reuses one
		// resolution, the fallback is the strictest set so caching it only
		// ever over-suppresses, and a changed executable re-probes.
		slog.Warn("guest offload probe: QEMU device help did not answer in time; incomplete models keep the full suppression set",
			"qemu", binary, "timeout", guestOffloadProbeTimeout, "err", err)
	}
	s.mu.Lock()
	s.byArch[arch] = cachedSets{identity: identity, sets: sets}
	s.mu.Unlock()
	return sets
}

// probeBinary probes one QEMU executable's two device models independently: a
// model whose help cannot be read — an exec failure, or output naming none of
// the canonical properties — keeps the full canonical set for that model
// alone, and the model that probed cleanly keeps its filtered set. The
// context bounds the whole probe.
func probeBinaryImpl(ctx context.Context, binary string) (ModelSets, error) {
	sets := ModelSets{PCI: guestOffloadSuppressionProps, MMIO: guestOffloadSuppressionProps}
	timedOut := false
	verified := 0
	for _, model := range []struct {
		name  string
		props *[]string
	}{
		{"virtio-net-pci", &sets.PCI},
		{"virtio-net-device", &sets.MMIO},
	} {
		cmd := exec.CommandContext(ctx, binary, "-device", model.name+",help")
		// A wrapper that spawns a child holding stdout must not keep Output
		// waiting past the deadline: bound the post-kill wait.
		cmd.WaitDelay = 2 * time.Second
		out, err := cmd.Output()
		if err != nil {
			if ctx.Err() != nil {
				// This model's probe did not complete: it keeps the full
				// canonical set, and the completed model keeps its result.
				timedOut = true
				continue
			}
			slog.Warn("guest offload probe: QEMU device help failed; keeping the full suppression set for this model",
				"qemu", binary, "model", model.name, "err", err)
			continue
		}
		filtered := filterSuppressionProps(string(out))
		if len(filtered) == 0 {
			slog.Warn("guest offload probe: device help named none of the canonical properties; keeping the full suppression set for this model",
				"qemu", binary, "model", model.name)
			continue
		}
		*model.props = filtered
		verified++
	}
	switch {
	case verified == 2 && len(sets.PCI) == len(guestOffloadSuppressionProps) && len(sets.MMIO) == len(guestOffloadSuppressionProps):
		slog.Info("guest offload probe: QEMU accepts the full suppression set on both device models", "qemu", binary)
	case verified == 2:
		slog.Info("guest offload probe: QEMU accepts a reduced suppression set",
			"qemu", binary, "pci", len(sets.PCI), "mmio", len(sets.MMIO),
			"canonical", len(guestOffloadSuppressionProps))
	default:
		slog.Warn("guest offload probe: probe incomplete; unverified models keep the unverified full canonical set",
			"qemu", binary, "verified", verified)
	}
	if timedOut {
		return sets, ctx.Err()
	}
	return sets, nil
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

// ReapplyGuestOffloadPolicy rewrites a Config's virtio-net device strings
// with the current offload policy: suppression entries an earlier policy left
// on the strings are stripped and the current policy's set is applied, so a
// launch or restart creates its NICs under the policy in force rather than
// the arguments the strings were born with. A nil policy strips only — the
// on-policy emission. Launch paths outside the manager, such as the test
// link, call this at the last moment before the command is built.
func ReapplyGuestOffloadPolicy(cfg *Config, s *OffloadSuppression) {
	for i, dev := range cfg.Devices {
		if !isVirtioNetDevice(dev.Value) {
			continue
		}
		cfg.Devices[i].Value = applyOffloadSuppression(dev.Value, cfg.Architecture, s)
	}
}

// reapplyGuestOffloadPolicy applies the manager's policy to a launch config.
func (m *Manager) reapplyGuestOffloadPolicy(cfg *Config) {
	ReapplyGuestOffloadPolicy(cfg, m.deps.GuestOffloadSuppression)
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
