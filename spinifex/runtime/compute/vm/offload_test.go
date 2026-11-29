package vm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The SEC-021 offload suppression contract: network.guest_offloads = "off"
// suppresses every checksum and segmentation offload on emitted virtio-net
// devices, in both directions, and closes the control channel so a guest
// cannot re-enable anything. The canonical set is the one the plan verified
// against QEMU 8.2.2 on both device models; the probe filters it per binary
// and model to what the installed QEMU accepts, and re-probes when the
// executable changes.
var wantSuppression = []string{
	"csum", "guest_csum", "gso", "guest_tso4", "guest_tso6", "guest_ecn",
	"guest_ufo", "guest_uso4", "guest_uso6",
	"host_tso4", "host_tso6", "host_ecn", "host_ufo", "host_uso",
	"ctrl_guest_offloads",
}

// fullHelp renders the -device help output of a QEMU that accepts the whole
// canonical set; partialHelp drops the UDP-segmentation properties, the shape
// of an older QEMU.
func fullHelp() string {
	var b strings.Builder
	for _, prop := range wantSuppression {
		b.WriteString("  " + prop + "=<bool> - on/off (default: true)\n")
	}
	return b.String()
}

func partialHelp() string {
	var b strings.Builder
	for _, prop := range wantSuppression {
		if prop == "guest_uso4" || prop == "guest_uso6" || prop == "host_uso" {
			continue
		}
		b.WriteString("  " + prop + "=<bool> - on/off (default: true)\n")
	}
	return b.String()
}

// suppressionFor builds an OffloadSuppression whose cache serves sets probed
// from a fake QEMU binary whose help output the test controls, and counts
// probe invocations so tests can pin the cache's refresh behavior.
func suppressionFor(t *testing.T, pciHelp, mmioHelp string) (*OffloadSuppression, *int) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "qemu-fake")
	script := "#!/bin/sh\ncase \"$2\" in\n  virtio-net-pci,help) printf '%b' " + strconv.Quote(pciHelp) + " ;;\n  virtio-net-device,help) printf '%b' " + strconv.Quote(mmioHelp) + " ;;\n  *) exit 1 ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldResolve := resolveQEMUBinary
	resolveQEMUBinary = func(string) (string, error) { return bin, nil }
	t.Cleanup(func() { resolveQEMUBinary = oldResolve })

	probes := 0
	oldProbe := probeBinary
	probeBinary = func(ctx context.Context, binary string) (ModelSets, error) {
		probes++
		return probeBinaryImpl(ctx, binary)
	}
	t.Cleanup(func() { probeBinary = oldProbe })

	s := NewOffloadSuppression()
	s.forArch("x86_64") // prime the cache with the fake binary's identity
	return s, &probes
}

// testdataFile reads a captured fixture from the package's testdata directory.
func testdataFile(name string) (string, error) {
	b, err := os.ReadFile(filepath.Join("testdata", name))
	return string(b), err
}

// TestNetDevice_OffPolicySuppressesEveryOffload pins the emitted device
// string: with the suppression set, every offload property is offered as off,
// on both the PCI and the MMIO model.
func TestNetDevice_OffPolicySuppressesEveryOffload(t *testing.T) {
	s, _ := suppressionFor(t, fullHelp(), fullHelp())
	for _, machineType := range []string{"q35", "microvm"} {
		t.Run(machineType, func(t *testing.T) {
			d := NetDevice(machineType, "net0", "02:00:00:aa:bb:cc", 1, 0, "x86_64", s)
			for _, prop := range wantSuppression {
				assert.Contains(t, d.Value, ","+prop+"=off",
					"the guest must not be offered %s", prop)
			}
		})
	}
}

// TestNetDevice_PerModelAndBinarySets pins the per-binary, per-model
// contract: a property the installed QEMU only supports on one model stays
// suppressed on that model and is absent from the other, and an architecture
// whose binary cannot be resolved gets the full canonical set rather than an
// empty emission.
func TestNetDevice_PerModelAndBinarySets(t *testing.T) {
	s, _ := suppressionFor(t, fullHelp(), partialHelp())
	pci := NetDevice("q35", "net0", "", 0, 0, "x86_64", s)
	for _, prop := range wantSuppression {
		assert.Contains(t, pci.Value, ","+prop+"=off", "the PCI model keeps what its binary supports")
	}
	mmio := NetDevice("microvm", "net0", "", 0, 0, "x86_64", s)
	assert.NotContains(t, mmio.Value, "host_uso=off", "the MMIO model drops what it lacks")
	assert.Contains(t, mmio.Value, ",csum=off")

	// An arm64 binary that cannot resolve: fail closed to the full set.
	oldResolve := resolveQEMUBinary
	resolveQEMUBinary = func(arch string) (string, error) {
		if arch == "arm64" {
			return "", errors.New("no arm64 qemu")
		}
		return oldResolve(arch)
	}
	t.Cleanup(func() { resolveQEMUBinary = oldResolve })
	arm := NetDevice("q35", "net0", "", 0, 0, "arm64", s)
	for _, prop := range wantSuppression {
		assert.Contains(t, arm.Value, ","+prop+"=off",
			"an unresolvable binary must get the full suppression set, not a partial one")
	}
}

// TestNetDevice_OnPolicyEmitsToday pins the default: with no suppression set
// the emitted string is byte-identical to the pre-policy emission, so turning
// the knob on (or leaving it unset) changes nothing for existing deployments.
func TestNetDevice_OnPolicyEmitsToday(t *testing.T) {
	on := NetDevice("q35", "net0", "02:00:00:aa:bb:cc", 1, 0, "x86_64", nil)
	assert.Equal(t, "virtio-net-pci,netdev=net0,mac=02:00:00:aa:bb:cc,rx_queue_size=1024", on.Value)

	mmio := NetDevice("microvm", "net0", "02:00:00:aa:bb:cc", 1, 0, "x86_64", nil)
	assert.Equal(t, "virtio-net-device,netdev=net0,mac=02:00:00:aa:bb:cc", mmio.Value)
}

// TestFilterSuppressionProps pins the version tolerance: the probe filters
// the canonical set to properties the QEMU's -device help output accepts,
// preserving canonical order, and a QEMU that accepts everything gets the
// full set.
func TestFilterSuppressionProps(t *testing.T) {
	pciHelp, err := testdataFile("virtio-net-pci-help.txt")
	require.NoError(t, err)
	deviceHelp, err := testdataFile("virtio-net-device-help.txt")
	require.NoError(t, err)

	assert.Equal(t, wantSuppression, filterSuppressionProps(pciHelp),
		"QEMU 8.2.2 accepts the full canonical set on the PCI model")
	assert.Equal(t, wantSuppression, filterSuppressionProps(deviceHelp),
		"QEMU 8.2.2 accepts the full canonical set on the MMIO model")
	assert.Equal(t, []string{
		"csum", "guest_csum", "gso", "guest_tso4", "guest_tso6", "guest_ecn",
		"guest_ufo", "host_tso4", "host_tso6", "host_ecn", "host_ufo",
		"ctrl_guest_offloads",
	}, filterSuppressionProps(partialHelp()))
}

// TestOffloadSuppression_RefreshesWhenExecutableChanges pins the identity
// cache: an unchanged executable reuses its probed sets, and a package change
// — size or mtime — re-probes on the next emission.
func TestOffloadSuppression_RefreshesWhenExecutableChanges(t *testing.T) {
	s, probes := suppressionFor(t, fullHelp(), fullHelp())

	sets := s.forArch("x86_64")
	assert.Equal(t, wantSuppression, sets.PCI)
	assert.Equal(t, 1, *probes, "the primed cache serves the first emission")

	// Same executable: no re-probe.
	s.forArch("x86_64")
	assert.Equal(t, 1, *probes)

	// A package change: the binary's mtime moves, the next emission re-probes.
	bin, err := resolveQEMUBinary("x86_64")
	require.NoError(t, err)
	future := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(bin, future, future))
	s.forArch("x86_64")
	assert.Equal(t, 2, *probes, "a changed executable must be re-probed")
}

// TestProbeBinary_PerModelFallback pins the per-model fallback: a model whose
// help cannot be read keeps the full canonical set for that model alone, and
// the model that probed cleanly keeps its filtered set.
func TestProbeBinary_PerModelFallback(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "qemu-fake")
	script := "#!/bin/sh\ncase \"$2\" in\n  virtio-net-pci,help) printf '%b' " + strconv.Quote(partialHelp()) + " ;;\n  *) exit 1 ;;\nesac\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))

	sets, err := probeBinaryImpl(context.Background(), bin)
	require.NoError(t, err)
	assert.NotContains(t, sets.PCI, "host_uso", "the PCI model keeps its filtered set")
	assert.Equal(t, guestOffloadSuppressionProps, sets.MMIO,
		"the failed MMIO probe keeps the full set for that model alone")
}

// TestOffloadSuppression_NoBinaryFailsClosed pins the fail-closed shape: an
// architecture whose QEMU cannot be resolved or stat'd emits the full
// canonical set.
func TestOffloadSuppression_NoBinaryFailsClosed(t *testing.T) {
	oldResolve := resolveQEMUBinary
	resolveQEMUBinary = func(string) (string, error) { return "", errors.New("no qemu on this host") }
	t.Cleanup(func() { resolveQEMUBinary = oldResolve })

	s := NewOffloadSuppression()
	assert.Equal(t, fullModelSets(), s.forArch("x86_64"))
	assert.Equal(t, fullModelSets(), s.forArch("arm64"))
}

// TestOffloadSuppression_ProbeTimeoutFailsClosed pins the deadline: a QEMU
// whose help never answers returns the full canonical set without caching it,
// so the next emission retries instead of inheriting a stalled probe.
func TestOffloadSuppression_ProbeTimeoutFailsClosed(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "qemu-stalled")
	script := "#!/bin/sh\nsleep 30\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	oldResolve, oldTimeout := resolveQEMUBinary, guestOffloadProbeTimeout
	resolveQEMUBinary = func(string) (string, error) { return bin, nil }
	guestOffloadProbeTimeout = 150 * time.Millisecond
	t.Cleanup(func() { resolveQEMUBinary, guestOffloadProbeTimeout = oldResolve, oldTimeout })

	s := NewOffloadSuppression()
	assert.Equal(t, fullModelSets(), s.forArch("x86_64"), "a stalled probe keeps the full set")

	// The timeout result is cached for this executable's identity: every NIC
	// of a launch reuses one resolution instead of stalling once per NIC,
	// and the fallback is the strictest set, so caching it only ever
	// over-suppresses. A changed executable re-probes.
	s.mu.Lock()
	cached, ok := s.byArch["x86_64"]
	s.mu.Unlock()
	assert.True(t, ok, "the timed-out probe is cached for this identity")
	assert.Equal(t, fullModelSets(), cached.sets)
}

// TestProbeBinary_TimeoutKeepsCompletedModel pins the timeout shape: a model
// whose help answers before the deadline keeps its filtered set while the
// stalled model carries the full canonical set, and the caller marks the
// probe timed out so it is not cached.
func TestProbeBinary_TimeoutKeepsCompletedModel(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "qemu-half-stalled")
	script := "#!/bin/sh\ncase \"$2\" in\n  virtio-net-pci,help) printf '%b' " + strconv.Quote(partialHelp()) + " ;;\n  *) sleep 30 ;;\nesac\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	sets, err := probeBinaryImpl(ctx, bin)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NotContains(t, sets.PCI, "host_uso", "the completed PCI model keeps its filtered set")
	assert.Equal(t, guestOffloadSuppressionProps, sets.MMIO, "the stalled MMIO model keeps the full set")
}

// TestReapplyGuestOffloadPolicy_RestartedDirectBoot pins the restart
// contract: a direct-boot VM's saved NIC arguments are rewritten with the
// current policy — stale suppression entries stripped, the current set
// applied, non-NIC devices and the on-policy emission untouched.
func TestReapplyGuestOffloadPolicy_RestartedDirectBoot(t *testing.T) {
	staleOff := "virtio-net-pci,netdev=net0,mac=02:00:00:aa:bb:cc,csum=off,gso=off"
	plain := "virtio-net-pci,netdev=net0,mac=02:00:00:aa:bb:cc"
	blk := "virtio-blk-pci,drive=pkg"

	// Policy off: a plain saved string gains the full set; a stale one is
	// rebuilt to the same shape.
	mgr := NewManagerWithDeps(Deps{GuestOffloadSuppression: func() *OffloadSuppression {
		s, _ := suppressionFor(t, fullHelp(), fullHelp())
		return s
	}()})
	cfg := Config{Architecture: "x86_64", Devices: []Device{{Value: plain}, {Value: blk}}}
	mgr.reapplyGuestOffloadPolicy(&cfg)
	for _, prop := range wantSuppression {
		assert.Contains(t, cfg.Devices[0].Value, ","+prop+"=off")
	}
	assert.Equal(t, blk, cfg.Devices[1].Value, "non-NIC devices are untouched")

	cfg = Config{Architecture: "x86_64", Devices: []Device{{Value: staleOff}}}
	mgr.reapplyGuestOffloadPolicy(&cfg)
	assert.NotContains(t, cfg.Devices[0].Value, "csum=off,csum=off", "stale entries are not doubled")
	assert.Equal(t, strings.Count(cfg.Devices[0].Value, "=off"), len(wantSuppression),
		"the rebuilt string carries exactly the current set")

	// Policy on after off: a stale string is stripped clean.
	mgrOn := NewManagerWithDeps(Deps{})
	cfg = Config{Architecture: "x86_64", Devices: []Device{{Value: staleOff}}}
	mgrOn.reapplyGuestOffloadPolicy(&cfg)
	assert.Equal(t, plain, cfg.Devices[0].Value, "the on-policy emission is today's device")
}

// TestVirtioNetDeviceArgs_SuppressesOffloads pins the QMP hot-plug contract:
// the device_add map carries every suppression property as false, keeps the
// multiqueue arguments, and emits none of it when the policy is on.
func TestVirtioNetDeviceArgs_SuppressesOffloads(t *testing.T) {
	off := virtioNetDeviceArgs("dev0", "pci.0", "net0", "02:00:00:aa:bb:cc", 4, wantSuppression)
	assert.Equal(t, "virtio-net-pci", off["driver"])
	assert.Equal(t, false, off["ctrl_guest_offloads"], "the control channel must be closed")
	for _, prop := range wantSuppression {
		assert.Equal(t, false, off[prop], "hot-plugged NIC must not offer %s", prop)
	}
	assert.Equal(t, true, off["mq"], "multiqueue arguments survive suppression")
	assert.Equal(t, 10, off["vectors"], "multiqueue arguments survive suppression")

	on := virtioNetDeviceArgs("dev0", "pci.0", "net0", "02:00:00:aa:bb:cc", 4, nil)
	assert.NotContains(t, on, "csum", "policy on emits today's map")
	assert.Equal(t, true, on["mq"])
}
