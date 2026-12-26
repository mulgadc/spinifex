package firstboot

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runGeneratedScript runs the generated firstboot script with its config and
// data paths moved under a temporary root and every external command stubbed.
// The hostnamectl stub records that the install-time setup began, then stops
// the script. It returns the temporary root and whether that setup began.
func runGeneratedScript(t *testing.T, toml string) (string, bool) {
	t.Helper()
	root := t.TempDir()
	makeRootDirs(t, root)
	if err := Write(root, Config{Hostname: "node3", LANIP: "10.2.0.4", WANIP: "198.51.100.30"}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	script := readScript(t, root)

	sandbox := t.TempDir()
	etc := filepath.Join(sandbox, "etc/spinifex")
	data := filepath.Join(sandbox, "var/lib/spinifex")
	for _, d := range []string{etc, data} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if toml != "" {
		if err := os.WriteFile(filepath.Join(etc, "spinifex.toml"), []byte(toml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script = strings.ReplaceAll(script, "/etc/spinifex", etc)
	script = strings.ReplaceAll(script, "/var/lib/spinifex", data)

	bin := filepath.Join(sandbox, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	began := filepath.Join(sandbox, "setup-began")
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("hostnamectl", "touch "+began+"; exit 1")
	stub("systemctl", "exit 0")

	path := filepath.Join(sandbox, "firstboot.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", path)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	out, _ := cmd.CombinedOutput()
	_, err := os.Stat(began)
	t.Logf("script output:\n%s", out)
	return data, err == nil
}

const twoNodeTOML = `[nodes.node1]
host = "10.2.0.2"

[nodes.node1.viperblock]
compact_max_bytes_per_sec = 4194304

[nodes.node3]
host = "10.2.0.4"
`

// A node already formed into a multi-node cluster that has lost its done marker
// must not run the install-time single-node setup again: setup-ovn.sh would
// point ovn-controller at a local database and stop the node's datapath.
func TestGeneratedScriptSkipsFormedMultiNodeCluster(t *testing.T) {
	for _, tc := range []struct {
		name string
		toml string
	}{
		{"plain headers", twoNodeTOML},
		{"headers with spaces and comments", "[nodes.node1]  # primary\nhost = \"a\"\n\n[ nodes.node3 ]\nhost = \"c\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, began := runGeneratedScript(t, tc.toml)
			if began {
				t.Fatal("install-time setup ran on a node that is in a multi-node cluster")
			}
			if _, err := os.Stat(filepath.Join(data, ".firstboot-done")); err != nil {
				t.Errorf("done marker not written for a formed node: %v", err)
			}
		})
	}
}

// A single-node install, or a first boot that failed before formation, keeps
// retrying the setup: the formed-cluster check must not mark it complete.
func TestGeneratedScriptRunsSetupWhenNotFormed(t *testing.T) {
	for _, tc := range []struct {
		name string
		toml string
	}{
		{"no config yet", ""},
		{"single node", "[nodes.node1]\nhost = \"10.2.0.2\"\n\n[nodes.node1.viperblock]\nx = 1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, began := runGeneratedScript(t, tc.toml)
			if !began {
				t.Fatal("install-time setup did not run on a node that is not in a multi-node cluster")
			}
			if _, err := os.Stat(filepath.Join(data, ".firstboot-done")); err == nil {
				t.Error("done marker written although the setup stopped")
			}
		})
	}
}
