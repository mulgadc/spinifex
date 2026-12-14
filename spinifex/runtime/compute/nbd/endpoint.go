package nbd

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	hostprocess "github.com/mulgadc/spinifex/spinifex/runtime/host/process"
)

// GenerateSocketFile generates a socket file path for the given name.
// Deprecated: Use GenerateUniqueSocketFile for new code to ensure uniqueness.
func GenerateSocketFile(name string) (string, error) {
	if name == "" {
		return "", errors.New("name is required")
	}

	pidPath := hostprocess.RuntimeDir()

	if pidPath == "" {
		return "", errors.New("pid path is empty")
	}

	return filepath.Join(pidPath, fmt.Sprintf("%s.sock", name)), nil
}

// GenerateUniqueSocketFile generates a unique socket path with format nbd-{volname}-{unixnano}.sock.
func GenerateUniqueSocketFile(volname string) (string, error) {
	if volname == "" {
		return "", errors.New("volume name is required")
	}

	dir := NBDSocketDir()
	if dir == "" {
		return "", errors.New("nbd socket directory is empty")
	}

	timestamp := time.Now().UnixNano()
	filename := fmt.Sprintf("nbd-%s-%d.sock", volname, timestamp)
	return filepath.Join(dir, filename), nil
}

var systemdNBDDir atomic.Pointer[string]

func init() {
	dir := "/run/spinifex/nbd"
	systemdNBDDir.Store(&dir)
}

// SetNBDSocketDirForTest points NBDSocketDir at dir for one test, so a test
// never binds in the live socket directory of a host that runs spinifex.
func SetNBDSocketDirForTest(tb testing.TB, dir string) {
	tb.Helper()
	prev := systemdNBDDir.Swap(&dir)
	tb.Cleanup(func() { systemdNBDDir.Store(prev) })
}

// NBDSocketDir returns the NBD socket directory (/run/spinifex/nbd under systemd; RuntimeDir() as fallback).
func NBDSocketDir() string {
	if dir := *systemdNBDDir.Load(); dirExists(dir) {
		return dir
	}
	return hostprocess.RuntimeDir()
}

// FormatNBDSocketURI formats a socket path as an NBD URI
// (nbd+unix:///?socket=/path/to/socket.sock), the form libnbd, qemu and
// nbdkit all accept. QEMU's older nbd:unix: syntax is not a URI.
func FormatNBDSocketURI(socketPath string) string {
	return fmt.Sprintf("nbd+unix:///?socket=%s", socketPath)
}

// FormatNBDTCPURI formats a host:port as an NBD TCP URI (nbd://host:port).
func FormatNBDTCPURI(host string, port int) string {
	return "nbd://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// WaitForNBDReady polls until the NBD endpoint is reachable or timeout expires.
// Unix: checks existence on disk (avoids consuming the accept queue); TCP: dial-and-close.
func WaitForNBDReady(uri string, timeout time.Duration) error {
	serverType, path, host, port, err := ParseNBDURI(uri)
	if err != nil {
		return err
	}
	switch serverType {
	case "unix":
		return hostprocess.WaitForUnixSocket(path, timeout)
	case "inet":
		return waitForTCPListener(net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	default:
		return fmt.Errorf("unsupported NBD server type %q for uri %s", serverType, uri)
	}
}

func waitForTCPListener(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for tcp listener %s: %w", addr, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// cutNBDUnixSocket extracts the socket path from either the nbd+unix:// URI
// form or QEMU's legacy nbd:unix: filename form, reporting whether the URI
// named a Unix socket at all.
func cutNBDUnixSocket(nbdURI string) (string, bool) {
	if after, ok := strings.CutPrefix(nbdURI, "nbd:unix:"); ok {
		return after, true
	}
	if !strings.HasPrefix(nbdURI, "nbd+unix:") {
		return "", false
	}

	parsed, err := url.Parse(nbdURI)
	if err != nil {
		return "", true
	}
	return parsed.Query().Get("socket"), true
}

// ParseNBDURI parses an NBD URI into components: nbd+unix:///?socket=/path → ("unix", path);
// nbd://host:port → ("inet", host, port). The legacy nbd:unix:/path form is
// still accepted for state written by older daemons.
func ParseNBDURI(nbdURI string) (serverType, path, host string, port int, err error) {
	if socket, ok := cutNBDUnixSocket(nbdURI); ok {
		if socket == "" {
			return "", "", "", 0, fmt.Errorf("empty socket path in NBD URI: %s", nbdURI)
		}
		return "unix", socket, "", 0, nil
	}

	if after, ok := strings.CutPrefix(nbdURI, "nbd://"); ok {
		var portStr string
		host, portStr, err = net.SplitHostPort(after)
		if err != nil {
			return "", "", "", 0, fmt.Errorf("missing port in NBD TCP URI: %s", nbdURI)
		}
		port, err = strconv.Atoi(portStr)
		if err != nil {
			return "", "", "", 0, fmt.Errorf("invalid port in NBD URI: %s", nbdURI)
		}
		return "inet", "", host, port, nil
	}

	return "", "", "", 0, fmt.Errorf("unsupported NBD URI format: %s", nbdURI)
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false
	}
	if err != nil {
		return false
	}
	return info.IsDir()
}
