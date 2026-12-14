package instancetypes_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/ec2/instancetypes"
)

func addPCIDevice(t *testing.T, root, name, vendor, device string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for file, v := range map[string]string{"vendor": vendor, "device": device} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHasPCIDeviceMatchesVendorAndDevice(t *testing.T) {
	root := t.TempDir()
	addPCIDevice(t, root, "0000:00:01.0", "0x10de", "0x2330")
	if instancetypes.HasPCIDevice(root, instancetypes.GB10PCIID) {
		t.Fatal("an H100 matched the GB10 ID")
	}
	addPCIDevice(t, root, "000f:01:00.0", "0x10de", "0x2e12")
	if !instancetypes.HasPCIDevice(root, instancetypes.GB10PCIID) {
		t.Fatal("the GB10 was not found")
	}
	if instancetypes.HasPCIDevice(filepath.Join(root, "missing"), instancetypes.GB10PCIID) {
		t.Fatal("an unreadable PCI root matched")
	}
}

func TestGB10TypesAreArm64ContainerTypesThatClaimNoGPU(t *testing.T) {
	types := instancetypes.GenerateGB10Types()
	if len(types) == 0 {
		t.Fatal("no gb10 types")
	}
	for name, info := range types {
		if !instancetypes.IsContainerTypeName(name) {
			t.Fatalf("%s is not a container type", name)
		}
		if instancetypes.IsGPUType(info) {
			t.Fatalf("%s would claim a GPU from the passthrough pool", name)
		}
		if a := info.ProcessorInfo.SupportedArchitectures; len(a) != 1 || *a[0] != "arm64" {
			t.Fatalf("%s architectures = %v, want arm64 only", name, a)
		}
		if info.NetworkInfo == nil {
			t.Fatalf("%s has no network info", name)
		}
	}
	if instancetypes.IsContainerTypeName("g5.xlarge") {
		t.Fatal("g5.xlarge taken for a container type")
	}
}

// TestGB10ReadyNeedsEveryPart builds a ready host and takes one part away at a time.
func TestGB10ReadyNeedsEveryPart(t *testing.T) {
	type host struct {
		pciRoot, helper string
		cdi             []string
	}
	ready := func(t *testing.T) host {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "runc"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		h := host{pciRoot: t.TempDir(), helper: filepath.Join(t.TempDir(), "spx-guest-ctl")}
		addPCIDevice(t, h.pciRoot, "000f:01:00.0", "0x10de", "0x2e12")
		cdi := filepath.Join(t.TempDir(), "nvidia.yaml")
		for _, f := range []string{cdi, h.helper} {
			if err := os.WriteFile(f, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		h.cdi = []string{filepath.Join(t.TempDir(), "missing.yaml"), cdi}
		return h
	}
	cases := map[string]func(t *testing.T, h *host){
		"no runc":         func(t *testing.T, _ *host) { t.Setenv("PATH", t.TempDir()) },
		"no guest helper": func(_ *testing.T, h *host) { h.helper += ".missing" },
		"no CDI spec":     func(_ *testing.T, h *host) { h.cdi = h.cdi[:1] },
		"no GB10": func(t *testing.T, h *host) {
			h.pciRoot = t.TempDir()
			addPCIDevice(t, h.pciRoot, "0000:00:01.0", "0x10de", "0x2330")
		},
	}
	for name, remove := range cases {
		t.Run(name, func(t *testing.T) {
			h := ready(t)
			remove(t, &h)
			if instancetypes.GB10Ready(h.pciRoot, h.helper, h.cdi) {
				t.Fatal("a host without every part offered gb10 types")
			}
		})
	}
	t.Run("ready", func(t *testing.T) {
		h := ready(t)
		if !instancetypes.GB10Ready(h.pciRoot, h.helper, h.cdi) {
			t.Fatal("a ready GB10 host offered no gb10 types")
		}
	})
}
