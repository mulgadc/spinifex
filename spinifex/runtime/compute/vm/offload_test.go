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
// filters it per model to what the installed QEMU accepts.
var wantSuppression = []string{
	"csum", "guest_csum", "gso", "guest_tso4", "guest_tso6", "guest_ecn",
	"guest_ufo", "guest_uso4", "guest_uso6",
	"host_tso4", "host_tso6", "host_ecn", "host_ufo", "host_uso",
	"ctrl_guest_offloads",
}

// wantBoth is the full canonical contract on both device models.
func wantBoth() *OffloadSuppression {
	return &OffloadSuppression{PCI: wantSuppression, MMIO: wantSuppression}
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
	for _, machineType := range []string{"q35", "microvm"} {
		t.Run(machineType, func(t *testing.T) {
			d := NetDevice(machineType, "net0", "02:00:00:aa:bb:cc", 1, 0, wantBoth())
			for _, prop := range wantSuppression {
				assert.Contains(t, d.Value, ","+prop+"=off",
					"the guest must not be offered %s", prop)
			}
		})
	}
}

// TestNetDevice_PerModelSets pins the per-model contract: a property the
// installed QEMU only supports on one model stays suppressed on that model
// and is absent from the other, instead of being dropped for every device
// because one model cannot honor it.
func TestNetDevice_PerModelSets(t *testing.T) {
	s := &OffloadSuppression{PCI: []string{"csum", "host_uso"}, MMIO: []string{"csum"}}
	pci := NetDevice("q35", "net0", "", 0, 0, s)
	assert.Contains(t, pci.Value, ",host_uso=off", "the PCI model keeps what it supports")
	assert.NotContains(t, pci.Value, "guest_csum=off", "only the probed set is emitted")
	mmio := NetDevice("microvm", "net0", "", 0, 0, s)
	assert.NotContains(t, mmio.Value, "host_uso=off", "the MMIO model drops what it lacks")
	assert.Contains(t, mmio.Value, ",csum=off")
}

// TestNetDevice_OnPolicyEmitsToday pins the default: with no suppression set
// the emitted string is byte-identical to the pre-policy emission, so turning
// the knob on (or leaving it unset) changes nothing for existing deployments.
func TestNetDevice_OnPolicyEmitsToday(t *testing.T) {
	on := NetDevice("q35", "net0", "02:00:00:aa:bb:cc", 1, 0, nil)
	assert.Equal(t, "virtio-net-pci,netdev=net0,mac=02:00:00:aa:bb:cc,rx_queue_size=1024", on.Value)

	mmio := NetDevice("microvm", "net0", "02:00:00:aa:bb:cc", 1, 0, nil)
	assert.Equal(t, "virtio-net-device,netdev=net0,mac=02:00:00:aa:bb:cc", mmio.Value)
}

// TestFilterSuppressionProps pins the version tolerance: the probe filters
// the canonical set to properties the installed QEMU's -device help output
// accepts, preserving canonical order, and a QEMU that accepts everything
// gets the full set.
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

// TestOffloadSuppressionFromHelps pins the per-model filter and its
// fail-closed shape: divergent models keep what each supports, and help
// output that names none of the canonical properties is unrecognized — the
// caller keeps the full set rather than silently suppressing nothing.
func TestOffloadSuppressionFromHelps(t *testing.T) {
	pciHelp, err := testdataFile("virtio-net-pci-help.txt")
	require.NoError(t, err)
	deviceHelp, err := testdataFile("virtio-net-device-help.txt")
	require.NoError(t, err)

	s, ok := offloadSuppressionFromHelps([]string{pciHelp}, []string{deviceHelp})
	require.True(t, ok)
	assert.Equal(t, wantSuppression, s.PCI)
	assert.Equal(t, wantSuppression, s.MMIO)

	// The MMIO model of an older QEMU lacks UDP segmentation; the PCI model
	// keeps it.
	olderMMIO := ""
	for _, prop := range wantSuppression {
		if prop == "guest_uso4" || prop == "guest_uso6" || prop == "host_uso" {
			continue
		}
		olderMMIO += "  " + prop + "=<bool> - on/off (default: true)\n"
	}
	s, ok = offloadSuppressionFromHelps([]string{pciHelp}, []string{olderMMIO})
	require.True(t, ok)
	assert.Contains(t, s.PCI, "host_uso", "the PCI model keeps what it supports")
	assert.NotContains(t, s.MMIO, "host_uso", "the MMIO model drops what it lacks")

	// Unrecognized help output on one model fails the probe closed.
	s, ok = offloadSuppressionFromHelps([]string{pciHelp}, []string{"virtio-net-device options:\n"})
	require.False(t, ok, "an empty recognized set is a probe failure, not an empty contract")
	assert.Equal(t, wantSuppression, s.PCI, "the full set survives the failure")
	assert.Equal(t, wantSuppression, s.MMIO)
}

// TestProbeGuestOffloadSuppression_FailClosed pins the probe's failure shape:
// a host where no QEMU binary resolves keeps the full canonical set rather
// than silently emitting offload-capable devices, and the probe is cached so
// later callers reuse the first result.
func TestProbeGuestOffloadSuppression_FailClosed(t *testing.T) {
	oldOnce, oldResolve := guestOffloadProbeOnce, resolveQEMUBinary
	guestOffloadProbeOnce = sync.Once{}
	resolveQEMUBinary = func(string) (string, error) { return "", errors.New("no qemu on this host") }
	t.Cleanup(func() { guestOffloadProbeOnce, resolveQEMUBinary = oldOnce, oldResolve })

	assert.Equal(t, fullSuppression(), ProbeGuestOffloadSuppression())
	// Second call returns the cached result: the probe ran once.
	resolveQEMUBinary = func(string) (string, error) { return "", errors.New("still no qemu") }
	assert.Equal(t, fullSuppression(), ProbeGuestOffloadSuppression())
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
