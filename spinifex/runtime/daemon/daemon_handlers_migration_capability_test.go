package daemon

import (
	"slices"
	"testing"
	"time"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// migrationBus is a bus with a ready fixture gateway gw-1.
func migrationBus(t *testing.T) *nats.Conn {
	t.Helper()
	_, nc, _ := testutil.StartTestJetStream(t)
	gw, err := capability.Serve(nc, migrationv1.RoleGateway, "gw-1", func() []string { return nil })
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Unsubscribe() })
	return nc
}

// probeDaemon probes one daemon serving its real subscription table and
// returns that daemon's entry.
func probeDaemon(t *testing.T, nc *nats.Conn, node string) capability.Process {
	t.Helper()
	require.NoError(t, nc.Flush())
	p := &capability.Probe{NC: nc, Roster: capability.Roster{Gateways: []string{"gw-1"}, Daemons: []string{node}},
		Wait: 2 * time.Second, Grace: 100 * time.Millisecond}
	report := p.Check(t.Context(), "")
	require.Len(t, report.Processes, 2)
	assert.Empty(t, report.Processes[0].Reason, "fixture gateway")
	return report.Processes[1]
}

func migrationTestDaemon(t *testing.T, nc *nats.Conn, node string, enabled bool) *Daemon {
	t.Helper()
	d := newSubscribeTestDaemon(t, nc, "", "")
	d.node = node
	d.config.Migration.Enabled = enabled
	require.NoError(t, d.subscribeAll())
	return d
}

// Every daemon answers, migration enabled or not, and names the wiring it
// lacks. This build installs no routes or cleanup loop, so no daemon reads as
// ready; an enabled one also needs its running, admitting copy executor.
func TestMigrationCapabilityNamesWhatThisDaemonLacks(t *testing.T) {
	t.Parallel()
	base := []string{migrationv1.MissingParticipantRoutes, migrationv1.MissingCleanupLoop}

	nc := migrationBus(t)
	migrationTestDaemon(t, nc, "node-1", false)
	got := probeDaemon(t, nc, "node-1")
	assert.Equal(t, capability.ReasonNotReady, got.Reason)
	assert.Equal(t, base, got.Missing)

	nc = migrationBus(t)
	d := migrationTestDaemon(t, nc, "node-2", true)
	got = probeDaemon(t, nc, "node-2")
	assert.Equal(t, capability.ReasonNotReady, got.Reason)
	assert.Equal(t, []string{migrationv1.MissingAdmissionSeal, migrationv1.MissingParticipantRoutes,
		migrationv1.MissingCleanupLoop, migrationv1.MissingOwnerWiring}, got.Missing)

	d.migrationCopyRunning.Store(true)
	got = probeDaemon(t, nc, "node-2")
	assert.Equal(t, []string{migrationv1.MissingAdmissionSeal, migrationv1.MissingParticipantRoutes,
		migrationv1.MissingCleanupLoop}, got.Missing, "a running executor satisfies the owner wiring")

	d.migrationCopyAdmits.Store(true)
	got = probeDaemon(t, nc, "node-2")
	assert.Equal(t, base, got.Missing, "an admitting executor satisfies the admission seal")
}

// Two daemons configured with one node ID both answer, so the probe refuses.
func TestMigrationCapabilityHasNoQueueGroup(t *testing.T) {
	t.Parallel()
	nc := migrationBus(t)
	migrationTestDaemon(t, nc, "node-1", false)
	migrationTestDaemon(t, nc, "node-1", false)
	assert.Equal(t, capability.ReasonDuplicate, probeDaemon(t, nc, "node-1").Reason)
}

// The copy executor is marked running only while it runs.
func TestMigrationCopyDisabledLeavesExecutorUnmarked(t *testing.T) {
	t.Parallel()
	nc := migrationBus(t)
	d := migrationTestDaemon(t, nc, "node-1", false)
	assert.False(t, d.startMigrationCopy())
	assert.False(t, d.migrationCopyRunning.Load())
}

// A daemon whose migration setting is unknown never proves owner wiring.
func TestMigrationCapabilityUnknownConfigLacksOwnerWiring(t *testing.T) {
	t.Parallel()
	owner := func(d *Daemon) bool {
		return slices.Contains(d.migrationWiring().Missing(migrationv1.RoleDaemon), migrationv1.MissingOwnerWiring)
	}
	d := &Daemon{node: "node-1"}
	assert.True(t, owner(d), "nil config")
	d.migrationCopyRunning.Store(true)
	assert.True(t, owner(d), "nil config with a running executor")

	d = &Daemon{node: "node-1", config: &config.Config{}}
	assert.False(t, owner(d), "disabled")
	d.config.Migration.Enabled = true
	assert.True(t, owner(d), "enabled, executor not running")
	d.migrationCopyRunning.Store(true)
	assert.False(t, owner(d), "enabled, executor running")
}
