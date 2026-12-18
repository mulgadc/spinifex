package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/operator/host/systemd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unitDirective returns the value of the first key= line in unit.
func unitDirective(t *testing.T, unit, key string) string {
	t.Helper()
	for l := range strings.Lines(unit) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), key+"="); ok {
			return v
		}
	}
	t.Fatalf("unit has no %s=", key)
	return ""
}

// A stop during a copy closes the last export, records the close, revokes the
// role sessions and records the exit before NATS closes. systemd must not
// kill the daemon first.
func TestTheDaemonStopCoversTheLastExportCloseAndItsRecords(t *testing.T) {
	unit, ok := systemd.Units["spinifex-daemon.service"]
	require.True(t, ok)
	stop, err := time.ParseDuration(unitDirective(t, unit, "TimeoutStopSec") + "s")
	require.NoError(t, err)
	assert.Equal(t, "process", unitDirective(t, unit, "KillMode"), "guests survive a daemon restart")

	last := migrationExportTimeout + run.CloseRecordTimeout + run.RoleRevokeTimeout + migrationCopyExitRecord
	assert.GreaterOrEqual(t, migrationCopyExitWait, last+5*time.Second,
		"shutdown waits for the close, its record, the revoke and the exit, with a margin")
	assert.GreaterOrEqual(t, stop, migrationCopyExitWait+30*time.Second,
		"TimeoutStopSec leaves margin above the copy wait for the other shutdown steps")
}
