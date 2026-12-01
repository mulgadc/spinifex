package daemon

import (
	"testing"
	"time"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	ebsprovider "github.com/mulgadc/spinifex/spinifex/providers/ebs"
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

	assert.NotPanics(t, d.startMigrationCopy, "the daemon starts without the executor")
}

func TestMigrationEndpointTakesTheAdvertisedAddressForAWildcardBind(t *testing.T) {
	assert.Equal(t, "https://10.0.0.5:9999", migrationEndpoint("0.0.0.0:9999", "10.0.0.5"))
	assert.Equal(t, "https://10.0.0.7:8443", migrationEndpoint("10.0.0.7:8443", "10.0.0.5"))
	assert.Empty(t, migrationEndpoint("0.0.0.0:9999", ""))
	assert.Empty(t, migrationEndpoint("nonsense", "10.0.0.5"))
}
