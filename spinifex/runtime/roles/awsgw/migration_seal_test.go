package awsgw

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
)

// The composed gateway reads the account seal for each AWS session and
// reports its migration presence as a gateway, so a drain can see its work.
func TestTheGatewayReportsItsMigrationPresence(t *testing.T) {
	t.Parallel()
	c := newMigrationCluster(t)
	conns := c.deps.Connections.(*connect.Service)
	gate, ok := conns.Admissions.(*accounttermination.Gate)
	require.True(t, ok)
	require.Same(t, gate, conns.Seals)
	require.Eventually(t, func() bool {
		e, err := gate.KV.Get(t.Context(), accounttermination.PresenceKey("node-1", gate.Instance))
		if err != nil {
			return false
		}
		var p accounttermination.Presence
		return json.Unmarshal(e.Value(), &p) == nil && p.Role == migrationv1.RoleGateway && !p.Exited
	}, 10*time.Second, 20*time.Millisecond)
}
