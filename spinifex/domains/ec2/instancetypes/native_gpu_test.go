package instancetypes

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeGPULabType_Profile(t *testing.T) {
	it := NativeGPULabType()

	assert.Equal(t, "gb10.large", aws.StringValue(it.InstanceType))
	require.Len(t, it.ProcessorInfo.SupportedArchitectures, 1)
	assert.Equal(t, "arm64", aws.StringValue(it.ProcessorInfo.SupportedArchitectures[0]))
	assert.EqualValues(t, 2, aws.Int64Value(it.VCpuInfo.DefaultVCpus))
	assert.EqualValues(t, 2, aws.Int64Value(it.VCpuInfo.DefaultCores))
	assert.EqualValues(t, 1, aws.Int64Value(it.VCpuInfo.DefaultThreadsPerCore))
	assert.EqualValues(t, 8192, aws.Int64Value(it.MemoryInfo.SizeInMiB))
	require.Len(t, it.GpuInfo.Gpus, 1)
	assert.Equal(t, "GB10", aws.StringValue(it.GpuInfo.Gpus[0].Name))
	assert.Equal(t, "NVIDIA", aws.StringValue(it.GpuInfo.Gpus[0].Manufacturer))
	assert.EqualValues(t, 1, aws.Int64Value(it.GpuInfo.Gpus[0].Count))

	// The GB10 shares system memory, so no dedicated GPU memory is claimed.
	assert.Nil(t, it.GpuInfo.Gpus[0].MemoryInfo)
	assert.Nil(t, it.GpuInfo.TotalGpuMemoryInMiB)

	// The lab executor is not proven to back these, so the profile claims none.
	assert.Nil(t, it.Hypervisor)
	assert.Empty(t, it.SupportedVirtualizationTypes)
	assert.Empty(t, it.SupportedRootDeviceTypes)
	assert.Nil(t, it.NetworkInfo)
	assert.Nil(t, it.PlacementGroupInfo)
}

// The lab GPU is on its host driver, so no passthrough or GPU-family path may
// treat the type as a passthrough GPU type.
func TestNativeGPULabType_NotAPassthroughGPUType(t *testing.T) {
	it := NativeGPULabType()

	assert.True(t, IsNativeGPUTypeName(NativeGPULabTypeName))
	assert.False(t, IsGPUType(it))
	assert.False(t, IsGPUTypeName(NativeGPULabTypeName))
	assert.Empty(t, GPUVendorForType(NativeGPULabTypeName))
	assert.False(t, IsSystemType(NativeGPULabTypeName))

	assert.False(t, IsNativeGPUTypeName("g5.xlarge"))
	assert.True(t, IsGPUType(GenerateGPUTypes([]GPUModel{NVIDIAa10g}, "x86_64")["g5.xlarge"]))
}

func TestNativeGPULabType_NotInGeneratedCatalogue(t *testing.T) {
	for _, arch := range []string{"x86_64", "arm64"} {
		types := DetectAndGenerate(HostCPU{}, arch, []GPUModel{NVIDIAa10g})
		require.NotEmpty(t, types, arch)
		assert.NotContains(t, types, NativeGPULabTypeName, arch)
	}
}
