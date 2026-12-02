package process

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGuestDir_RefusesAnIDThatLeavesTheDirectory(t *testing.T) {
	for _, id := range []string{"", ".", "..", "a/b", `a\b`} {
		_, err := GuestDir(id)
		assert.Error(t, err, "id %q", id)
	}
	t.Setenv("XDG_RUNTIME_DIR", "/run/x")
	dir, err := GuestDir("i-1")
	require.NoError(t, err)
	assert.Equal(t, "/run/x/vm/i-1", dir)
}

// A guest an older daemon started has its pidfile at the flat path; a guest
// this daemon started has it in its directory, and that one wins.
func TestReadGuestPid_GuestDirThenFlatPath(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", root)
	const id = "i-guestpid"

	_, err := ReadGuestPid(id)
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, WritePidFile(id, 111))
	pid, err := ReadGuestPid(id)
	require.NoError(t, err)
	assert.Equal(t, 111, pid)

	dir, err := GuestDir(id)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, id+".pid"), []byte("222\n"), 0o600))
	pid, err = ReadGuestPid(id)
	require.NoError(t, err)
	assert.Equal(t, 222, pid)

	require.NoError(t, RemoveGuestPid(id))
	_, err = ReadGuestPid(id)
	require.ErrorIs(t, err, os.ErrNotExist, "both paths are removed")
	require.NoError(t, RemoveGuestPid(id), "removing an absent pidfile is not an error")
}

func TestGuestSocket_IsInTheGuestDir(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/x")
	sock, err := GuestSocket("i-1", "qmp-")
	require.NoError(t, err)
	assert.Equal(t, "/run/x/vm/i-1/qmp-i-1.sock", sock)
	pid, err := GuestPidFile("i-1")
	require.NoError(t, err)
	assert.Equal(t, "/run/x/vm/i-1/i-1.pid", pid)
}
