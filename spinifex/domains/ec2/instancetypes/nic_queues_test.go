package instancetypes

import "testing"

// A guest NIC gets one queue pair per vCPU, so a type below 2 vCPUs exposes fewer
// queues than ENA's smallest. MIG profiles and the unknown fallback count too.
// System types and the 1 vCPU pico size, with its single queue pair, are exempt.
func TestCustomerFamilies_HaveAtLeastTwoVCPUs(t *testing.T) {
	for _, fam := range instanceFamilyDefs {
		for _, size := range fam.sizes {
			if IsSystemType(fam.name+"."+size.suffix) || size.suffix == "pico" {
				continue
			}
			if size.vcpus < 2 {
				t.Errorf("%s.%s has %d vCPU, want at least 2", fam.name, size.suffix, size.vcpus)
			}
		}
	}
	for _, tier := range builtinGPUTiers {
		if tier < 2 {
			t.Errorf("GPU tier of %d vCPU per GPU, want at least 2", tier)
		}
	}
	profiles := []string{"an-unknown-profile"}
	for name := range migHostResources {
		profiles = append(profiles, name)
	}
	for _, name := range profiles {
		if vcpus, _ := MIGHostResources(name); vcpus < 2 {
			t.Errorf("MIG profile %q resolves to %d vCPU, want at least 2", name, vcpus)
		}
	}
}
