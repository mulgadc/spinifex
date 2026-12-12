// Package guestctr runs a GB10 instance as a system container under runc.
// The daemon writes only a Params file; the root-run steps in this package
// check it and build the OCI bundle from a fixed template.
package guestctr

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const (
	// StateRoot holds root-owned state for each guest: the bundle, mount points and runc state.
	StateRoot = "/run/spinifex-guest"
	// CgroupParent is the cgroup v2 directory under which each guest gets its own cgroup.
	CgroupParent = "/sys/fs/cgroup/spinifex-guest"
	// NBDSocketDir is where viperblockd creates NBD Unix sockets.
	NBDSocketDir = "/run/spinifex/nbd"
	// IDMapSize is the number of host uids and gids mapped into each guest.
	IDMapSize = 65536

	uidBaseMin  = 1 << 30
	uidSlots    = 1 << 14
	paramsLimit = 64 << 10
	minMemory   = 256 << 20
	maxMemory   = 1 << 40
)

var (
	instanceIDRe = regexp.MustCompile(`^i-[0-9a-f]{8,17}$`)
	hostnameRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	socketNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	uuidRe       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// Params is everything the daemon may choose for a guest. Each field is
// checked by Validate before root uses it.
type Params struct {
	InstanceID  string `json:"instance_id"`
	CPUs        []int  `json:"cpus"`
	MemoryBytes int64  `json:"memory_bytes"`
	UIDBase     uint32 `json:"uid_base"`
	Hostname    string `json:"hostname"`
	NBDSocket   string `json:"nbd_socket"`
	VethPeer    string `json:"veth_peer"`
	MAC         string `json:"mac"`
	MTU         int    `json:"mtu"`
	SMBIOSUUID  string `json:"smbios_uuid"`
}

// ValidInstanceID reports whether id has the shape of an instance ID.
func ValidInstanceID(id string) bool { return instanceIDRe.MatchString(id) }

// ParamsPath is the daemon-written parameter file for id under runtimeDir.
func ParamsPath(runtimeDir, id string) string {
	return filepath.Join(runtimeDir, "guests", id, "params.json")
}

// NetnsName is the name of the guest's network namespace under /run/netns.
func NetnsName(id string) string { return "spx-" + id }

// VethPeerName is the guest end of the veth pair before it moves into the guest.
func VethPeerName(id string) string {
	name := "vg" + strings.TrimPrefix(id, "i-")
	if len(name) > 15 {
		name = name[:15]
	}
	return name
}

// ENIPeerName is the guest end of the veth pair of the hot-plugged interface
// in slot, before it moves into the guest.
func ENIPeerName(id string, slot int) string {
	name := fmt.Sprintf("ve%d%s", slot, strings.TrimPrefix(id, "i-"))
	if len(name) > 15 {
		name = name[:15]
	}
	return name
}

// UIDBaseFor gives each instance a 65536-id range in [2^30, 2^31), chosen by
// a hash of the instance ID.
func UIDBaseFor(id string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return uidBaseMin + (h.Sum32()%uidSlots)*IDMapSize
}

// Validate rejects any value that is not one the daemon would write for id.
func (p *Params) Validate(id string, hostCPUs int) error {
	if !ValidInstanceID(id) || p.InstanceID != id {
		return fmt.Errorf("instance_id %q does not match %q", p.InstanceID, id)
	}
	if len(p.CPUs) == 0 || len(p.CPUs) > hostCPUs {
		return fmt.Errorf("cpus: %d entries for %d host CPUs", len(p.CPUs), hostCPUs)
	}
	seen := make(map[int]bool, len(p.CPUs))
	for _, c := range p.CPUs {
		if c < 0 || c >= hostCPUs || seen[c] {
			return fmt.Errorf("cpus: invalid or repeated CPU %d", c)
		}
		seen[c] = true
	}
	if p.MemoryBytes < minMemory || p.MemoryBytes > maxMemory {
		return fmt.Errorf("memory_bytes %d out of range", p.MemoryBytes)
	}
	if p.UIDBase < uidBaseMin || p.UIDBase%IDMapSize != 0 || uint64(p.UIDBase)+IDMapSize > 1<<31 {
		return fmt.Errorf("uid_base %d out of range", p.UIDBase)
	}
	if !hostnameRe.MatchString(p.Hostname) {
		return fmt.Errorf("hostname %q is not a DNS label", p.Hostname)
	}
	if !socketNameRe.MatchString(p.NBDSocket) || strings.Contains(p.NBDSocket, "..") {
		return fmt.Errorf("nbd_socket %q is not a plain file name", p.NBDSocket)
	}
	if p.VethPeer != VethPeerName(id) {
		return fmt.Errorf("veth_peer %q is not %q", p.VethPeer, VethPeerName(id))
	}
	if mac, err := net.ParseMAC(p.MAC); err != nil || len(mac) != 6 || mac[0]&1 == 1 {
		return fmt.Errorf("mac %q is not a unicast MAC-48", p.MAC)
	}
	if p.MTU < 576 || p.MTU > 9216 {
		return fmt.Errorf("mtu %d out of range", p.MTU)
	}
	if !uuidRe.MatchString(p.SMBIOSUUID) || !strings.HasPrefix(p.SMBIOSUUID, "ec2") {
		return fmt.Errorf("smbios_uuid %q is not an ec2 UUID", p.SMBIOSUUID)
	}
	return nil
}

// ReadParams reads and validates the parameter file without following a
// symlink at the last path element.
func ReadParams(path, id string, hostCPUs int) (Params, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return Params{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, paramsLimit+1))
	if err != nil {
		return Params{}, err
	}
	if len(data) > paramsLimit {
		return Params{}, errors.New("params file too large")
	}
	var p Params
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return Params{}, fmt.Errorf("decode params: %w", err)
	}
	if err := p.Validate(id, hostCPUs); err != nil {
		return Params{}, err
	}
	return p, nil
}

// WriteParams writes p atomically for the daemon.
func WriteParams(runtimeDir string, p Params) error {
	path := ParamsPath(runtimeDir, p.InstanceID)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o640); err != nil { //nolint:gosec // root-run prepare reads it; the daemon group owns it
		return err
	}
	return os.Rename(tmp, path)
}
