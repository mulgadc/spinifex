package instancetypes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
)

// GB10Family is the system-container family that shares the host GB10 GPU.
const GB10Family = "gb10"

var gb10Sizes = []struct {
	suffix string
	vcpus  int64
	memGiB int64
}{
	{"small", 2, 2},
	{"medium", 2, 4},
	{"large", 2, 8},
	{"xlarge", 4, 16},
	{"2xlarge", 8, 32},
	{"4xlarge", 16, 64},
}

// IsContainerTypeName reports whether instanceType runs as a system container
// rather than a QEMU guest.
func IsContainerTypeName(instanceType string) bool {
	return strings.HasPrefix(instanceType, GB10Family+".")
}

// isGB10Type reports whether instanceType is a gb10 size.
func isGB10Type(instanceType string) bool {
	for _, s := range gb10Sizes {
		if instanceType == GB10Family+"."+s.suffix {
			return true
		}
	}
	return false
}

// GenerateGB10Types returns the gb10.* family. Each type shares the one host
// GPU, so GpuInfo is descriptive and no GPU is claimed from the pool.
func GenerateGB10Types() map[string]*ec2.InstanceTypeInfo {
	types := make(map[string]*ec2.InstanceTypeInfo, len(gb10Sizes))
	for _, s := range gb10Sizes {
		name := fmt.Sprintf("%s.%s", GB10Family, s.suffix)
		types[name] = &ec2.InstanceTypeInfo{
			InstanceType:                  aws.String(name),
			VCpuInfo:                      &ec2.VCpuInfo{DefaultVCpus: aws.Int64(s.vcpus)},
			MemoryInfo:                    &ec2.MemoryInfo{SizeInMiB: aws.Int64(s.memGiB * 1024)},
			ProcessorInfo:                 &ec2.ProcessorInfo{SupportedArchitectures: []*string{aws.String("arm64")}},
			CurrentGeneration:             aws.Bool(true),
			BurstablePerformanceSupported: aws.Bool(false),
			SupportedVirtualizationTypes:  []*string{aws.String("hvm")},
			SupportedRootDeviceTypes:      []*string{aws.String("ebs")},
			NetworkInfo:                   NetworkInfoForType(name),
			GpuInfo: &ec2.GpuInfo{Gpus: []*ec2.GpuDeviceInfo{{
				Name:         aws.String("GB10"),
				Manufacturer: aws.String("NVIDIA"),
				Count:        aws.Int64(1),
			}}},
		}
	}
	return types
}

// gb10PCIID is the GB10 GPU's PCI vendor and device ID.
const gb10PCIID = "0x10de:0x2e12"

// gb10GuestCtl is the root helper that setup.sh installs on a GB10 host.
const gb10GuestCtl = "/usr/local/lib/spinifex/spx-guest-ctl"

// GB10HostReady reports whether this host can run gb10.* guests. It reads
// sysfs because the daemon's device policy denies the GPU nodes.
func GB10HostReady() bool {
	return gb10Ready("/sys/bus/pci/devices", gb10GuestCtl,
		[]string{"/etc/cdi/nvidia.yaml", "/var/run/cdi/nvidia.yaml"})
}

// gb10Ready needs the GB10 PCI device, runc, a CDI spec and the guest helper.
func gb10Ready(pciRoot, guestCtl string, cdiSpecs []string) bool {
	if _, err := exec.LookPath("runc"); err != nil {
		return false
	}
	if _, err := os.Stat(guestCtl); err != nil {
		return false
	}
	cdi := false
	for _, p := range cdiSpecs {
		if _, err := os.Stat(p); err == nil {
			cdi = true
			break
		}
	}
	return cdi && hasPCIDevice(pciRoot, gb10PCIID)
}

// hasPCIDevice reports whether a device under root has the vendor:device ID.
func hasPCIDevice(root, id string) bool {
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, e := range entries {
		vendor, verr := os.ReadFile(filepath.Join(root, e.Name(), "vendor"))
		device, derr := os.ReadFile(filepath.Join(root, e.Name(), "device"))
		if verr == nil && derr == nil && strings.TrimSpace(string(vendor))+":"+strings.TrimSpace(string(device)) == id {
			return true
		}
	}
	return false
}
