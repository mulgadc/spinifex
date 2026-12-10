package instancetypes

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHasPCIDeviceMatchesVendorAndDevice(t *testing.T) {
	root := t.TempDir()
	add := func(name, vendor, device string) {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(dir, "vendor"), []byte(vendor+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "device"), []byte(device+"\n"), 0o644)
	}
	add("0000:00:01.0", "0x10de", "0x2330")
	if hasPCIDevice(root, gb10PCIID) {
		t.Fatal("an H100 matched the GB10 ID")
	}
	add("000f:01:00.0", "0x10de", "0x2e12")
	if !hasPCIDevice(root, gb10PCIID) {
		t.Fatal("the GB10 was not found")
	}
}

func TestGB10TypesAreNotPassthroughGPUTypes(t *testing.T) {
	for name, info := range GenerateGB10Types() {
		if !IsContainerTypeName(name) {
			t.Fatalf("%s is not a container type", name)
		}
		if IsGPUType(info) {
			t.Fatalf("%s would claim a GPU from the passthrough pool", name)
		}
	}
	if IsContainerTypeName("g5.xlarge") {
		t.Fatal("g5.xlarge taken for a container type")
	}
}

func TestGB10ReadyNeedsTheGuestHelper(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "runc"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	pci := filepath.Join(t.TempDir(), "000f:01:00.0")
	if err := os.MkdirAll(pci, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(pci, "vendor"), []byte("0x10de\n"), 0o644)
	_ = os.WriteFile(filepath.Join(pci, "device"), []byte("0x2e12\n"), 0o644)
	cdi := filepath.Join(t.TempDir(), "nvidia.yaml")
	_ = os.WriteFile(cdi, nil, 0o644)
	helper := filepath.Join(t.TempDir(), "spx-guest-ctl")

	if gb10Ready(filepath.Dir(pci), helper, []string{cdi}) {
		t.Fatal("a host with runc and CDI but no guest helper offered gb10 types")
	}
	_ = os.WriteFile(helper, nil, 0o755)
	if !gb10Ready(filepath.Dir(pci), helper, []string{cdi}) {
		t.Fatal("a ready GB10 host offered no gb10 types")
	}
}
