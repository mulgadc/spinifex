package awsgw

import (
	"context"
	"testing"
	"time"

	migrationawsapi "github.com/mulgadc/spinifex/spinifex/domains/migration/awsapi"
	"github.com/mulgadc/spinifex/spinifex/ingress/aws/dispatch"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationcleanup"
	"github.com/nats-io/nats.go/jetstream"
)

// SetDiscoverActiveNodesTimeoutForTest shortens the discovery fan-out for one
// test. Tests that call it must not run in parallel.
func SetDiscoverActiveNodesTimeoutForTest(tb testing.TB, d time.Duration) {
	tb.Helper()
	prev := discoverActiveNodesTimeout
	discoverActiveNodesTimeout = d
	tb.Cleanup(func() { discoverActiveNodesTimeout = prev })
}

// SetActiveNodesTTLForTest changes the background refresh interval for one
// test. Tests that call it must not run in parallel.
func SetActiveNodesTTLForTest(tb testing.TB, d time.Duration) {
	tb.Helper()
	prev := activeNodesTTL
	activeNodesTTL = d
	tb.Cleanup(func() { activeNodesTTL = prev })
}

// MigrationEnv is where the migration jobs of a gateway reach the cluster.
type MigrationEnv = migrationEnv

// MigrationSetupForTest composes the migration wiring of a node that enables it.
func MigrationSetupForTest(ctx context.Context, js jetstream.JetStream, masterKey []byte, env MigrationEnv) (migrationawsapi.Deps, []dispatch.Registration) {
	return migrationSetup(ctx, js, masterKey, true, env)
}

// DrainMigrationsForTest runs the migration part of the gateway stop path.
func DrainMigrationsForTest(deps migrationawsapi.Deps, limit time.Duration) {
	drainMigrations(deps, limit)
}

// MigrationNodeEnvForTest is the migration wiring that a cluster config decides.
var MigrationNodeEnvForTest = migrationNodeEnv

// GatewayCleanupConfigForTest is the cleanup that a gateway with env starts.
func GatewayCleanupConfigForTest(deps migrationawsapi.Deps, env MigrationEnv) migrationcleanup.Config {
	return gatewayCleanupConfig(nil, deps, env)
}
