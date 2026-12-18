package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	ebsprovider "github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrationCopyWithoutMasterKeyDoesNotStart(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	d := createTestDaemon(t, nc.ConnectedUrl())
	d.configPath = t.TempDir() + "/spinifex.toml"
	d.ebsProvider = ebsprovider.NewNATSProvider(nc, time.Second)

	ex, err := d.buildMigrationExecutor(t.Context())
	require.ErrorIs(t, err, errMigrationCopyUnavailable)
	assert.Contains(t, err.Error(), "master key")
	assert.Nil(t, ex)

	d.config.Migration.Enabled = true
	assert.NotPanics(t, func() { assert.True(t, d.startMigrationCopy()) }, "the daemon starts without the executor")
}

type openAdmitter struct{}

func (openAdmitter) Admit(context.Context, string, string) (accounttermination.Release, error) {
	return func() {}, nil
}

// A daemon whose executor build fails for longer than a fixed number of tries
// keeps trying, so the copy admits again once the cluster services answer.
func TestMigrationCopyStartTriesUntilTheExecutorBuilds(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	d := createTestDaemon(t, nc.ConnectedUrl())
	ctx, cancel := context.WithCancel(t.Context())
	d.ctx = ctx
	kv, err := connect.OpenBucket(ctx, js)
	require.NoError(t, err)

	var builds atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.runMigrationCopy(func(context.Context) (*run.Executor, error) {
			if builds.Add(1) <= 7 {
				return nil, errors.New("cluster services not ready")
			}
			return &run.Executor{Store: &run.Store{KV: kv, Bucket: "platform"}, Admissions: openAdmitter{}, CleanupOnly: true}, nil
		}, time.Millisecond)
	}()
	require.Eventually(t, d.migrationCopyAdmits.Load, 10*time.Second, time.Millisecond)
	assert.Equal(t, int32(8), builds.Load())
	assert.True(t, d.migrationCopyRunning.Load())

	cancel()
	<-done
	assert.False(t, d.migrationCopyAdmits.Load())
}

// A missing input that a retry does not supply ends the start at once.
func TestMigrationCopyStartStopsWhenTheCopyIsUnavailable(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	d := createTestDaemon(t, nc.ConnectedUrl())
	d.ctx = t.Context()
	var builds atomic.Int32
	d.runMigrationCopy(func(context.Context) (*run.Executor, error) {
		builds.Add(1)
		return nil, errMigrationCopyUnavailable
	}, time.Millisecond)
	assert.Equal(t, int32(1), builds.Load())
	assert.False(t, d.migrationCopyAdmits.Load())
}

// A graceful stop records the copy's exit before NATS closes, so a later
// account deletion does not wait for this process.
func TestMigrationCopyShutdownRecordsTheExitBeforeNATSCloses(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	d := createTestDaemon(t, nc.ConnectedUrl())
	ctx, cancel := context.WithCancel(t.Context())
	d.ctx = ctx
	djs, err := jetstream.New(d.natsConn)
	require.NoError(t, err)
	dkv, err := connect.OpenBucket(ctx, djs)
	require.NoError(t, err)
	gate := &accounttermination.Gate{NC: d.natsConn, JS: djs, KV: dkv, Bucket: connect.Bucket,
		Node: "node-1", Instance: accounttermination.NewInstance(), Role: "daemon"}
	d.goMigrationCopy(func(context.Context) (*run.Executor, error) {
		return &run.Executor{Store: &run.Store{KV: dkv, Bucket: "platform"}, Admissions: gate, CleanupOnly: true}, nil
	}, time.Millisecond)

	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	key := accounttermination.PresenceKey(gate.Node, gate.Instance)
	presence := func() (accounttermination.Presence, bool) {
		var p accounttermination.Presence
		entry, err := kv.Get(t.Context(), key)
		return p, err == nil && json.Unmarshal(entry.Value(), &p) == nil
	}
	require.Eventually(t, func() bool { _, ok := presence(); return ok && d.migrationCopyRunning.Load() },
		10*time.Second, time.Millisecond)

	cancel()
	d.closeNATS()
	assert.True(t, d.natsConn.IsClosed())
	p, ok := presence()
	require.True(t, ok)
	assert.True(t, p.Exited, "the presence reads exited after the stop")

	const account = "123456789012"
	_, err = kv.Put(t.Context(), accounttermination.SealKey(account), []byte(`{"account_id":"`+account+`","operation_id":"op-1","fence":1}`))
	require.NoError(t, err)
	snap, err := (&accounttermination.Census{JS: js, KV: kv, Bucket: connect.Bucket}).Take(t.Context(), account)
	require.NoError(t, err)
	assert.Empty(t, snap.SessionHolders, "the stopped daemon holds no session of the account")
}

func TestMigrationCopyIsOffUnlessTheNodeEnablesIt(t *testing.T) {
	t.Parallel()
	_, nc, _ := testutil.StartTestJetStream(t)
	d := createTestDaemon(t, nc.ConnectedUrl())
	require.False(t, d.config.Migration.Enabled, "migration is off by default")

	assert.False(t, d.startMigrationCopy())
}

func TestMigrationEndpointTakesTheAdvertisedAddressForAWildcardBind(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "https://10.0.0.5:9999", migrationEndpoint("0.0.0.0:9999", "10.0.0.5"))
	assert.Equal(t, "https://10.0.0.7:8443", migrationEndpoint("10.0.0.7:8443", "10.0.0.5"))
	assert.Empty(t, migrationEndpoint("0.0.0.0:9999", ""))
	assert.Empty(t, migrationEndpoint("nonsense", "10.0.0.5"))
}

func TestMigrationQuotaServiceReadsTheQuotaSectionOfAWSGWConfig(t *testing.T) {
	_, nc, js := testutil.StartTestJetStream(t)
	d := createTestDaemon(t, nc.ConnectedUrl())

	t.Run("no config file gives the disabled check", func(t *testing.T) {
		svc, err := d.migrationQuotaService(t.Context(), js)
		require.NoError(t, err)
		require.NoError(t, migrationQuota{svc: svc, d: d}.EnforceVolumeCreate(t.Context(), "000000000001", 4096))
	})
	t.Run("a broken file is refused", func(t *testing.T) {
		dir := filepath.Join(d.config.BaseDir, "config", "awsgw")
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "awsgw.toml"), []byte("[quota\n"), 0o600))
		_, err := d.migrationQuotaService(t.Context(), js)
		require.Error(t, err)
	})
	t.Run("an enabled section opens the usage buckets", func(t *testing.T) {
		path := filepath.Join(d.config.BaseDir, "config", "awsgw", "awsgw.toml")
		require.NoError(t, os.WriteFile(path, []byte("[quota]\nenabled = true\n"), 0o600))
		svc, err := d.migrationQuotaService(t.Context(), js)
		require.NoError(t, err)
		assert.NotNil(t, svc)
	})
}

// The migration close succeeds only on a node reply that tore an export
// down. A reply that the node had no export of the volume is no close; a
// restarted provider that reaped an unregistered nbdkit gives that reply.
func TestMigrationUnpublishNeedsATornDownExport(t *testing.T) {
	for name, tornDown := range map[string]bool{"torn down": true, "no export": false} {
		t.Run(name, func(t *testing.T) {
			_, nc, _ := testutil.StartTestJetStream(t)
			subject, err := ebsprovider.UnpublishSubject("node-a")
			require.NoError(t, err)
			versions := make(chan uint16, 1)
			sub, err := nc.Subscribe(subject, func(m *nats.Msg) {
				var req ebsprovider.UnpublishVolumeRequest
				require.NoError(t, json.Unmarshal(m.Data, &req))
				versions <- req.SchemaVersion
				raw, _ := json.Marshal(ebsprovider.UnpublishVolumeResponse{Versioned: ebsprovider.ReplyVersioned(req.SchemaVersion), TornDown: tornDown})
				_ = m.Respond(raw)
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = sub.Unsubscribe() })
			e := &migrationExports{provider: ebsprovider.NewNATSProvider(nc, time.Second), nodeID: "node-a"}

			err = e.Unpublish(t.Context(), "000000000001", "vol-1", "node-a")

			assert.Equal(t, ebsprovider.SchemaVersion, <-versions, "the request asks for the tear-down report")
			if tornDown {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "no export")
		})
	}
}
