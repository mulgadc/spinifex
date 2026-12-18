package daemon

import (
	"fmt"
	"net/url"
	"path/filepath"
	"slices"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	"github.com/mulgadc/spinifex/spinifex/runtime/migrationworker"
)

// migrationApplyWorkers opens one worker job per apply run.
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

// migrationApplyDirs is the apply work root of this daemon. The executor and
// the cleanup get the same object, so an apply and a retire share one lock.
func (d *Daemon) migrationApplyDirs() *run.DaemonWorkDirs {
	d.migrationDirsOnce.Do(func() {
		d.migrationDirs = &run.DaemonWorkDirs{Clean: d.migrationWorkers().Clean}
		if d.config != nil && d.config.BaseDir != "" {
			d.migrationDirs.Root = filepath.Join(d.config.BaseDir, "migration-apply")
		}
	})
	return d.migrationDirs
}

// daemonApplyOn is true when this node runs the apply of jobs with a role.
func (d *Daemon) daemonApplyOn() bool {
	return d.config != nil && d.config.Migration.DaemonApplyOn()
}

// wireDaemonApply gives the executor the apply of jobs with a role when the
// node turns daemon apply on. Otherwise the executor only copies.
func (d *Daemon) wireDaemonApply(ex *run.Executor, masterKey, caPEM []byte, cfg run.Config) error {
	if !d.daemonApplyOn() {
		return nil
	}
	seal, err := run.SealFromMasterKey(masterKey)
	if err != nil {
		return fmt.Errorf("%w: %w", errMigrationCopyUnavailable, err)
	}
	endpoints, err := relayEndpoints(cfg.Endpoints.EC2, cfg.Endpoints.S3)
	if err != nil {
		return fmt.Errorf("%w: %w", errMigrationCopyUnavailable, err)
	}
	ex.Workers = migrationApplyWorkers{launcher: d.migrationWorkers(), caPEM: caPEM, endpoints: endpoints}
	ex.WorkDirs = d.migrationApplyDirs()
	ex.Seal = seal
	ex.Identities = run.SignedIdentities{Config: cfg}
	return nil
}

// relayEndpoints are the host:port values of the node endpoints that a
// worker may reach through its relay.
func relayEndpoints(urls ...string) ([]string, error) {
	var out []string
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("the endpoint %q has no host and port", raw)
		}
		if !slices.Contains(out, u.Host) {
			out = append(out, u.Host)
		}
	}
	return out, nil
}
