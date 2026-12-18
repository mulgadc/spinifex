package daemon

import (
	"log/slog"
	"time"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/foundation/netaddr"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationcleanup"
	"github.com/nats-io/nats.go/jetstream"
)

// migrationCleanupRetry is how long the daemon waits before it starts the
// migration cleanup again after a failed start.
const migrationCleanupRetry = 10 * time.Second

// startMigrationCleanup serves this daemon's part of an account deletion and
// ends stopped copies, whatever the node's migration setting is. It never
// writes presence and never loads the migration CA.
func (d *Daemon) startMigrationCleanup() {
	if d.natsConn == nil || d.config == nil || d.clusterConfig == nil {
		slog.Warn("Migration cleanup not started: cluster services are not ready")
		return
	}
	js, err := jetstream.New(d.natsConn)
	if err != nil {
		slog.Warn("Migration cleanup not started", "err", err)
		return
	}
	cfg := d.migrationCleanupConfig(js)
	d.shutdownWg.Go(func() {
		migrationcleanup.Run(d.ctx, cfg, migrationCleanupRetry, func(c *migrationcleanup.Cleanup) {
			d.migrationCleanup.Store(c)
		})
		d.migrationCleanup.Store(nil)
	})
}

// migrationCleanupConfig is this daemon's cleanup. It serves the executor's
// work root and asks every daemon only when daemon apply is on.
func (d *Daemon) migrationCleanupConfig(js jetstream.JetStream) migrationcleanup.Config {
	return migrationcleanup.Config{
		NC: d.natsConn, JS: js, Role: migrationv1.RoleDaemon, Node: d.node,
		Roster: capability.Roster{Gateways: d.clusterConfig.NodesRunning("awsgw"), Daemons: d.clusterConfig.NodesRunning("daemon")},
		Objects: objectstore.NewS3ObjectStoreFromConfig(netaddr.DialTarget(d.config.Predastore.Host),
			d.config.Predastore.Region, d.config.Predastore.AccessKey, d.config.Predastore.SecretKey),
		Bucket:         d.config.Predastore.Bucket,
		DaemonWorkDirs: d.migrationApplyDirs(),
		DaemonApply:    d.daemonApplyOn(),
	}
}
