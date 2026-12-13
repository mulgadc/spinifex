package guestctr_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/guestctr"
)

func validParams() guestctr.Params {
	id := "i-0123456789abcdef0"
	return guestctr.Params{
		InstanceID:  id,
		CPUs:        []int{2, 3},
		MemoryBytes: 8 << 30,
		UIDBase:     guestctr.UIDBaseFor(id),
		Hostname:    "ip-172-31-0-4",
		NBDSocket:   "vol-1.sock",
		VethPeer:    guestctr.VethPeerName(id),
		MAC:         "02:00:00:aa:bb:cc",
		MTU:         1500,
		SMBIOSUUID:  "ec2a1b2c-0000-1111-2222-333344445555",
	}
}

func TestValidateRejectsValuesRootMustNotTrust(t *testing.T) {
	cases := map[string]func(*guestctr.Params){
		"other instance":      func(p *guestctr.Params) { p.InstanceID = "i-00000000" },
		"cpu past host":       func(p *guestctr.Params) { p.CPUs = []int{4} },
		"repeated cpu":        func(p *guestctr.Params) { p.CPUs = []int{1, 1} },
		"tiny memory":         func(p *guestctr.Params) { p.MemoryBytes = 1 << 20 },
		"uid base below 2^30": func(p *guestctr.Params) { p.UIDBase = 0 },
		"unaligned uid base":  func(p *guestctr.Params) { p.UIDBase = guestctr.UIDBaseFor(p.InstanceID) + 1 },
		"socket path escape":  func(p *guestctr.Params) { p.NBDSocket = "../../etc/shadow" },
		"socket with slash":   func(p *guestctr.Params) { p.NBDSocket = "a/b.sock" },
		"foreign veth":        func(p *guestctr.Params) { p.VethPeer = "eth0" },
		"multicast mac":       func(p *guestctr.Params) { p.MAC = "01:00:5e:00:00:01" },
		"hostname flag":       func(p *guestctr.Params) { p.Hostname = "-x" },
		"mtu too big":         func(p *guestctr.Params) { p.MTU = 65536 },
		"non-ec2 uuid":        func(p *guestctr.Params) { p.SMBIOSUUID = "12345678-0000-1111-2222-333344445555" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := validParams()
			mutate(&p)
			if err := p.Validate(validParams().InstanceID, 4); err == nil {
				t.Fatalf("Validate accepted %+v", p)
			}
		})
	}
	p := validParams()
	if err := p.Validate(p.InstanceID, 4); err != nil {
		t.Fatalf("Validate rejected valid params: %v", err)
	}
}

func TestReadParamsRefusesUnknownFieldsAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	p := validParams()
	if err := guestctr.WriteParams(dir, p); err != nil {
		t.Fatal(err)
	}
	path := guestctr.ParamsPath(dir, p.InstanceID)
	if _, err := guestctr.ReadParams(path, p.InstanceID, 4); err != nil {
		t.Fatalf("ReadParams: %v", err)
	}

	extra := filepath.Join(dir, "extra.json")
	if err := os.WriteFile(extra, []byte(`{"instance_id":"i-0123456789abcdef0","hooks":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := guestctr.ReadParams(extra, p.InstanceID, 4); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("ReadParams with unknown field: err = %v", err)
	}

	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := guestctr.ReadParams(link, p.InstanceID, 4); err == nil {
		t.Fatal("ReadParams followed a symlink")
	}
}

func TestUIDBaseForStaysInRange(t *testing.T) {
	for _, id := range []string{"i-00000000", "i-ffffffffffffffffe", "i-0123456789abcdef0"} {
		b := guestctr.UIDBaseFor(id)
		if b < guestctr.UIDBaseMin || b%guestctr.IDMapSize != 0 || uint64(b)+guestctr.IDMapSize > 1<<31 {
			t.Fatalf("UIDBaseFor(%s) = %d out of range", id, b)
		}
	}
}

func TestBuildSpecNamesNoHookAndAppliesLimits(t *testing.T) {
	p := validParams()
	spec := guestctr.BuildSpec(p, guestctr.SpecInput{
		RootFS: "/r", UserNS: "/ns/u", NetNS: "/run/netns/x", DMIDir: "/d",
		GPUDevices: []guestctr.DeviceNode{{Path: "/dev/nvidia0", Major: 195, Minor: 0}},
		GPUBinds:   []guestctr.Bind{{Source: "/usr/bin/nvidia-smi", Destination: "/usr/bin/nvidia-smi"}},
	})
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["hooks"]; ok {
		t.Fatal("spec has a hooks field")
	}
	if spec.Linux.Resources.CPU.Cpus != "2,3" || spec.Linux.Resources.Memory.Limit != 8<<30 {
		t.Fatalf("limits = %+v", spec.Linux.Resources)
	}
	var sawUser, sawNet bool
	for _, ns := range spec.Linux.Namespaces {
		sawUser = sawUser || (ns.Type == "user" && ns.Path == "/ns/u")
		sawNet = sawNet || (ns.Type == "network" && ns.Path == "/run/netns/x")
	}
	if !sawUser || !sawNet {
		t.Fatalf("namespaces = %+v", spec.Linux.Namespaces)
	}
	for _, m := range spec.Mounts {
		if m.Destination == "/usr/bin/nvidia-smi" && !strings.Contains(strings.Join(m.Options, ","), "ro") {
			t.Fatalf("GPU bind is writable: %+v", m)
		}
	}
}

const cdiFixture = `
cdiVersion: 0.5.0
kind: nvidia.com/gpu
containerEdits:
  deviceNodes:
  - path: /dev/nvidiactl
  mounts:
  - hostPath: /usr/lib/libcuda.so.580
    containerPath: /usr/lib/libcuda.so.580
  - hostPath: /run/nvidia-persistenced/socket
    containerPath: /run/nvidia-persistenced/socket
  hooks:
  - hookName: createContainer
    path: /usr/bin/nvidia-cdi-hook
devices:
- name: "0"
  containerEdits:
    deviceNodes:
    - path: /dev/nvidia0
- name: all
  containerEdits:
    deviceNodes:
    - path: /dev/nvidia0
`

func TestParseGPUEditsDropsPersistencedAndTakesAll(t *testing.T) {
	var gotMounted map[string]string
	edits, err := guestctr.ParseGPUEdits([]byte(cdiFixture), func(m map[string]string) []guestctr.Bind {
		gotMounted = m
		return []guestctr.Bind{{Source: "/usr/lib/libcuda.so.580", Destination: "/usr/lib/libcuda.so.1"}}
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(edits.DeviceNodes, ",") != "/dev/nvidiactl,/dev/nvidia0" {
		t.Fatalf("device nodes = %v", edits.DeviceNodes)
	}
	if _, ok := gotMounted["/run/nvidia-persistenced/socket"]; ok {
		t.Fatal("persistenced socket was mounted")
	}
	if len(edits.Binds) != 2 || edits.Binds[1].Destination != "/usr/lib/libcuda.so.1" {
		t.Fatalf("binds = %+v", edits.Binds)
	}
}

func TestParseGPUEditsRejectsWrongKindOrNoAllDevice(t *testing.T) {
	none := func(map[string]string) []guestctr.Bind { return nil }
	if _, err := guestctr.ParseGPUEdits([]byte("kind: other.com/x\ndevices: [{name: all}]\n"), none); err == nil {
		t.Fatal("accepted a non-GPU kind")
	}
	if _, err := guestctr.ParseGPUEdits([]byte("kind: nvidia.com/gpu\ndevices: [{name: \"0\"}]\n"), none); err == nil {
		t.Fatal("accepted a spec with no all device")
	}
}

func TestResolveSonameLinksBindsTargetAtLinkPath(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "libcuda.so.580.1")
	if err := os.WriteFile(target, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("libcuda.so.580.1", filepath.Join(dir, "libcuda.so.1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent", filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	got := guestctr.ResolveSonameLinks(map[string]string{target: target})
	if len(got) != 1 || got[0].Destination != filepath.Join(dir, "libcuda.so.1") || got[0].Source != target {
		t.Fatalf("links = %+v", got)
	}
}

func TestLoadGPUEditsTakesTheFirstSpecFound(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "etc.yaml")
	if _, err := guestctr.LoadGPUEditsFrom([]string{missing}); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("no spec: err = %v", err)
	}
	found := filepath.Join(dir, "run.yaml")
	if err := os.WriteFile(found, []byte(cdiFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	edits, err := guestctr.LoadGPUEditsFrom([]string{missing, found})
	if err != nil || len(edits.DeviceNodes) != 2 {
		t.Fatalf("LoadGPUEdits = %+v, %v", edits, err)
	}
	if _, err := guestctr.LoadGPUEditsFrom([]string{dir}); err == nil {
		t.Fatal("read a directory as a CDI spec")
	}
}
