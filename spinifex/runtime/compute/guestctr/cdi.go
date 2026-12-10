package guestctr

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"go.yaml.in/yaml/v3"
)

// CDISpecPaths are where nvidia-ctk writes the host CDI spec.
var CDISpecPaths = []string{"/etc/cdi/nvidia.yaml", "/var/run/cdi/nvidia.yaml"}

type cdiSpec struct {
	Kind           string      `yaml:"kind"`
	ContainerEdits cdiEdits    `yaml:"containerEdits"`
	Devices        []cdiDevice `yaml:"devices"`
}

type cdiDevice struct {
	Name           string   `yaml:"name"`
	ContainerEdits cdiEdits `yaml:"containerEdits"`
}

type cdiEdits struct {
	DeviceNodes []struct {
		Path string `yaml:"path"`
	} `yaml:"deviceNodes"`
	Mounts []struct {
		HostPath      string `yaml:"hostPath"`
		ContainerPath string `yaml:"containerPath"`
	} `yaml:"mounts"`
}

// GPUEdits is what the guest gets from the host CDI spec. Hooks are never
// read: a soname link is a second read-only bind of the same host file.
type GPUEdits struct {
	DeviceNodes []string
	Binds       []Bind
}

// Bind is a read-only bind mount of a host file into the guest.
type Bind struct {
	Source      string
	Destination string
}

// LoadGPUEdits reads the first CDI spec found and takes the edits of the
// "all" device plus the common edits.
func LoadGPUEdits() (GPUEdits, error) { return loadGPUEdits(CDISpecPaths) }

func loadGPUEdits(specPaths []string) (GPUEdits, error) {
	for _, p := range specPaths {
		data, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return GPUEdits{}, err
		}
		return parseGPUEdits(data, resolveSonameLinks)
	}
	return GPUEdits{}, fmt.Errorf("no CDI spec in %v", specPaths)
}

func parseGPUEdits(data []byte, links func(map[string]string) []Bind) (GPUEdits, error) {
	var spec cdiSpec
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return GPUEdits{}, fmt.Errorf("parse CDI spec: %w", err)
	}
	if spec.Kind != "nvidia.com/gpu" {
		return GPUEdits{}, fmt.Errorf("CDI kind %q is not nvidia.com/gpu", spec.Kind)
	}
	edits := []cdiEdits{spec.ContainerEdits}
	found := false
	for _, d := range spec.Devices {
		if d.Name == "all" {
			edits = append(edits, d.ContainerEdits)
			found = true
		}
	}
	if !found {
		return GPUEdits{}, fmt.Errorf("CDI spec has no \"all\" device")
	}
	var out GPUEdits
	mounted := map[string]string{}
	for _, e := range edits {
		for _, n := range e.DeviceNodes {
			out.DeviceNodes = append(out.DeviceNodes, n.Path)
		}
		for _, m := range e.Mounts {
			// The persistenced socket is a host daemon's control socket.
			if filepath.Dir(m.HostPath) == "/run/nvidia-persistenced" {
				continue
			}
			out.Binds = append(out.Binds, Bind{Source: m.HostPath, Destination: m.ContainerPath})
			mounted[m.HostPath] = m.ContainerPath
		}
	}
	out.Binds = append(out.Binds, links(mounted)...)
	return out, nil
}

// resolveSonameLinks finds host symlinks next to each mounted library that
// resolve to it (libcuda.so.1 -> libcuda.so.580.x) and binds the target file
// at the link path, which stands in for ldconfig in the guest.
func resolveSonameLinks(mounted map[string]string) []Bind {
	targets := map[string]bool{}
	dirs := map[string]bool{}
	for host := range mounted {
		if r, err := filepath.EvalSymlinks(host); err == nil {
			targets[r] = true
		}
		dirs[filepath.Dir(host)] = true
	}
	var out []Bind
	for d := range dirs {
		entries, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, e := range entries {
			p := filepath.Join(d, e.Name())
			if e.Type()&os.ModeSymlink == 0 {
				continue
			}
			if _, isMount := mounted[p]; isMount {
				continue
			}
			r, err := filepath.EvalSymlinks(p)
			if err != nil || !targets[r] {
				continue
			}
			out = append(out, Bind{Source: r, Destination: p})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Destination < out[j].Destination })
	return out
}
