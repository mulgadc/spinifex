package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/operator/host/systemd"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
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
	t.Parallel()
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

// A stop during an apply stops the worker unit, proves it empty, revokes its
// sessions and records the exit inside the same shutdown wait as the copy.
func TestTheDaemonStopCoversTheApplyWorkerDrain(t *testing.T) {
	unit, ok := systemd.Units["spinifex-migration-worker@.service"]
	require.True(t, ok)
	workerStop, err := time.ParseDuration(unitDirective(t, unit, "TimeoutStopSec") + "s")
	require.NoError(t, err)
	assert.Equal(t, migrationworker.UnitStopTimeout, workerStop, "the launcher waits as long as systemd does")
	assert.Equal(t, "mixed", unitDirective(t, unit, "KillMode"), "SIGKILL reaches every process of the unit")
	assert.Equal(t, "spinifex-daemon.service", unitDirective(t, unit, "BindsTo"), "a worker never outlives its daemon")

	drain := workerStop + migrationworker.HelperSlack + migrationworker.EmptyWait + migrationworker.RevokeTimeout
	assert.Equal(t, migrationworker.StopBound, drain, "the stop bound counts every step")
	assert.LessOrEqual(t, migrationworker.StopBound+run.ApplyEndRecordTimeout+accounttermination.ReleaseTimeout+migrationCopyExitRecord,
		migrationCopyExitWait, "the apply drain, its end record, its release and the exit record fit in the shutdown wait")
}
