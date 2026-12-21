package daemon

import (
	"log/slog"
	"time"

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

// cleanMigrationWorkers stops the worker units that a daemon which ended
// without stopping them left. It tries again until it succeeds, so no worker
// of this daemon starts while a left-over unit or run directory remains.
func (d *Daemon) cleanMigrationWorkers(backoff time.Duration) bool {
	l := d.migrationWorkers()
	for {
		err := l.Cleanup(d.ctx)
		if err == nil {
			return true
		}
		slog.WarnContext(d.ctx, "migration worker cleanup failed; trying again", "err", err)
		select {
		case <-d.ctx.Done():
			return false
		case <-time.After(backoff):
		}
	}
}
