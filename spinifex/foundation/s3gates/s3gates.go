// Package s3gates is the list of peer S3 gates a node's viperblock fails over
// to when its own gate does not answer. The daemon renders it from the
// predastore topology and spinifex.toml; viperblockd reads it at each mount.
package s3gates

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
)

// DefaultPath is on tmpfs in a directory only the daemon can write and group
// spinifex, which viperblockd is in, can read.
const DefaultPath = "/run/spinifex/s3gates/predastore-gates.json"

// DefaultOwner is the user the daemon runs as, the only writer of the list.
const DefaultOwner = "spinifex-daemon"

const (
	fileMode = 0o640
	dirMode  = 0o750
)

// Gate is a peer predastore host that runs an S3 gate: the address other
// hosts dial on the cluster plane, and the gate's port.
type Gate struct {
	Addr string
	Port int
}

// Peer is another node's address pair from spinifex.toml.
type Peer struct {
	Host      string
	Advertise string
}

// Order returns the peer gate endpoints, most preferred first: every gate on
// its cluster address, then the WAN address of each spinifex peer that maps to
// one of those gates. A peer that maps to no gate is not listed.
func Order(gates []Gate, peers []Peer, self []string) []string {
	skip := make(map[string]bool, len(self))
	for _, s := range self {
		skip[s] = true
	}
	seen := map[string]bool{}
	var out []string
	add := func(addr string, port int) {
		if addr == "" || port <= 0 || skip[addr] {
			return
		}
		e := "https://" + net.JoinHostPort(addr, strconv.Itoa(port))
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	for _, g := range gates {
		add(g.Addr, g.Port)
	}
	for _, g := range gates {
		for _, p := range peers {
			switch g.Addr {
			case p.Host:
				add(p.Advertise, g.Port)
			case p.Advertise:
				add(p.Host, g.Port)
			}
		}
	}
	return out
}

type file struct {
	Gates []string `json:"gates"`
}

// Write replaces the list at path atomically, in a directory it makes
// writable by its owner only.
func Write(path string, gates []string) error {
	data, err := json.Marshal(file{Gates: gates})
	if err != nil {
		return fmt.Errorf("encode S3 gate list: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("write S3 gate list: %w", err)
	}
	if err := os.Chmod(dir, dirMode); err != nil {
		return fmt.Errorf("write S3 gate list: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".s3gates-*")
	if err != nil {
		return fmt.Errorf("write S3 gate list: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write S3 gate list: %w", err)
	}
	if err := tmp.Chmod(fileMode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write S3 gate list: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write S3 gate list: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write S3 gate list: %w", err)
	}
	return nil
}

// Read returns the list at path. A missing file is an empty list: the node
// then uses its own gate only. The file and its directory must be owned by
// owner (unchecked when empty) and writable by nobody else.
func Read(path, owner string) ([]string, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err := checkWriter(filepath.Dir(path), owner, true); err != nil {
		return nil, err
	}
	if err := checkWriter(path, owner, false); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read S3 gate list: %w", err)
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("decode S3 gate list %s: %w", path, err)
	}
	return f.Gates, nil
}

// checkWriter refuses a path that is a symlink, of the wrong type, writable by
// group or others, or not owned by owner.
func checkWriter(path, owner string, wantDir bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("check S3 gate list: %w", err)
	}
	if info.IsDir() != wantDir || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("S3 gate list path %s has the wrong type", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("S3 gate list path %s is writable by group or others", path)
	}
	if owner == "" {
		return nil
	}
	u, err := user.Lookup(owner)
	if err != nil {
		return fmt.Errorf("look up S3 gate list owner %s: %w", owner, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || strconv.FormatUint(uint64(st.Uid), 10) != u.Uid {
		return fmt.Errorf("S3 gate list path %s is not owned by %s", path, owner)
	}
	return nil
}
