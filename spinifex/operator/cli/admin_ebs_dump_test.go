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
// Verifies: Q-65.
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

	require.NoError(t, os.MkdirAll(dir, 0o700))
	ebsLoadCmd.SetContext(t.Context())
	err = runEBSLoad(ebsLoadCmd, []string{dir})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "node2 (qemunbd)")
	assert.NoFileExists(t, filepath.Join(dir, ebsdump.LockName), "load took the directory lock before the provider check")
}

// Verifies: Q-41.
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

// Verifies: Q-41.
func TestPrintEBSLoad(t *testing.T) {
	res := &ebsdump.LoadResult{
		AdvanceTo: 127,
		Volumes: []ebsdump.LoadedVolume{
			{AccountID: "000000000002", VolumeID: "vol-a", Uploaded: 3, UploadedBytes: 300},
			{AccountID: "000000000002", VolumeID: "vol-b", Replaced: true, Uploaded: 1, UploadedBytes: 10, Deleted: 2, RecordChanged: true},
		},
		DepUploaded: 4, DepUploadedBytes: 40,
		Orphans: []string{"vol-c"},
	}
	var out bytes.Buffer
	require.NoError(t, printEBSLoad(&out, res, false))
	assert.Equal(t, `Advanced the lease revisions to 127.
000000000002/vol-a: created; 3 objects (300 bytes) uploaded, 0 objects deleted.
000000000002/vol-b: replaced; 1 objects (10 bytes) uploaded, 2 objects deleted.
000000000002/vol-b: the data is restored, but the record changed during the load, so the load did not write the record.
Dependencies: 4 absent objects (40 bytes) uploaded.
Dependency prefix vol-c has no volume record on this cluster. Nothing deletes it.
`, out.String())

	out.Reset()
	require.NoError(t, printEBSLoad(&out, &ebsdump.LoadResult{Volumes: res.Volumes[:1]}, true))
	assert.Equal(t, `000000000002/vol-a: to be created; 3 objects (300 bytes) to upload, 0 objects to delete.
Dependencies: 0 absent objects (0 bytes) to upload.
Dry run: nothing was written.
`, out.String())
}
