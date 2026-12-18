package viperblock

//test:in-package — the two-node harness wires the unexported lease, dirty and liveness stores.

import (
	"encoding/json"
	"testing"
	"time"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	testpredastore "github.com/mulgadc/spinifex/tests/fixtures/predastore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// detachedOpCluster is three provider nodes over one NATS and one predastore.
// node-1 and node-2 serve the cluster subjects; node-3 serves only a private
// NATS, so an operation sent to its client is served by node-3 alone.
type detachedOpCluster struct {
	cluster ebsprovider.EBSProvider
	third   ebsprovider.EBSProvider
	state   jetstream.KeyValue
	node3   *Config
	nc      *nats.Conn
}

// newDetachedOpCluster starts the cluster. Each configure runs on node-3's
// config before node-3 serves a request.
func newDetachedOpCluster(t *testing.T, configure ...func(*Config)) detachedOpCluster {
	t.Helper()
	pluginPath := requireExportTools(t)

	fixture := testpredastore.Start(t)
	_, natsURL := setupEmbeddedNATS(t)

	newNode := func(name string) *Config {
		cfg := setupTestConfig(t, natsURL)
		cfg.S3Host = "https://" + fixture.Host
		cfg.Bucket = testpredastore.DefaultBucket
		cfg.Region = fixture.Region
		cfg.AccessKey = fixture.AccessKey
		cfg.SecretKey = fixture.SecretKey
		cfg.PluginPath = pluginPath
		cfg.NBDTransport = NBDTransportTCP
		cfg.NodeName = name
		installTestVolumeLeases(t, cfg, natsURL)
		return cfg
	}

	nc := startProviderSubjects(t, newNode("node-1"), natsURL)
	startProviderSubjects(t, newNode("node-2"), natsURL)

	js, err := jetstream.New(nc)
	require.NoError(t, err)
	state, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: clusterv1.ClusterStateBucket})
	require.NoError(t, err)

	node3 := newNode("node-3")
	for _, fn := range configure {
		fn(node3)
	}
	return detachedOpCluster{
		cluster: ebsprovider.NewNATSProvider(nc, 60*time.Second),
		third:   queueOnlyNode(t, node3, nc),
		state:   state,
		node3:   node3,
		nc:      nc,
	}
}

// heartbeat marks every node live, as on a healthy cluster.
func (c detachedOpCluster) heartbeat(t *testing.T) {
	t.Helper()
	for _, node := range []string{"node-1", "node-2", "node-3"} {
		beat, err := json.Marshal(map[string]any{"node": node, "timestamp": time.Now().UTC().Format(time.RFC3339)})
		require.NoError(t, err)
		_, err = c.state.Put(t.Context(), clusterv1.HeartbeatKey(node), beat)
		require.NoError(t, err)
	}
}

// attachedThenDetached creates a volume, publishes it on node-1 and unpublishes
// it cleanly, which seals it and leaves no marker.
func (c detachedOpCluster) attachedThenDetached(t *testing.T, volumeID string, snapshotID string) {
	t.Helper()
	ctx := t.Context()
	_, err := c.cluster.CreateVolume(ctx, ebsprovider.CreateVolumeRequest{
		Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID,
		CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 1 << 30},
	})
	require.NoError(t, err)
	_, err = c.cluster.PublishVolume(ctx, ebsprovider.PublishVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, NodeID: "node-1"})
	require.NoError(t, err)
	if snapshotID != "" {
		_, err = c.cluster.CreateSnapshot(ctx, ebsprovider.CreateSnapshotRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, SnapshotID: snapshotID})
		require.NoError(t, err)
	}
	_, err = c.cluster.UnpublishVolume(ctx, ebsprovider.UnpublishVolumeRequest{Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, NodeID: "node-1"})
	require.NoError(t, err)
}

// A snapshot, expand or snapshot copy of a detached volume writes no guest data,
// so the volume must then attach on any node while every node is live (Q-129,
// Q-132). Today the node that served the operation keeps a dirty marker, and
// each later publish elsewhere is refused as "still live and holds unsealed writes".
func TestDetachedVolumeOperation_LeavesTheVolumeAttachableOnAnyNode(t *testing.T) {
	t.Parallel()

	c := newDetachedOpCluster(t)
	prefix := runPrefix()

	cases := []struct {
		name     string
		snapshot string
		op       func(t *testing.T, volumeID string) error
	}{
		{
			name: "CreateSnapshot",
			op: func(t *testing.T, volumeID string) error {
				_, err := c.third.CreateSnapshot(t.Context(), ebsprovider.CreateSnapshotRequest{
					Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, SnapshotID: "snap-" + volumeID,
				})
				return err
			},
		},
		{
			name: "ExpandVolume",
			op: func(t *testing.T, volumeID string) error {
				_, err := c.third.ExpandVolume(t.Context(), ebsprovider.ExpandVolumeRequest{
					Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID,
					CapacityRange: ebsprovider.CapacityRange{RequiredBytes: 2 << 30},
				})
				return err
			},
		},
		{
			name:     "CopySnapshot",
			snapshot: "src",
			op: func(t *testing.T, volumeID string) error {
				_, err := c.third.CopySnapshot(t.Context(), ebsprovider.CopySnapshotRequest{
					Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID,
					SourceSnapshotID: "snap-src-" + volumeID, DestinationSnapshotID: "snap-dst-" + volumeID,
				})
				return err
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			volumeID := prefix + "vol-detachedop" + string(rune('a'+i))
			source := ""
			if tc.snapshot != "" {
				source = "snap-src-" + volumeID
			}
			c.attachedThenDetached(t, volumeID, source)

			require.NoError(t, tc.op(t, volumeID), "node-3 serves the operation on the detached volume")

			c.heartbeat(t)
			_, err := c.cluster.PublishVolume(t.Context(), ebsprovider.PublishVolumeRequest{
				Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, NodeID: "node-1",
			})
			require.NoError(t, err, "%s on a detached volume must leave it attachable on another live node", tc.name)

			_, err = c.cluster.UnpublishVolume(t.Context(), ebsprovider.UnpublishVolumeRequest{
				Versioned: ebsprovider.NewVersioned(), VolumeID: volumeID, NodeID: "node-1",
			})
			require.NoError(t, err)
		})
	}
}
