package awsgw

import (
	"crypto/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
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
