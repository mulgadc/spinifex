package guestctr

import (
	"fmt"
	"strconv"
	"strings"
)

// The OCI types below carry only the fields this template sets. There is
// deliberately no Hooks field, so no bundle built here can name a hook.

type ociSpec struct {
	Version  string     `json:"ociVersion"`
	Process  ociProcess `json:"process"`
	Root     ociRoot    `json:"root"`
	Hostname string     `json:"hostname"`
	Mounts   []ociMount `json:"mounts"`
	Linux    ociLinux   `json:"linux"`
}

type ociProcess struct {
	Terminal     bool            `json:"terminal"`
	User         ociUser         `json:"user"`
	Args         []string        `json:"args"`
	Env          []string        `json:"env"`
	Cwd          string          `json:"cwd"`
	Capabilities ociCapabilities `json:"capabilities"`
}

type ociUser struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

type ociCapabilities struct {
	Bounding  []string `json:"bounding"`
	Effective []string `json:"effective"`
	Permitted []string `json:"permitted"`
}

type ociRoot struct {
	Path     string `json:"path"`
	Readonly bool   `json:"readonly"`
}

type ociMount struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type"`
	Source      string   `json:"source"`
	Options     []string `json:"options,omitempty"`
}

type ociLinux struct {
	Namespaces    []ociNamespace `json:"namespaces"`
	Devices       []ociDevice    `json:"devices"`
	CgroupsPath   string         `json:"cgroupsPath"`
	Resources     ociResources   `json:"resources"`
	MaskedPaths   []string       `json:"maskedPaths"`
	ReadonlyPaths []string       `json:"readonlyPaths"`
}

type ociNamespace struct {
	Type string `json:"type"`
	Path string `json:"path,omitempty"`
}

type ociDevice struct {
	Path     string `json:"path"`
	Type     string `json:"type"`
	Major    int64  `json:"major"`
	Minor    int64  `json:"minor"`
	FileMode uint32 `json:"fileMode"`
	UID      uint32 `json:"uid"`
	GID      uint32 `json:"gid"`
}

type ociResources struct {
	Devices []ociDeviceRule `json:"devices"`
	Memory  ociMemory       `json:"memory"`
	CPU     ociCPU          `json:"cpu"`
	Pids    ociPids         `json:"pids"`
}

type ociDeviceRule struct {
	Allow  bool   `json:"allow"`
	Type   string `json:"type,omitempty"`
	Major  *int64 `json:"major,omitempty"`
	Minor  *int64 `json:"minor,omitempty"`
	Access string `json:"access"`
}

type ociMemory struct {
	Limit int64 `json:"limit"`
	Swap  int64 `json:"swap"`
}

type ociCPU struct {
	Cpus string `json:"cpus"`
}

type ociPids struct {
	Limit int64 `json:"limit"`
}

// DeviceNode is a host character device with its numbers.
type DeviceNode struct {
	Path         string
	Major, Minor int64
}

// SpecInput is what BuildSpec needs beyond Params, all chosen by root.
type SpecInput struct {
	RootFS     string
	UserNS     string
	NetNS      string
	DMIDir     string
	GPUDevices []DeviceNode
	GPUBinds   []Bind
}

var guestCaps = []string{
	"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_DAC_READ_SEARCH", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL",
	"CAP_SETGID", "CAP_SETUID", "CAP_SETPCAP", "CAP_NET_BIND_SERVICE", "CAP_NET_RAW", "CAP_NET_ADMIN",
	"CAP_SYS_CHROOT", "CAP_MKNOD", "CAP_AUDIT_WRITE", "CAP_SETFCAP", "CAP_SYS_ADMIN", "CAP_SYS_PTRACE",
	"CAP_SYS_RESOURCE", "CAP_SYS_NICE", "CAP_IPC_LOCK", "CAP_LINUX_IMMUTABLE", "CAP_SYS_BOOT",
}

// dmiFiles are the DMI attributes cloud-init reads to pick the Ec2 data source.
var dmiFiles = []string{"sys_vendor", "product_name", "product_uuid", "product_serial", "chassis_asset_tag", "board_asset_tag"}

// DMIValues are the EC2 values QEMU gives in SMBIOS, keyed by DMI file name.
func DMIValues(p Params) map[string]string {
	return map[string]string{
		"sys_vendor":        "Amazon EC2",
		"product_name":      "gb10",
		"product_uuid":      p.SMBIOSUUID,
		"product_serial":    p.SMBIOSUUID,
		"chassis_asset_tag": "Amazon EC2",
		"board_asset_tag":   p.InstanceID,
	}
}

func i64(v int64) *int64 { return &v }

// CPUList formats CPUs as a cpuset list ("4,5,6").
func CPUList(cpus []int) string {
	parts := make([]string, len(cpus))
	for i, c := range cpus {
		parts[i] = strconv.Itoa(c)
	}
	return strings.Join(parts, ",")
}

// BuildSpec builds the OCI spec for p from the fixed template.
func BuildSpec(p Params, in SpecInput) ociSpec {
	ro := []string{"rbind", "ro", "nosuid", "nodev", "rprivate"}
	mounts := []ociMount{
		{Destination: "/proc", Type: "proc", Source: "proc"},
		{Destination: "/dev", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "strictatime", "mode=755", "size=65536k"}},
		{Destination: "/dev/pts", Type: "devpts", Source: "devpts", Options: []string{"nosuid", "noexec", "newinstance", "ptmxmode=0666", "mode=0620"}},
		{Destination: "/dev/shm", Type: "tmpfs", Source: "shm", Options: []string{"nosuid", "noexec", "nodev", "mode=1777"}},
		{Destination: "/dev/mqueue", Type: "mqueue", Source: "mqueue", Options: []string{"nosuid", "noexec", "nodev"}},
		{Destination: "/sys", Type: "sysfs", Source: "sysfs", Options: []string{"nosuid", "noexec", "nodev", "ro"}},
		{Destination: "/sys/fs/cgroup", Type: "cgroup", Source: "cgroup", Options: []string{"nosuid", "noexec", "nodev", "relatime", "rw"}},
		{Destination: "/run", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev", "mode=755"}},
		{Destination: "/run/lock", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev", "noexec"}},
		{Destination: "/tmp", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev"}},
	}
	for _, f := range dmiFiles {
		mounts = append(mounts, ociMount{Destination: "/sys/class/dmi/id/" + f, Type: "bind", Source: in.DMIDir + "/" + f, Options: ro})
	}
	// cloud-init ignores DMI in a container; an ec2 hypervisor UUID is what
	// identifies AWS to it there, and so turns on its IMDSv2 token requests.
	mounts = append(mounts, ociMount{Destination: "/sys/hypervisor", Type: "bind", Source: in.DMIDir + "/hypervisor", Options: ro})
	for _, b := range in.GPUBinds {
		mounts = append(mounts, ociMount{Destination: b.Destination, Type: "bind", Source: b.Source, Options: ro})
	}

	rules := []ociDeviceRule{{Allow: false, Access: "rwm"}}
	for _, d := range [][2]int64{{1, 3}, {1, 5}, {1, 7}, {1, 8}, {1, 9}, {5, 0}, {5, 1}, {5, 2}} {
		rules = append(rules, ociDeviceRule{Allow: true, Type: "c", Major: i64(d[0]), Minor: i64(d[1]), Access: "rwm"})
	}
	rules = append(rules, ociDeviceRule{Allow: true, Type: "c", Major: i64(136), Access: "rwm"})
	var devices []ociDevice
	for _, d := range in.GPUDevices {
		devices = append(devices, ociDevice{Path: d.Path, Type: "c", Major: d.Major, Minor: d.Minor, FileMode: 0o666})
		rules = append(rules, ociDeviceRule{Allow: true, Type: "c", Major: i64(d.Major), Minor: i64(d.Minor), Access: "rwm"})
	}

	return ociSpec{
		Version: "1.2.0",
		Process: ociProcess{
			Terminal: true,
			// In a container, systemd and cloud-init read these as the kernel
			// command line. ci.ds selects Ec2, which is skipped in containers;
			// ip= is a DHCP fallback, as a veth has no permanent MAC to match.
			Args: []string{"/sbin/init", "systemd.mask=systemd-remount-fs.service", "ci.ds=Ec2", "ip=eth0:dhcp"},
			Env:  []string{"container=spinifex", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
			Cwd:  "/",
			Capabilities: ociCapabilities{
				Bounding: guestCaps, Effective: guestCaps, Permitted: guestCaps,
			},
		},
		Root:     ociRoot{Path: in.RootFS},
		Hostname: p.Hostname,
		Mounts:   mounts,
		Linux: ociLinux{
			Namespaces: []ociNamespace{
				{Type: "pid"}, {Type: "ipc"}, {Type: "uts"}, {Type: "mount"}, {Type: "cgroup"},
				{Type: "user", Path: in.UserNS}, {Type: "network", Path: in.NetNS},
			},
			Devices:     devices,
			CgroupsPath: fmt.Sprintf("/spinifex-guest/%s", p.InstanceID),
			Resources: ociResources{
				Devices: rules,
				Memory:  ociMemory{Limit: p.MemoryBytes, Swap: p.MemoryBytes},
				CPU:     ociCPU{Cpus: CPUList(p.CPUs)},
				Pids:    ociPids{Limit: 32768},
			},
			MaskedPaths:   []string{"/proc/kcore", "/proc/keys", "/proc/timer_list", "/sys/firmware"},
			ReadonlyPaths: []string{"/proc/bus", "/proc/fs", "/proc/irq", "/proc/sysrq-trigger"},
		},
	}
}
