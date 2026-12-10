//test:in-package — drives ResourceManager admission and the native-GPU slot
package daemon

import (
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instancetypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withNativeGPULab registers the lab type and its one slot. It is the only
// place that configures the slot.
func withNativeGPULab(rm *ResourceManager) *ec2.InstanceTypeInfo {
	lab := instancetypes.NativeGPULabType()
	rm.mu.Lock()
	defer rm.mu.Unlock()
	rm.instanceTypes[instancetypes.NativeGPULabTypeName] = lab
	rm.nativeGPU = &nativeGPUSlot{typeName: instancetypes.NativeGPULabTypeName}
	return lab
}

// newNativeGPUTestRM is an 8 vCPU / 16 GB node with a 2 vCPU / 1 GB CPU type
// and no passthrough GPU manager.
func newNativeGPUTestRM() *ResourceManager {
	return &ResourceManager{
		hostVCPU:      8,
		hostMemGB:     16.0,
		instanceTypes: map[string]*ec2.InstanceTypeInfo{"t3.micro": microType()},
		reservations:  make(map[string]*capacityReservation),
	}
}

func availableFor(rm *ResourceManager, name string) int64 {
	for _, a := range rm.GetInstanceTypeAvailability() {
		if aws.StringValue(a.Info.InstanceType) == name {
			return a.Available
		}
	}
	return 0
}

func capFor(rm *ResourceManager, name string) (int, bool) {
	_, _, _, _, _, _, caps := rm.GetResourceStats()
	for _, c := range caps {
		if c.Name == name {
			return c.Available, true
		}
	}
	return 0, false
}

func typeNames(infos []*ec2.InstanceTypeInfo) []string {
	names := make([]string, 0, len(infos))
	for _, it := range infos {
		names = append(names, aws.StringValue(it.InstanceType))
	}
	return names
}

func TestNativeGPU_AbsentByDefault(t *testing.T) {
	rm, err := NewResourceManager(nil, nil, nil)
	require.NoError(t, err)

	assert.Nil(t, rm.nativeGPU)
	assert.NotContains(t, rm.instanceTypes, instancetypes.NativeGPULabTypeName)
	assert.NotContains(t, typeNames(rm.GetSupportedInstanceTypeInfos()), instancetypes.NativeGPULabTypeName)
	assert.Zero(t, rm.canAllocate(instancetypes.NativeGPULabType(), 1),
		"a native-GPU type with no configured slot is never admitted")
	assert.Error(t, rm.allocate(instancetypes.NativeGPULabType()))
}

func TestNativeGPU_OneSlotAdmittedAndStillDiscoverableWhenFull(t *testing.T) {
	t.Parallel()
	rm := newNativeGPUTestRM()
	lab := withNativeGPULab(rm)

	assert.Equal(t, 1, rm.canAllocate(lab, 5), "one slot admits one instance")
	assert.EqualValues(t, 1, availableFor(rm, instancetypes.NativeGPULabTypeName))
	statsCap, ok := capFor(rm, instancetypes.NativeGPULabTypeName)
	require.True(t, ok)
	assert.Equal(t, 1, statsCap)

	require.NoError(t, rm.allocate(lab))

	assert.Zero(t, rm.canAllocate(lab, 1))
	assert.Zero(t, availableFor(rm, instancetypes.NativeGPULabTypeName))
	statsCap, _ = capFor(rm, instancetypes.NativeGPULabTypeName)
	assert.Zero(t, statsCap)
	assert.Contains(t, typeNames(rm.GetSupportedInstanceTypeInfos()), instancetypes.NativeGPULabTypeName,
		"DescribeInstanceTypes lists the type while its slot is in use")
	assert.Contains(t, typeNames(rm.GetInstanceTypeInfos()), instancetypes.NativeGPULabTypeName)
}

func TestNativeGPU_CompetingAllocationsAdmitOne(t *testing.T) {
	t.Parallel()
	rm := newNativeGPUTestRM()
	lab := withNativeGPULab(rm)

	const racers = 2
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, racers)
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = rm.allocate(lab)
		}()
	}
	close(start)
	wg.Wait()

	admitted := 0
	for _, err := range errs {
		if err == nil {
			admitted++
		}
	}
	assert.Equal(t, 1, admitted)
	rm.mu.RLock()
	defer rm.mu.RUnlock()
	assert.Equal(t, 1, rm.allocatedVCPU, "only the admitted instance is charged")
	assert.True(t, rm.nativeGPU.inUse)
}

func TestNativeGPU_ReleasedSlotIsReusable(t *testing.T) {
	t.Parallel()
	rm := newNativeGPUTestRM()
	lab := withNativeGPULab(rm)

	require.NoError(t, rm.allocate(lab))
	require.Error(t, rm.allocate(lab))

	rm.deallocate(lab)
	assert.Equal(t, 1, rm.canAllocate(lab, 1))
	require.NoError(t, rm.allocate(lab))
	assert.Equal(t, 1, rm.allocatedVCPU)
}

func TestNativeGPU_CPUTypesAdmittedAlongside(t *testing.T) {
	t.Parallel()
	rm := newNativeGPUTestRM()
	lab := withNativeGPULab(rm)
	cpu := rm.instanceTypes["t3.micro"]

	require.NoError(t, rm.allocate(lab))
	// 8 vCPU - 1 for the lab instance leaves 7, so three 2 vCPU instances fit.
	assert.Equal(t, 3, rm.canAllocate(cpu, 10))
	for range 3 {
		require.NoError(t, rm.allocate(cpu))
	}
	assert.Error(t, rm.allocate(cpu), "the CPU budget still binds")
	rm.deallocate(cpu)
	assert.Zero(t, rm.canAllocate(lab, 1), "freeing CPU does not free the GPU slot")
}

// The lab slot shares the CPU and memory budget: with no budget left, a free
// slot is not enough.
func TestNativeGPU_BudgetStillBinds(t *testing.T) {
	t.Parallel()
	rm := newNativeGPUTestRM()
	lab := withNativeGPULab(rm)
	cpu := rm.instanceTypes["t3.micro"]

	for range 4 {
		require.NoError(t, rm.allocate(cpu))
	}
	assert.Zero(t, rm.canAllocate(lab, 1))
	assert.Zero(t, availableFor(rm, instancetypes.NativeGPULabTypeName))
	require.Error(t, rm.allocate(lab))
	assert.False(t, rm.nativeGPU.inUse, "a refused allocation takes no slot")
}

// A passthrough GPU reload replaces passthrough types only and leaves the lab
// type and its slot in place.
func TestNativeGPU_ReloadKeepsLabTypeOutOfThePassthroughPool(t *testing.T) {
	t.Parallel()
	rm := newNativeGPUTestRM()
	lab := withNativeGPULab(rm)
	rm.instanceTypes["g5.xlarge"] = gpuTypeForTest("g5.xlarge", 1)

	rm.reloadGPUTypes(nil, nil, nil)

	assert.NotContains(t, rm.instanceTypes, "g5.xlarge")
	assert.Contains(t, rm.instanceTypes, instancetypes.NativeGPULabTypeName)
	assert.Nil(t, rm.gpuManager)
	assert.Equal(t, 1, rm.canAllocate(lab, 1), "admission does not read the passthrough pool")
}
