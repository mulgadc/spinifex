package agent

//test:in-package — the agent is a main package, and this reads the include the
// unexported renderer writes into the PostgreSQL data directory.

import (
	"testing"

	rdsengine "github.com/mulgadc/spinifex/spinifex/domains/rds/engine"
	rdsinstance "github.com/mulgadc/spinifex/spinifex/domains/rds/instance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func renderPostgresInclude(t *testing.T, overrides map[string]string) string {
	t.Helper()
	engine, err := rdsengine.LookupEngine("postgres")
	require.NoError(t, err)
	sizing := rdsinstance.InstanceSizing()
	settings, err := engine.ResolveEffectiveParameters(sizing, sizing.SmallestInstanceClass(), overrides)
	require.NoError(t, err)
	body, err := renderParameters(engine.OptionFileName, settingsToParameters(settings))
	require.NoError(t, err)
	return body
}

// The include postgres reads must set the server's keepalives, because an unset
// value leaves a dead client's sessions open for the kernel's 2 h 11 min.
func TestPostgresDefaultInclude_SetsTheAWSKeepalives(t *testing.T) {
	body := renderPostgresInclude(t, nil)
	for _, line := range []string{
		"tcp_keepalives_idle = '300'\n",
		"tcp_keepalives_interval = '30'\n",
		"tcp_keepalives_count = '2'\n",
	} {
		assert.Contains(t, body, line)
	}
}

func TestPostgresInclude_CustomerKeepalivesWin(t *testing.T) {
	body := renderPostgresInclude(t, map[string]string{
		"tcp_keepalives_idle":     "60",
		"tcp_keepalives_interval": "10",
		"tcp_keepalives_count":    "3",
	})
	for _, line := range []string{
		"tcp_keepalives_idle = '60'\n",
		"tcp_keepalives_interval = '10'\n",
		"tcp_keepalives_count = '3'\n",
	} {
		assert.Contains(t, body, line)
	}
	assert.NotContains(t, body, "tcp_keepalives_idle = '300'\n")
}
