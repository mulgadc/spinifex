package vm

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The SEC-021 offload suppression contract: network.guest_offloads = "off"
// suppresses every checksum and segmentation offload on emitted virtio-net
// devices, in both directions, and closes the control channel so a guest
// cannot re-enable anything. The canonical set is the one the plan verified
// against QEMU 8.2.2 on both device models; ProbeGuestOffloadSuppression
// filters it per binary and model to what the installed QEMU accepts.
var wantSuppression = []string{
	"csum", "guest_csum", "gso", "guest_tso4", "guest_tso6", "guest_ecn",
	"guest_ufo", "guest_uso4", "guest_uso6",
	"host_tso4", "host_tso6", "host_ecn", "host_ufo", "host_uso",
	"ctrl_guest_offloads",
}

// suppressionFor builds an OffloadSuppression carrying one arch's sets.
func suppressionFor(arch string, pci, mmio []string) *OffloadSuppression {
	return NewOffloadSuppression(map[string]ModelSets{arch: {PCI: pci, MMIO: mmio}})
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
	s := suppressionFor("x86_64", wantSuppression, wantSuppression)
	for _, tc := range []struct{ machineType, arch string }{
		{"q35", "x86_64"}, {"microvm", "x86_64"},
	} {
		t.Run(tc.machineType, func(t *testing.T) {
			d := NetDevice(tc.machineType, "net0", "02:00:00:aa:bb:cc", 1, 0, tc.arch, s)
			for _, prop := range wantSuppression {
				assert.Contains(t, d.Value, ","+prop+"=off",
					"the guest must not be offered %s", prop)
			}
		})
	}
}

// TestNetDevice_PerModelAndBinarySets pins the per-binary, per-model
// contract: a property the installed QEMU only supports on one model stays
// suppressed on that model and is absent from the other, and a binary that
// was not probed gets the full canonical set rather than an empty emission.
func TestNetDevice_PerModelAndBinarySets(t *testing.T) {
	s := suppressionFor("x86_64", []string{"csum", "host_uso"}, []string{"csum"})
	pci := NetDevice("q35", "net0", "", 0, 0, "x86_64", s)
	assert.Contains(t, pci.Value, ",host_uso=off", "the PCI model keeps what its binary supports")
	assert.NotContains(t, pci.Value, "guest_csum=off", "only the probed set is emitted")
	mmio := NetDevice("microvm", "net0", "", 0, 0, "x86_64", s)
	assert.NotContains(t, mmio.Value, "host_uso=off", "the MMIO model drops what it lacks")
	assert.Contains(t, mmio.Value, ",csum=off")

	// An arm64 binary that was never probed: fail closed to the full set.
	arm := NetDevice("q35", "net0", "", 0, 0, "arm64", s)
	for _, prop := range wantSuppression {
		assert.Contains(t, arm.Value, ","+prop+"=off",
			"an unprobed binary must get the full suppression set, not a partial one")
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

	// An older QEMU without UDP segmentation: the set shrinks, order holds.
	var older strings.Builder
	for _, prop := range wantSuppression {
		if prop == "guest_uso4" || prop == "guest_uso6" || prop == "host_uso" {
			continue
		}
		older.WriteString("  " + prop + "=<bool> - on/off (default: true)\n")
	}
	assert.Equal(t, []string{
		"csum", "guest_csum", "gso", "guest_tso4", "guest_tso6", "guest_ecn",
		"guest_ufo", "host_tso4", "host_tso6", "host_ecn", "host_ufo",
		"ctrl_guest_offloads",
	}, filterSuppressionProps(older.String()))
}

// TestOffloadSuppressionFromHelps pins the per-binary filter and its
// fail-closed shape: divergent models keep what each supports, and help
// output that names none of the canonical properties is unrecognized — the
// caller keeps the full set for that binary rather than silently suppressing
// nothing.
func TestOffloadSuppressionFromHelps(t *testing.T) {
	pciHelp, err := testdataFile("virtio-net-pci-help.txt")
	require.NoError(t, err)
	deviceHelp, err := testdataFile("virtio-net-device-help.txt")
	require.NoError(t, err)

	sets, ok := offloadSuppressionFromHelps(pciHelp, deviceHelp)
	require.True(t, ok)
	assert.Equal(t, wantSuppression, sets.PCI)
	assert.Equal(t, wantSuppression, sets.MMIO)

	// The MMIO model of an older QEMU lacks UDP segmentation; the PCI model
	// keeps it.
	var olderMMIO strings.Builder
	for _, prop := range wantSuppression {
		if prop == "guest_uso4" || prop == "guest_uso6" || prop == "host_uso" {
			continue
		}
		olderMMIO.WriteString("  " + prop + "=<bool> - on/off (default: true)\n")
	}
	sets, ok = offloadSuppressionFromHelps(pciHelp, olderMMIO.String())
	require.True(t, ok)
	assert.Contains(t, sets.PCI, "host_uso", "the PCI model keeps what it supports")
	assert.NotContains(t, sets.MMIO, "host_uso", "the MMIO model drops what it lacks")

	// Unrecognized help output on one model fails that binary's probe closed.
	sets, ok = offloadSuppressionFromHelps(pciHelp, "virtio-net-device options:\n")
	require.False(t, ok, "an empty recognized set is a probe failure, not an empty contract")
	assert.Equal(t, wantSuppression, sets.PCI, "the full set survives the failure")
	assert.Equal(t, wantSuppression, sets.MMIO)
}

// TestProbeGuestOffloadSuppression_FailClosed pins the probe's failure shape:
// a host where no QEMU binary resolves keeps the full canonical set for every
// arch (forArch's default) rather than silently emitting offload-capable
// devices, and the probe is cached so later callers reuse the first result.
func TestProbeGuestOffloadSuppression_FailClosed(t *testing.T) {
	oldOnce, oldResolve := guestOffloadProbeOnce, resolveQEMUBinary
	guestOffloadProbeOnce = sync.Once{}
	resolveQEMUBinary = func(string) (string, error) { return "", errors.New("no qemu on this host") }
	t.Cleanup(func() { guestOffloadProbeOnce, resolveQEMUBinary = oldOnce, oldResolve })

	probed := ProbeGuestOffloadSuppression()
	assert.Equal(t, fullModelSets(), probed.forArch("x86_64"))
	assert.Equal(t, fullModelSets(), probed.forArch("arm64"))
	// Second call returns the cached result: the probe ran once.
	resolveQEMUBinary = func(string) (string, error) { return "", errors.New("still no qemu") }
	assert.Equal(t, probed, ProbeGuestOffloadSuppression())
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
	mgr := NewManagerWithDeps(Deps{GuestOffloadSuppression: suppressionFor("x86_64", wantSuppression, wantSuppression)})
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
