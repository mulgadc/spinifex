package s3gates

import (
	"os"
	"os/user"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOrder(t *testing.T) {
	gates := []Gate{{Addr: "10.10.8.4", Port: 8443}, {Addr: "10.10.8.5", Port: 8443}}
	cases := []struct {
		name  string
		peers []Peer
		self  []string
		want  []string
	}{
		{
			name:  "peer stanzas name only the advertise address: LAN tier only",
			peers: []Peer{{Host: "192.168.1.14"}, {Host: "192.168.1.15"}},
			want:  []string{"https://10.10.8.4:8443", "https://10.10.8.5:8443"},
		},
		{
			name: "split LAN and WAN: LAN first, then the WAN of each mapped peer",
			peers: []Peer{
				{Host: "10.10.8.5", Advertise: "192.168.1.15"},
				{Host: "10.10.8.4", Advertise: "192.168.1.14"},
			},
			want: []string{"https://10.10.8.4:8443", "https://10.10.8.5:8443", "https://192.168.1.14:8443", "https://192.168.1.15:8443"},
		},
		{
			name:  "a NATS-only peer maps to no gate and is not listed",
			peers: []Peer{{Host: "10.10.8.9", Advertise: "192.168.1.19"}, {Host: "10.10.8.4", Advertise: "192.168.1.14"}},
			want:  []string{"https://10.10.8.4:8443", "https://10.10.8.5:8443", "https://192.168.1.14:8443"},
		},
		{
			name:  "single-homed peers: nothing to add after the LAN tier",
			peers: []Peer{{Host: "10.10.8.4"}, {Host: "10.10.8.5", Advertise: "10.10.8.5"}},
			want:  []string{"https://10.10.8.4:8443", "https://10.10.8.5:8443"},
		},
		{
			name: "this node's own addresses are never listed",
			self: []string{"10.10.8.5"},
			want: []string{"https://10.10.8.4:8443"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, Order(gates, c.peers, c.self))
		})
	}
}

func TestWriteRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s3gates", "gates.json")

	got, err := Read(path, "")
	require.NoError(t, err, "a missing list is an empty list")
	require.Empty(t, got)

	want := []string{"https://10.10.8.4:8443", "https://[fd00::5]:8443"}
	require.NoError(t, Write(path, want))
	got, err = Read(path, "")
	require.NoError(t, err)
	require.Equal(t, want, got)

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(fileMode), info.Mode().Perm())

	require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
	_, err = Read(path, "")
	require.Error(t, err)
}

// A list another member of the group could have replaced is refused.
func TestReadRefusesAnUntrustedList(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "s3gates")
	path := filepath.Join(dir, "gates.json")
	require.NoError(t, Write(path, []string{"https://10.10.8.4:8443"}))
	me, err := user.Current()
	require.NoError(t, err)

	_, err = Read(path, me.Username)
	require.NoError(t, err, "a list owned by its expected writer must be read")

	require.NoError(t, os.Chmod(dir, 0o770))
	_, err = Read(path, "")
	require.Error(t, err, "a group-writable directory must be refused")
	require.NoError(t, os.Chmod(dir, dirMode))

	require.NoError(t, os.Chmod(path, 0o660))
	_, err = Read(path, "")
	require.Error(t, err, "a group-writable file must be refused")
	require.NoError(t, os.Chmod(path, fileMode))

	_, err = Read(path, "root")
	require.Error(t, err, "a list not owned by the expected writer must be refused")

	link := filepath.Join(dir, "link.json")
	require.NoError(t, os.Symlink(path, link))
	_, err = Read(link, "")
	require.Error(t, err, "a symlink must be refused")
}

// Write never changes a directory's mode: a symlinked or group-writable
// directory is refused and keeps the mode it had.
func TestWriteRefusesAnUntrustedDirectory(t *testing.T) {
	base := t.TempDir()
	private := filepath.Join(base, "private")
	require.NoError(t, os.Mkdir(private, 0o700))
	link := filepath.Join(base, "s3gates")
	require.NoError(t, os.Symlink(private, link))
	require.Error(t, Write(filepath.Join(link, "gates.json"), []string{"https://10.10.8.4:8443"}))
	info, err := os.Stat(private)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "the symlink target's mode must not change")

	open := filepath.Join(base, "open")
	require.NoError(t, os.Mkdir(open, 0o750))
	require.NoError(t, os.Chmod(open, 0o770))
	require.Error(t, Write(filepath.Join(open, "gates.json"), []string{"https://10.10.8.4:8443"}))
	info, err = os.Stat(open)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o770), info.Mode().Perm())
}
