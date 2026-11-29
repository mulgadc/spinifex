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
	"path/filepath"
	"strconv"
)

// DefaultPath is on tmpfs in a directory group spinifex can read, so the
// daemon can write it and viperblockd can read it.
const DefaultPath = "/run/spinifex/predastore-gates.json"

// fileMode lets group spinifex, which viperblockd runs in, read the list.
const fileMode = 0o640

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

// Write replaces the list at path atomically.
func Write(path string, gates []string) error {
	data, err := json.Marshal(file{Gates: gates})
	if err != nil {
		return fmt.Errorf("encode S3 gate list: %w", err)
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
// then uses its own gate only.
func Read(path string) ([]string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path is a fixed runtime path or a test's temp file
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read S3 gate list: %w", err)
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("decode S3 gate list %s: %w", path, err)
	}
	return f.Gates, nil
}
