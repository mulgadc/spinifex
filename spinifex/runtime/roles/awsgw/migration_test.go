package awsgw

import (
	"crypto/rand"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	migrationawsapi "github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
)

func TestMigrationRegistration(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)

	deps := migrationRegistration(t.Context(), js, key, migrationEnv{})
	require.NotNil(t, deps.Connections)
	// Without the cluster endpoints the jobs stay off.
	assert.Nil(t, deps.Jobs)

	r, err := deps.Connections.Create(t.Context(), "000000000001", "aws-account", "")
	require.NoError(t, err)
	params, err := deps.Connections.Parameters(t.Context(), "000000000001", r.ConnectionID)
	require.NoError(t, err)
	assert.Contains(t, params, connect.Parameter{Name: connect.ParamCommonName, Value: "spx-" + r.ConnectionID})

	// A master key that does not open the stored CA leaves the actions unavailable.
	other := make([]byte, 32)
	_, err = rand.Read(other)
	require.NoError(t, err)
	assert.Nil(t, migrationRegistration(t.Context(), js, other, migrationEnv{}).Connections)
}

func TestMigrationSetupServesTheAPIOnlyWhenEnabled(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)

	deps, regs := migrationSetup(t.Context(), js, key, false, migrationEnv{})
	assert.Empty(t, regs, "a disabled node registers no spinifex-migration service")
	assert.Nil(t, deps.Connections)
	_, err = js.KeyValue(t.Context(), connect.Bucket)
	require.ErrorIs(t, err, jetstream.ErrBucketNotFound, "a disabled node opens no migration CA")

	deps, regs = migrationSetup(t.Context(), js, key, true, migrationEnv{})
	require.Len(t, regs, 1)
	assert.Equal(t, migrationawsapi.ServiceName, regs[0].Service)
	assert.NotNil(t, deps.Connections)
}
