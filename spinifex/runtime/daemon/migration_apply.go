package daemon

import (
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
)

// migrationApplyWorkers opens one worker job per apply run. No executor uses
// it until the daemon apply is released.
type migrationApplyWorkers struct {
	launcher  *migrationworker.Launcher
	caPEM     []byte
	endpoints []string
}

var _ run.ApplyWorkers = migrationApplyWorkers{}

func (w migrationApplyWorkers) Open(runID string, h run.WorkerHooks) run.Worker {
	return &migrationworker.JobWorker{Launcher: w.launcher, RunID: runID, CAPEM: w.caPEM, Endpoints: w.endpoints,
		Issue: h.Issue, Live: h.Live, Revoke: h.Revoke}
}
