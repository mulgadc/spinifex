package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	ebsprovider "github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrationCopyWithoutMasterKeyDoesNotStart(t *testing.T) {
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

func TestMigrationCopyIsOffUnlessTheNodeEnablesIt(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	d := createTestDaemon(t, nc.ConnectedUrl())
	require.False(t, d.config.Migration.Enabled, "migration is off by default")

	assert.False(t, d.startMigrationCopy())
}

func TestMigrationEndpointTakesTheAdvertisedAddressForAWildcardBind(t *testing.T) {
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

// Only an error that the node sent back is an answered publish. A timeout,
// a cancel or a lost connection leaves the publish unknown.
func TestPublishAnswered(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"provider error":    {fmt.Errorf("publish: %w", &ebsprovider.ProviderError{Code: ebsprovider.ErrorCodeVolumeInUse, Message: "in use"}), true},
		"unreadable reply":  {fmt.Errorf("decode: %w", ebsprovider.ErrUnreadableReply), true},
		"no volume":         {ebsprovider.ErrNoPublishedVolume, true},
		"invalid export":    {ebsprovider.ErrInvalidExport, true},
		"timeout":           {fmt.Errorf("request: %w", nats.ErrTimeout), false},
		"cancelled":         {fmt.Errorf("request: %w", context.Canceled), false},
		"deadline":          {fmt.Errorf("request: %w", context.DeadlineExceeded), false},
		"connection closed": {nats.ErrConnectionClosed, false},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, tc.want, publishAnswered(tc.err)) })
	}
}
