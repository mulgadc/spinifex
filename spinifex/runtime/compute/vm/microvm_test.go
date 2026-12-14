package vm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMicroVMDirectBoot asserts that a microvm Config with direct-boot fields
// set produces the expected QEMU args, including the explicit firmware, and
// does not include PCI-specific devices such as pcie-root-port.
func TestMicroVMDirectBoot(t *testing.T) {
	cfg := Config{
		CPUCount:      2,
		Memory:        512,
		Architecture:  "x86_64",
		MachineType:   "microvm,x-option-roms=off,pic=off,pit=off,rtc=on,acpi=on,isa-serial=on",
		BIOS:          "/path/qboot.rom",
		KernelImage:   "/path/vmlinuz",
		Initrd:        "/path/initramfs.cpio.gz",
		KernelCmdline: "console=ttyS0 panic=1",
		FwCfg: []FwCfgEntry{
			{Name: "opt/spinifex/netcfg", File: "/tmp/nc.tmp"},
		},
	}

	cmd, err := cfg.Execute()
	require.NoError(t, err)
	require.NotNil(t, cmd)

	args := cmd.Args[1:]

	// Machine type must be set
	assert.Equal(t, "microvm,x-option-roms=off,pic=off,pit=off,rtc=on,acpi=on,isa-serial=on", argValue(args, "-M"))

	// Direct-boot flags must be present
	assert.Equal(t, "/path/qboot.rom", argValue(args, "-bios"))
	assert.Equal(t, "/path/vmlinuz", argValue(args, "-kernel"))
	assert.Equal(t, "/path/initramfs.cpio.gz", argValue(args, "-initrd"))
	assert.Equal(t, "console=ttyS0 panic=1", argValue(args, "-append"))
	assert.Equal(t, "name=opt/spinifex/netcfg,file=/tmp/nc.tmp", argValue(args, "-fw_cfg"))

	// PCI-specific devices must NOT appear
	for _, a := range args {
		assert.NotContains(t, a, "pcie-root-port", "pcie-root-port must not appear for microvm")
	}
}

func TestNewMicroVMConfig_MitigationsOnByDefault(t *testing.T) {
	cfg := NewMicroVMConfig(MicroVMSpec{Name: "i-default", LogLevel: 3})
	assert.NotContains(t, cfg.KernelCmdline, "mitigations")
}

func TestNewMicroVMConfig_MitigationsOffOnlyWhenNamed(t *testing.T) {
	cfg := NewMicroVMConfig(MicroVMSpec{Name: "i-optout", LogLevel: 3, MitigationsOff: true})
	assert.Contains(t, cfg.KernelCmdline, " mitigations=off ")
}

// x86 system guests keep microvm with qboot. arm64 has no microvm in QEMU, so
// they boot virt with no firmware and the PL011 console.
func TestNewMicroVMConfig_MachineOfTheArchitecture(t *testing.T) {
	spec := MicroVMSpec{Name: "i-lb", VCPUs: 1, MemoryMiB: 256, Firmware: "/fw/qboot.rom", ImageDir: "/img", LogLevel: 3}

	spec.Architecture = "x86_64"
	x86 := NewMicroVMConfig(spec)
	assert.Equal(t, MicroVMMachineType(), x86.MachineType)
	assert.Equal(t, "/fw/qboot.rom", x86.BIOS)
	assert.Equal(t, "host,-pmu", x86.CPUType)
	assert.Equal(t, "console=ttyS0 quiet loglevel=3 tsc=reliable no_timer_check reboot=t i8042.nopnp i8042.noaux i8042.nokbd", x86.KernelCmdline)

	spec.Architecture = "arm64"
	arm := NewMicroVMConfig(spec)
	assert.Equal(t, "virt", arm.MachineType)
	assert.Empty(t, arm.BIOS)
	assert.Equal(t, "host", arm.CPUType)
	assert.Equal(t, "console=ttyAMA0 quiet loglevel=3", arm.KernelCmdline)
}

// An arm64 system guest runs -M virt with direct kernel boot, no -bios, and its
// console captured to the log file.
func TestMicroVMDirectBoot_Arm64Arguments(t *testing.T) {
	cfg := NewMicroVMConfig(MicroVMSpec{
		Name: "i-lb", Architecture: "arm64", VCPUs: 1, MemoryMiB: 256,
		Firmware: "/fw/qboot.rom", ImageDir: "/img", LogLevel: 3,
		NetDevs: []NetDev{TapNetDev("net0", "tap0", 1)},
		Devices: []Device{NetDevice(VirtMachineType, "net0", "02:00:00:00:00:01", 1, 0)},
	})
	cfg.ConsoleLogPath = "/run/console.log"

	cmd, err := cfg.Execute()
	require.NoError(t, err)
	args := cmd.Args[1:]

	assert.Equal(t, "virt", argValue(args, "-M"))
	assert.NotContains(t, args, "-bios")
	assert.Equal(t, "/img/vmlinuz", argValue(args, "-kernel"))
	assert.Equal(t, "file,id=console0,path=/run/console.log,append=on", argValue(args, "-chardev"))
	assert.Equal(t, "chardev:console0", argValue(args, "-serial"))
	assert.Contains(t, argValue(args, "-device"), "virtio-net-pci")
}

func TestIsDirectBoot(t *testing.T) {
	assert.True(t, IsDirectBoot(MicroVMMachineType()))
	assert.True(t, IsDirectBoot(VirtMachineType))
	assert.False(t, IsDirectBoot("q35"))
}
