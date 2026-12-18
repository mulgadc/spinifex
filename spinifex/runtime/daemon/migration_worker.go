package daemon

import (
	"log/slog"

	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
)

// migrationWorkers returns the launcher of the OpenTofu worker units.
func (d *Daemon) migrationWorkers() *migrationworker.Launcher {
	h := d.migrationWorkerHost
	if h == nil {
		h = &migrationworker.SystemHost{}
	}
	return &migrationworker.Launcher{Host: h}
}

// startMigrationWorkerCleanup stops the worker units that a daemon which
// ended without stopping them left, so none runs for a run this daemon lost.
func (d *Daemon) startMigrationWorkerCleanup() {
	if d.config == nil || !d.config.Migration.Enabled {
		return
	}
	l := d.migrationWorkers()
	d.shutdownWg.Go(func() {
		if err := l.Cleanup(d.ctx); err != nil {
			slog.Warn("migration worker cleanup failed", "err", err)
		}
	})
}
