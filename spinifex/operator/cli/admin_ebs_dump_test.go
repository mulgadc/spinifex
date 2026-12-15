package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/operator/ebsdump"
)

// A qemunbd node stops the dump before it connects to the cluster: the
// config names an unreachable NATS host, and no backup directory appears.
func TestRunEBSDump_RefusesAnotherProviderBeforeConnecting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spinifex.toml")
	body := `
version = "1.0"
epoch = 1
node = "node1"

[nodes.node1]
node = "node1"

[nodes.node1.nats]
host = "127.0.0.1:1"

[nodes.node2]
node = "node2"

[nodes.node2.ebs]
provider = "qemunbd"
`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	viper.Set("config", path)
	t.Cleanup(viper.Reset)
	dir := filepath.Join(t.TempDir(), "backup")

	ebsDumpCmd.SetContext(t.Context())
	err := runEBSDump(ebsDumpCmd, []string{dir})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "node2 (qemunbd)")
	assert.NoDirExists(t, dir)
}

func TestPrintEBSDump(t *testing.T) {
	res := &ebsdump.DumpResult{Volumes: 2, Objects: 10, Bytes: 1000, Copied: 3, CopiedBytes: 300, Unnamed: 1, UnnamedBytes: 50}
	for _, tc := range []struct {
		name          string
		prune, dryRun bool
		want          string
	}{
		{"dry run", false, true, "Dry run: 2 volumes, 10 objects (1000 bytes); 3 objects (300 bytes) to copy. Nothing was written.\n"},
		{"kept", false, false, "Dumped 2 volumes, 10 objects (1000 bytes); copied 3 objects (300 bytes).\nKept 1 blobs (50 bytes) that the manifest does not name.\n"},
		{"pruned", true, false, "Dumped 2 volumes, 10 objects (1000 bytes); copied 3 objects (300 bytes).\nPruned 1 blobs (50 bytes) that the manifest does not name.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			require.NoError(t, printEBSDump(&out, res, tc.prune, tc.dryRun))
			assert.Equal(t, tc.want, out.String())
		})
	}
	var out bytes.Buffer
	require.NoError(t, printEBSDump(&out, &ebsdump.DumpResult{Volumes: 1}, false, false))
	assert.Equal(t, "Dumped 1 volumes, 0 objects (0 bytes); copied 0 objects (0 bytes).\n", out.String())
}
