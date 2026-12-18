package run

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/nats-io/nats.go/jetstream"
)

// ApplyEndRecordTimeout bounds the write of an apply's end after the daemon
// stops. The daemon's copy exit wait must include it.
const ApplyEndRecordTimeout = 3 * time.Second

// applySlots is how many applies one daemon runs at a time.
const applySlots = 1

// WorkerHooks are the claim-bound calls that a worker run makes. Issue mints
// a role session, Live proves the claim and the seal before each credential
// request, and Revoke removes the sessions of the given keys.
type WorkerHooks struct {
	Issue  func(ctx context.Context) (aws.Credentials, error)
	Live   func(ctx context.Context) error
	Revoke func(ctx context.Context, accessKeyIDs []string) error
}

// ApplyWorkers opens the worker of one apply run. Every command of the run
// goes to the same worker.
type ApplyWorkers interface {
	Open(runID string, h WorkerHooks) Worker
}

// guardedRunner runs before ahead of each command, so no command starts
// after the claim moved.
type guardedRunner struct {
	next   Runner
	before func(ctx context.Context) error
}

var _ Runner = guardedRunner{}

func (g guardedRunner) Run(ctx context.Context, dir string, env []string, line func(string), args ...string) error {
	if err := g.before(ctx); err != nil {
		return err
	}
	return g.next.Run(ctx, dir, env, line, args...)
}

// newRunID is the 16 hex character ID of one worker run.
func newRunID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// startApply claims the apply of one record and runs it off the scan. The
// admission covers the claim and the whole apply.
func (e *Executor) startApply(ctx context.Context, accountID, id string) {
	select {
	case e.applySlots <- struct{}{}:
	default:
		return
	}
	handed := false
	defer func() {
		if !handed {
			<-e.applySlots
		}
	}()
	if e.Admissions == nil {
		slog.WarnContext(ctx, "migration apply: no admission gate, nothing claimed", "migrationId", id)
		return
	}
	release, err := e.Admissions.Admit(ctx, accountID, "apply")
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "migration apply: not claimed, no admission", "migrationId", id, "err", err)
		}
		return
	}
	start := e.now()
	held := false
	claimed, err := e.Store.UpdateMigration(ctx, accountID, id, func(m *Migration) error {
		if err := m.canClaimApply(); err != nil {
			return err
		}
		held = m.claimApply(e.NodeID, start)
		return nil
	})
	if err != nil || held {
		release()
		if err != nil && !errors.Is(err, errNotClaimable) && !errors.Is(err, ErrNotFound) && ctx.Err() == nil {
			slog.WarnContext(ctx, "migration apply: claim failed", "migrationId", id, "err", err)
		}
		if held {
			slog.WarnContext(ctx, "migration apply: held, a later generation cannot read the state", "migrationId", id)
		}
		return
	}
	slog.InfoContext(ctx, "migration apply: claimed", "migrationId", id, "node", e.NodeID, "epoch", claimed.ClaimEpoch, "gen", claimed.ApplyGen)
	t := &applyTask{e: e, base: ctx, accountID: accountID, id: id, node: e.NodeID, epoch: claimed.ClaimEpoch,
		gen: claimed.ApplyGen, role: *claimed.Role, m: claimed.clone()}
	t.ctx, t.cancel = context.WithCancelCause(ctx)
	handed = true
	e.applies.Go(func() {
		defer func() { <-e.applySlots }()
		t.runAndEnd(release)
	})
}

// applyTask is the apply of one claimed generation.
type applyTask struct {
	e         *Executor
	base      context.Context
	ctx       context.Context
	cancel    context.CancelCauseFunc
	accountID string
	id        string
	node      string
	epoch     int64
	gen       int64
	role      RoleBinding

	mu sync.Mutex
	m  *Migration
	// wmu allows one record write at a time, so an older snapshot never lands after a newer one.
	wmu sync.Mutex
}

var _ applyRecorder = (*applyTask)(nil)

func (t *applyTask) update(fn func(*Migration)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	fn(t.m)
}

func (t *applyTask) flushNow(ctx context.Context) error {
	_, err := t.write(ctx, false, nil)
	return err
}

// write stores the apply fields under the claim and renews the lease. A lost
// claim or a delete request stops the write and the task. final lets the end
// of a stopped apply go on after a delete request.
func (t *applyTask) write(ctx context.Context, final bool, fn func(cur *Migration)) (*Migration, error) {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	started := t.e.now()
	t.mu.Lock()
	snap := t.m.clone()
	t.mu.Unlock()
	got, err := t.e.Store.UpdateMigration(ctx, t.accountID, t.id, func(cur *Migration) error {
		if !cur.holdsApply(t.node, t.epoch) {
			return errLostClaim
		}
		if cur.DeleteRequested && !final {
			return errDeleteStop
		}
		cur.Phase, cur.StatusMessage, cur.Progress = snap.Phase, snap.StatusMessage, snap.Progress
		cur.Applied, cur.Started, cur.Plan, cur.Planned, cur.Log = snap.Applied, snap.Started, snap.Plan, snap.Planned, snap.Log
		cur.Endpoint = snap.Endpoint
		if fn != nil {
			fn(cur)
		}
		cur.renew(started)
		return nil
	})
	if err != nil {
		if errors.Is(err, errLostClaim) || errors.Is(err, errDeleteStop) {
			t.cancel(err)
		}
		return nil, err
	}
	return got, nil
}

// live proves at the stream leader that this epoch still holds the apply and
// that the account is not sealed. It runs before each command and each
// credential request of the worker.
func (t *applyTask) live(ctx context.Context) error {
	if t.ctx.Err() != nil {
		return context.Cause(t.ctx)
	}
	if _, err := t.write(ctx, false, nil); err != nil {
		return err
	}
	seals, ok := t.e.Admissions.(accounttermination.SealReader)
	if !ok {
		return fmt.Errorf("%w: no seal reader", errRoleUnavailable)
	}
	sealed, err := seals.Sealed(ctx, t.accountID)
	if err != nil {
		return fmt.Errorf("%w: read the account seal: %w", errRoleUnavailable, err)
	}
	if sealed {
		t.cancel(errSealedAccount)
		return errSealedAccount
	}
	return nil
}

// issue mints a passed-role session for the worker. The session is released
// only after live passes; a failed issue stops the apply.
func (t *applyTask) issue(ctx context.Context) (aws.Credentials, error) {
	if t.e.Roles == nil {
		err := fmt.Errorf("%w: this node has no role session issuer", errRoleUnavailable)
		t.cancel(err)
		return aws.Credentials{}, err
	}
	c, err := t.e.Roles.IssueRoleSession(ctx, t.accountID, t.role, t.id, t.epoch, t.live)
	if err != nil {
		err = roleIssueError(err)
		t.cancel(err)
		return aws.Credentials{}, err
	}
	return aws.Credentials{
		AccessKeyID: aws.ToString(c.AccessKeyId), SecretAccessKey: aws.ToString(c.SecretAccessKey),
		SessionToken: aws.ToString(c.SessionToken), CanExpire: true, Expires: aws.ToTime(c.Expiration), Source: "spinifex-migration-role",
	}, nil
}

// revoke removes the sessions of keys, or every session of the epoch when
// the issuer cannot revoke by key.
func (t *applyTask) revoke(ctx context.Context, keys []string) error {
	if t.e.Roles == nil {
		if len(keys) == 0 {
			return nil
		}
		return errors.New("no role session issuer to revoke the sessions")
	}
	if k, ok := t.e.Roles.(RoleSessionKeys); ok {
		return k.RevokeRoleSessionKeys(ctx, keys)
	}
	return t.e.Roles.RevokeRoleSessions(ctx, t.accountID, t.id, t.epoch)
}

// watch follows the record, so a delete request or a new holder stops the
// apply at once.
func (t *applyTask) watch(stop <-chan struct{}) {
	w, err := t.e.Store.WatchMigration(t.base, t.accountID, t.id)
	if err != nil {
		slog.WarnContext(t.base, "migration apply: watch record", "migrationId", t.id, "err", err)
		return
	}
	defer func() { _ = w.Stop() }()
	for {
		select {
		case <-stop:
			return
		case <-t.ctx.Done():
			return
		case e, ok := <-w.Updates():
			if !ok {
				return
			}
			if e == nil || e.Operation() != jetstream.KeyValuePut {
				continue
			}
			var cur Migration
			if json.Unmarshal(e.Value(), &cur) != nil {
				continue
			}
			switch {
			case cur.DeleteRequested:
				t.cancel(errDeleteStop)
			case !cur.holdsApply(t.node, t.epoch):
				t.cancel(errLostClaim)
			}
		}
	}
}

// flushLoop writes progress and renews the lease.
func (t *applyTask) flushLoop(stop <-chan struct{}) {
	every := t.e.FlushEvery
	if every <= 0 {
		every = 2 * time.Second
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.ctx.Done():
			return
		case <-tick.C:
			if err := t.flushNow(t.ctx); err != nil && t.ctx.Err() == nil {
				slog.WarnContext(t.base, "migration apply: store progress", "migrationId", t.id, "err", err)
			}
		}
	}
}

// run makes the project with the copy results and runs OpenTofu in a worker.
func (t *applyTask) run() error {
	m := t.snapshot()
	results, ok := copiedResults(m)
	if !ok {
		return errors.New("the copy results are incomplete")
	}
	if t.e.WorkDir == "" {
		return errors.New("no apply work directory is configured")
	}
	a, err := t.e.Store.GetAssessment(t.ctx, t.accountID, m.AssessmentID)
	if err != nil {
		return fmt.Errorf("read the assessment: %w", err)
	}
	if a.Map == nil || a.Summary == nil {
		return fmt.Errorf("assessment %s is not complete", m.AssessmentID)
	}
	proj, err := t.e.generateProject(a, t.accountID, t.id)
	if err != nil {
		return fmt.Errorf("generate the project: %w", err)
	}
	dir, err := os.MkdirTemp(t.e.WorkDir, "apply-")
	if err != nil {
		return fmt.Errorf("project directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	files := maps.Clone(proj.Files)
	files["copy-results.auto.tfvars.json"] = generate.CopyResultsFile(results)
	if err := writeProject(dir, files); err != nil {
		return err
	}
	if err := t.live(t.ctx); err != nil {
		return err
	}
	if err := t.e.Store.PutProject(t.ctx, t.accountID, t.id, files); err != nil {
		return err
	}
	runID, err := newRunID()
	if err != nil {
		return fmt.Errorf("make the run ID: %w", err)
	}
	w := t.e.Workers.Open(runID, WorkerHooks{Issue: t.issue, Live: t.live, Revoke: t.revoke})
	steps := tofuRun{r: t, tofu: guardedRunner{next: &WorkerRunner{Worker: w, Region: t.e.Region}, before: t.live},
		dir: dir, id: t.id, prior: m.Applied, started: m.Started}
	return steps.run(t.ctx, proj)
}

func (t *applyTask) snapshot() *Migration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m.clone()
}

// runAndEnd runs the apply and records its end. The admission is released
// only when the worker's stop is proven.
func (t *applyTask) runAndEnd(release accounttermination.Release) {
	defer t.cancel(nil)
	stop := make(chan struct{})
	var bg sync.WaitGroup
	bg.Go(func() { t.watch(stop) })
	bg.Go(func() { t.flushLoop(stop) })
	err := t.run()
	close(stop)
	bg.Wait()
	if t.end(err) {
		release()
		return
	}
	slog.Error("migration apply: the worker stop is not proven; the admission is kept", "migrationId", t.id, "epoch", t.epoch)
}

// end records the end of the generation and says whether the admission can
// be released.
func (t *applyTask) end(err error) bool {
	cause := context.Cause(t.ctx)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.base), ApplyEndRecordTimeout)
	defer cancel()
	now := ms(t.e.now())
	var fn func(cur *Migration)
	released := true
	switch {
	case errors.Is(err, ErrWorkersRemain), errors.Is(err, ErrRevokeFailed):
		released = false
		fn = func(cur *Migration) {
			cur.ApplyState, cur.StatusMessage = ApplyHeld, msgApplyHeld+": "+err.Error()
		}
	case errors.Is(cause, errLostClaim), errors.Is(err, errLostClaim):
		slog.WarnContext(t.base, "migration apply: claim lost", "migrationId", t.id, "epoch", t.epoch)
		return true
	case err == nil:
		fn = func(cur *Migration) {
			cur.ApplyState, cur.Status, cur.Phase, cur.Progress = ApplyDone, StatusSucceeded, PhaseComplete, 100
			cur.StatusMessage, cur.FinishedAt = "Migration complete", now
		}
	default:
		msg := err.Error()
		switch {
		case t.base.Err() != nil:
			msg = "The daemon stopped during the apply. Retry the migration."
		case errors.Is(cause, errDeleteStop), errors.Is(err, errDeleteStop):
			msg = msgDeleteStopped
		case errors.Is(cause, errSealedAccount), errors.Is(err, errSealedAccount):
			msg = msgAccountClosed
		}
		slog.WarnContext(t.base, "migration apply: failed", "migrationId", t.id, "err", err)
		fn = func(cur *Migration) {
			cur.ApplyState, cur.Status, cur.StatusMessage, cur.FinishedAt = ApplyFailed, StatusFailed, msg, now
		}
	}
	got, werr := t.write(ctx, true, fn)
	if werr != nil {
		slog.ErrorContext(t.base, "migration apply: store the end", "migrationId", t.id, "err", werr)
		return released
	}
	// A stopping daemon leaves the permit to the reconcile of the next scan.
	if got.ApplyState == ApplyFailed && t.base.Err() == nil {
		if perr := t.e.publishPermit(t.base, got); perr != nil {
			slog.WarnContext(t.base, "migration apply: publish the retry permit", "migrationId", t.id, "err", perr)
		}
	}
	return released
}
