package instancetypes

import (
	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
)

// NativeGPULabTypeName is the lab type whose GPU stays on its host driver and
// is shared by an Incus executor, not passed through with VFIO.
const NativeGPULabTypeName = "gb10.large"

// NativeGPULabGPUName is the driver-reported name of the lab GPU.
const NativeGPULabGPUName = "NVIDIA GB10"

// IsNativeGPUTypeName reports whether instanceType is a native-GPU lab type.
func IsNativeGPUTypeName(instanceType string) bool {
	return instanceType == NativeGPULabTypeName
}

// NativeGPULabType returns the gb10.large profile. It sets only the fields the
// lab can back: hypervisor, virtualization, root device, network and placement
// fields stay unset. The GB10 shares system memory, so no dedicated GPU memory
// is claimed. No catalogue registers it by default.
func NativeGPULabType() *ec2.InstanceTypeInfo {
	return &ec2.InstanceTypeInfo{
		InstanceType: aws.String(NativeGPULabTypeName),
		ProcessorInfo: &ec2.ProcessorInfo{
			SupportedArchitectures: []*string{aws.String("arm64")},
		},
		VCpuInfo: &ec2.VCpuInfo{
			DefaultVCpus:          aws.Int64(2),
			DefaultCores:          aws.Int64(2),
			DefaultThreadsPerCore: aws.Int64(1),
		},
		MemoryInfo: &ec2.MemoryInfo{SizeInMiB: aws.Int64(8192)},
		GpuInfo: &ec2.GpuInfo{
			Gpus: []*ec2.GpuDeviceInfo{{
				Name:         aws.String("GB10"),
				Manufacturer: aws.String("NVIDIA"),
				Count:        aws.Int64(1),
			}},
		},
		CurrentGeneration:             aws.Bool(false),
		BurstablePerformanceSupported: aws.Bool(false),
	}
}
