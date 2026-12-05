package viperblock

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	ebsprovider "github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs/conformance"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/nbd"
	testpredastore "github.com/mulgadc/spinifex/tests/fixtures/predastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restartNode is one viperblockd node over a real predastore and nbdkit, with
// its lease loss bound to the fence as in production.
func restartNode(t *testing.T) (*Config, ebsprovider.EBSProvider) {
	t.Helper()
	pluginPath := requireExportTools(t)
	conformance.RequireNBDTools(t)
	if _, err := exec.LookPath("qemu-img"); err != nil {
		if os.Getenv("SPINIFEX_REQUIRE_CONFORMANCE_TOOLS") != "" {
			t.Fatal("qemu-img not installed (qemu-utils), but SPINIFEX_REQUIRE_CONFORMANCE_TOOLS is set")
		}
		t.Skip("qemu-img not installed (qemu-utils)")
	}
	fixture := testpredastore.Start(t)
	_, natsURL := setupEmbeddedNATS(t)

	cfg := setupTestConfig(t, natsURL)
	cfg.S3Host = "https://" + fixture.Host
	cfg.Bucket = testpredastore.DefaultBucket
	cfg.Region = fixture.Region
	cfg.AccessKey = fixture.AccessKey
	cfg.SecretKey = fixture.SecretKey
	cfg.PluginPath = pluginPath
	cfg.NBDTransport = NBDTransportTCP
	cfg.NodeName = "node-1"
	installTestVolumeLeases(t, cfg, natsURL)
	cfg.leases = cfg.bindLeaseFence(cfg.leases)
	nc := startProviderSubjects(t, cfg, natsURL)
	return cfg, ebsprovider.NewNATSProvider(nc, 60*time.Second)
}

// nbdURIOf is the address libnbd dials for a published export.
func nbdURIOf(t *testing.T, published *ebsprovider.PublishedVolume) string {
	t.Helper()
	require.Equal(t, ebsprovider.ExportKindNBD, published.Export.Kind)
	serverType, socketPath, host, port, err := nbd.ParseNBDURI(published.Export.NBD.NBDURI)
	require.NoError(t, err)
	if serverType == "unix" {
		return nbd.FormatNBDSocketURI(socketPath)
	}
	return nbd.FormatNBDTCPURI(host, port)
}

func nbdCopy(t *testing.T, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nbdcopy", args...).CombinedOutput()
	require.NoErrorf(t, err, "nbdcopy %v: %s", args, out)
}

// A restart in place after a fence opens the volume again on the node that
// fenced it. Whether the fence was a stalled lease or the unsealed teardown a
// failed restart rolls back with, the marker still names this node and the new
// export serves the data written and flushed before it.
func TestVolumeFence_SameNodeRepublishServesTheDataWrittenBeforeTheFence(t *testing.T) {
	var skew atomic.Int64
	cases := map[string]func(t *testing.T, cfg *Config, provider ebsprovider.EBSProvider, volumeID string){
		"stalled lease": func(t *testing.T, cfg *Config, _ ebsprovider.EBSProvider, _ string) {
			// No renewal is confirmed for the whole validity: the holder's clock
			// passes the deadline while the entry still names this node.
			skew.Store(int64(volumeLeaseValidity + time.Second))
		},
		"unsealed rollback": func(t *testing.T, _ *Config, provider ebsprovider.EBSProvider, volumeID string) {
			_, err := provider.UnpublishVolume(t.Context(), ebsprovider.UnpublishVolumeRequest{
				Versioned: ebsprovider.NewLatestVersioned(), VolumeID: volumeID, NodeID: "node-1", NoSeal: true,
			})
			require.NoError(t, err)
		},
	}
	for name, fence := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, provider := restartNode(t)
			skew.Store(0)
			cfg.leases.checkEvery = 20 * time.Millisecond
			cfg.leases.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
			volumeID := "vol-" + runPrefix() + "restart"
			_, err := provider.CreateVolume(t.Context(), ebsprovider.CreateVolumeRequest{
				Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID,
				CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 1 << 30},
			})
			require.NoError(t, err)
			published, err := provider.PublishVolume(t.Context(), ebsprovider.PublishVolumeRequest{
				Versioned: ebsprovider.NewLatestVersioned(), VolumeID: volumeID, NodeID: "node-1",
			})
			require.NoError(t, err)

			dir := t.TempDir()
			want := patternOf(4 << 20)
			in := filepath.Join(dir, "in.bin")
			require.NoError(t, os.WriteFile(in, want, 0o600))
			nbdCopy(t, "--flush", in, nbdURIOf(t, published))

			fence(t, cfg, provider, volumeID)
			require.Eventually(t, func() bool {
				_, mounted := findMountedVolume(cfg, volumeID)
				return !mounted
			}, 30*time.Second, 50*time.Millisecond, "the export must be gone before it is opened again")

			held, err := cfg.unsealedWritesHeld(t.Context(), []string{volumeID})
			require.NoError(t, err)
			assert.Equal(t, []string{volumeID}, held, "the marker must still name this node, or the next restart is refused")

			again, err := provider.PublishVolume(t.Context(), ebsprovider.PublishVolumeRequest{
				Versioned: ebsprovider.NewLatestVersioned(), VolumeID: volumeID, NodeID: "node-1",
			})
			require.NoError(t, err, "the node that fenced the volume must be able to open it again")
			t.Cleanup(func() {
				_, _ = provider.UnpublishVolume(context.Background(), ebsprovider.UnpublishVolumeRequest{
					Versioned: ebsprovider.NewLatestVersioned(), VolumeID: volumeID, NodeID: "node-1",
				})
			})

			// QEMU's own NBD block driver, the one a guest's disk goes through,
			// must see the same bytes; the rest of the volume is still zero.
			uri := nbdURIOf(t, again)
			compare, err := exec.CommandContext(t.Context(), "qemu-img", "compare", "-f", "raw", "-F", "raw", in, uri).CombinedOutput()
			require.NoErrorf(t, err, "qemu-img compare: %s", compare)

			out := filepath.Join(dir, "out.bin")
			nbdCopy(t, uri, out)
			got, err := os.ReadFile(out)
			require.NoError(t, err)
			require.GreaterOrEqual(t, len(got), len(want))
			assert.True(t, bytes.Equal(want, got[:len(want)]), "the data written before the fence must read back after the restart")
		})
	}
}

// patternOf is a position-dependent pattern, so data at the wrong offset fails.
func patternOf(n int) []byte {
	buf := make([]byte, n)
	for i := range buf {
		buf[i] = byte(i*31 + i/4096)
	}
	return buf
}
