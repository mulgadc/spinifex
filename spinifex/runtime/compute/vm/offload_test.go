package vm

import (
	"errors"
	"os"
	"path/filepath"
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
// filters it to what the installed QEMU accepts.
var wantSuppression = []string{
	"csum", "guest_csum", "gso", "guest_tso4", "guest_tso6", "guest_ecn",
	"guest_ufo", "guest_uso4", "guest_uso6",
	"host_tso4", "host_tso6", "host_ecn", "host_ufo", "host_uso",
	"ctrl_guest_offloads",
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
			d := NetDevice(machineType, "net0", "02:00:00:aa:bb:cc", 1, 0, wantSuppression)
			for _, prop := range wantSuppression {
				assert.Contains(t, d.Value, ","+prop+"=off",
					"the guest must not be offered %s", prop)
			}
		})
	}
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

// TestFilterSuppressionProps pins the version tolerance: the probe filters the
// canonical set to properties the installed QEMU's -device help output
// accepts, preserving canonical order, and a QEMU that accepts everything
// gets the full set.
func TestFilterSuppressionProps(t *testing.T) {
	pciHelp, err := testdataFile("virtio-net-pci-help.txt")
	require.NoError(t, err)
	deviceHelp, err := testdataFile("virtio-net-device-help.txt")
	require.NoError(t, err)

	assert.Equal(t, wantSuppression, filterSuppressionProps(pciHelp, deviceHelp),
		"QEMU 8.2.2 accepts the full canonical set on both models")

	// An older QEMU without UDP segmentation: the set shrinks, order holds.
	older := ""
	for _, prop := range wantSuppression {
		if prop == "guest_uso4" || prop == "guest_uso6" || prop == "host_uso" {
			continue
		}
		older += "  " + prop + "=<bool> - on/off (default: true)\n"
	}
	assert.Equal(t, []string{
		"csum", "guest_csum", "gso", "guest_tso4", "guest_tso6", "guest_ecn",
		"guest_ufo", "host_tso4", "host_tso6", "host_ecn", "host_ufo",
		"ctrl_guest_offloads",
	}, filterSuppressionProps(older, older))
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

	assert.Equal(t, guestOffloadSuppressionProps, ProbeGuestOffloadSuppression())
	// Second call returns the cached result: the probe ran once.
	resolveQEMUBinary = func(string) (string, error) { return "", errors.New("still no qemu") }
	assert.Equal(t, guestOffloadSuppressionProps, ProbeGuestOffloadSuppression())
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
