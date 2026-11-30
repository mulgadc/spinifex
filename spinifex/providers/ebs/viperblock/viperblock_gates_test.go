package viperblock

import (
	"os"
	"os/user"
	"path/filepath"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/foundation/s3gates"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every backend this service builds carries the daemon's peer gate list, and
// a missing or unreadable list leaves it on the local gate only.
func TestVolumeS3ConfigFallbackHosts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s3gates", "gates.json")
	me, err := user.Current()
	require.NoError(t, err)
	cfg := &Config{S3Host: "0.0.0.0:8443", S3GateListPath: path, S3GateListOwner: me.Username}

	assert.Empty(t, cfg.volumeS3Config("vol-1").FallbackHosts, "no list must mean no fallback")

	want := []string{"https://10.10.8.4:8443", "https://10.10.8.5:8443"}
	require.NoError(t, s3gates.Write(path, want))
	got := cfg.volumeS3Config("vol-1")
	assert.Equal(t, want, got.FallbackHosts)
	assert.Equal(t, "127.0.0.1:8443", got.Host, "the local gate stays preferred")

	require.NoError(t, os.WriteFile(path, []byte("not json"), 0o600))
	assert.Empty(t, cfg.volumeS3Config("vol-1").FallbackHosts)
}
