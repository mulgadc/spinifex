package instancetypes

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGPUVendorForType(t *testing.T) {
	tests := []struct {
		instanceType string
		wantVendor   string
	}{
		{"g5.xlarge", "nvidia"},
		{"p4d.xlarge", "nvidia"},
		{"gb10.small", "nvidia"},
		{"m5.large", ""},
		{"", ""},
		// Both name a shape, not a family; the vendor comes from discovery.
		{"gpu.8x4c", ""},
		{"mig.1g.10gb", ""},
	}
	for _, tc := range tests {
		t.Run(tc.instanceType, func(t *testing.T) {
			assert.Equal(t, tc.wantVendor, GPUVendorForType(tc.instanceType))
		})
	}
}

// A false answer routes ECS and EKS to the non-GPU AMI, which boots the node
// with its GPUs passed through and no driver. The vendor being unknowable from
// the name is not a reason to call these types CPU-only.
func TestIsGPUTypeName(t *testing.T) {
	tests := []struct {
		instanceType string
		want         bool
	}{
		{"g5.xlarge", true},
		{"p4d.xlarge", true},
		{"gb10.2xlarge", true},
		{"m5.large", false},
		{"", false},
		{"gpu.1x2c", true},
		{"gpu.8x8c", true},
		{"mig.1g.10gb", true},
	}
	for _, tc := range tests {
		t.Run(tc.instanceType, func(t *testing.T) {
			assert.Equal(t, tc.want, IsGPUTypeName(tc.instanceType))
		})
	}
}

// The GB10 is shared by gb10.* guests, so discovery must not claim it for
// passthrough as a known PCI GPU model.
func TestGB10IsNotAPassthroughModel(t *testing.T) {
	vendor, device, _ := strings.Cut(gb10PCIID, ":")
	assert.Nil(t, GPUModelForVendorDevice(strings.TrimPrefix(vendor, "0x"), strings.TrimPrefix(device, "0x")))
}
