package migrationworker

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
)

// JobWorker runs each command of one job in the same worker instance, so the
// instance's state directory keeps the providers and the plan between them.
type JobWorker struct {
	Launcher  *Launcher
	RunID     string
	CAPEM     []byte
	Endpoints []string
	Issue     func(ctx context.Context) (aws.Credentials, error)
	Live      func(ctx context.Context) error
	Revoke    func(ctx context.Context, accessKeyIDs []string) error
}

var _ run.Worker = (*JobWorker)(nil)

// RunWorker runs the command and stops the worker unit.
func (w *JobWorker) RunWorker(ctx context.Context, job run.WorkerJob) (run.WorkerResult, error) {
	return w.Launcher.Run(ctx, Job{RunID: w.RunID, Args: job.Args, Region: job.Region, Files: job.Files,
		CAPEM: w.CAPEM, Endpoints: w.Endpoints, Issue: w.Issue, Live: w.Live, Revoke: w.Revoke, Line: job.Line,
		PlanDigest: job.PlanDigest, State: job.State})
}
