package instancetypes

import (
	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
)

// NativeGPULabTypeName is the lab type whose GPU stays on its host driver and
// is shared by an Incus executor, not passed through with VFIO.
const NativeGPULabTypeName = "incus-a1000.lab"

// IsNativeGPUTypeName reports whether instanceType is a native-GPU lab type.
func IsNativeGPUTypeName(instanceType string) bool {
	return instanceType == NativeGPULabTypeName
}

// NativeGPULabType returns the incus-a1000.lab profile. It sets only the
// fields the lab can back: hypervisor, virtualization, root device, network
// and placement fields stay unset. No catalogue registers it by default.
func NativeGPULabType() *ec2.InstanceTypeInfo {
	const gpuMemMiB = 8192
	return &ec2.InstanceTypeInfo{
		InstanceType: aws.String(NativeGPULabTypeName),
		ProcessorInfo: &ec2.ProcessorInfo{
			SupportedArchitectures: []*string{aws.String("x86_64")},
		},
		VCpuInfo: &ec2.VCpuInfo{
			DefaultVCpus:          aws.Int64(1),
			DefaultCores:          aws.Int64(1),
			DefaultThreadsPerCore: aws.Int64(1),
		},
		MemoryInfo: &ec2.MemoryInfo{SizeInMiB: aws.Int64(4096)},
		GpuInfo: &ec2.GpuInfo{
			Gpus: []*ec2.GpuDeviceInfo{{
				Name:         aws.String("RTX A1000"),
				Manufacturer: aws.String("NVIDIA"),
				Count:        aws.Int64(1),
				MemoryInfo:   &ec2.GpuDeviceMemoryInfo{SizeInMiB: aws.Int64(gpuMemMiB)},
			}},
			TotalGpuMemoryInMiB: aws.Int64(gpuMemMiB),
		},
		CurrentGeneration:             aws.Bool(false),
		BurstablePerformanceSupported: aws.Bool(false),
	}
}
