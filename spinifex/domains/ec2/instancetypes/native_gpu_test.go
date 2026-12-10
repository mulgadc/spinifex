package instancetypes

import (
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeGPULabType_Profile(t *testing.T) {
	it := NativeGPULabType()

	assert.Equal(t, "incus-a1000.lab", aws.StringValue(it.InstanceType))
	require.Len(t, it.ProcessorInfo.SupportedArchitectures, 1)
	assert.Equal(t, "x86_64", aws.StringValue(it.ProcessorInfo.SupportedArchitectures[0]))
	assert.EqualValues(t, 1, aws.Int64Value(it.VCpuInfo.DefaultVCpus))
	assert.EqualValues(t, 4096, aws.Int64Value(it.MemoryInfo.SizeInMiB))
	require.Len(t, it.GpuInfo.Gpus, 1)
	assert.Equal(t, "RTX A1000", aws.StringValue(it.GpuInfo.Gpus[0].Name))
	assert.Equal(t, "NVIDIA", aws.StringValue(it.GpuInfo.Gpus[0].Manufacturer))
	assert.EqualValues(t, 1, aws.Int64Value(it.GpuInfo.Gpus[0].Count))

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
	types := DetectAndGenerate(HostCPU{}, "x86_64", []GPUModel{NVIDIAa10g})
	require.NotEmpty(t, types)
	assert.NotContains(t, types, NativeGPULabTypeName)
}
