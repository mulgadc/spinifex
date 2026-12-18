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
	"path/filepath"
	"slices"
	"strings"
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
// admission covers the claim and the whole apply. A takeover above 0 is the
// epoch of a dead holder: its sessions are revoked before the claim.
func (e *Executor) startApply(ctx context.Context, accountID, id string, takeover int64) {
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
	if takeover > 0 {
		if err := e.revokeEpoch(ctx, accountID, id, takeover); err != nil {
			release()
			slog.WarnContext(ctx, "migration apply: no takeover, the old sessions stay", "migrationId", id, "epoch", takeover, "err", err)
			return
		}
	}
	start := e.now()
	held := false
	claimed, err := e.Store.UpdateMigration(ctx, accountID, id, func(m *Migration) error {
		switch {
		case takeover == 0:
			if err := m.canClaimApply(); err != nil {
				return err
			}
		case m.ClaimEpoch != takeover || !m.takeoverReady(start):
			return fmt.Errorf("%w: the claim of epoch %d is not ready for a takeover", errNotClaimable, takeover)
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
			slog.WarnContext(ctx, "migration apply: held, the record has effects that no checkpoint covers", "migrationId", id)
		}
		return
	}
	slog.InfoContext(ctx, "migration apply: claimed", "migrationId", id, "node", e.NodeID, "epoch", claimed.ClaimEpoch, "gen", claimed.ApplyGen)
	t := &applyTask{e: e, base: ctx, accountID: accountID, id: id, node: e.NodeID, epoch: claimed.ClaimEpoch,
		gen: claimed.ApplyGen, role: *claimed.Role, m: claimed.clone(), results: e.resultsFor(ctx)}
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
	results   *resultsWriter

	mu sync.Mutex
	m  *Migration
	// wmu allows one record write at a time, so an older snapshot never lands after a newer one.
	wmu sync.Mutex

	// The job directory, the worker run and its runner, set by run.
	dir       string
	entered   bool
	runID     string
	runner    *WorkerRunner
	resources int
	// intent is the open intent of this generation once the record holds it.
	intent *IntentPointer
	// creates are the create addresses that reached apply_start.
	creates []string
	// from is the checkpoint that the run restored, or nil.
	from *CheckpointPointer
	// lbs are the load balancer addresses of the project, in generator order.
	lbs []string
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
// of a stopped apply go on after a delete request. An error from fn stops
// the write.
func (t *applyTask) write(ctx context.Context, final bool, fn func(cur *Migration) error) (*Migration, error) {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	started := t.e.now()
	t.mu.Lock()
	snap := t.m.clone()
	t.mu.Unlock()
	got, rev, err := t.e.Store.updateRevised(ctx, t.accountID, t.id, func(cur *Migration) error {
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
			if err := fn(cur); err != nil {
				return err
			}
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
	if t.results != nil {
		t.results.note(got, rev)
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
	if t.e.WorkDirs == nil || t.e.Seal == nil {
		return errors.New("no apply work directory or seal key is configured")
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
	t.dir = t.e.WorkDirs.jobDir(t.accountID, t.id)
	if !t.e.WorkDirs.enter(t.dir) {
		return fmt.Errorf("a run of this process uses %s", t.dir)
	}
	t.entered = true
	dir := filepath.Join(t.dir, daemonProjectDir)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("clear the project directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("project directory: %w", err)
	}
	files := maps.Clone(proj.Files)
	files["copy-results.auto.tfvars.json"] = generate.CopyResultsFile(results)
	var rs *restoredState
	if m.Checkpoint != nil {
		if rs, err = t.e.restore(t.ctx, m, files); err != nil {
			return err
		}
		t.from = &rs.cp
	}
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
	if err := writeMarker(t.dir, runID); err != nil {
		return err
	}
	t.runID, t.resources = runID, len(proj.Resources)
	for _, r := range proj.Resources {
		if strings.HasPrefix(r.Address, "aws_lb.") {
			t.lbs = append(t.lbs, r.Address)
		}
	}
	w := t.e.Workers.Open(runID, WorkerHooks{Issue: t.issue, Live: t.live, Revoke: t.revoke})
	t.runner = &WorkerRunner{Worker: w, Region: t.e.Region}
	steps := tofuRun{r: t, tofu: guardedRunner{next: t.runner, before: t.live},
		dir: dir, id: t.id, prior: m.Applied, started: m.Started, beforeApply: t.openIntent, onCreate: t.onCreate,
		restored: true}
	if rs != nil {
		t.runner.State = rs.state
		steps.kept = rs.addrs
		steps.afterInit = func(ctx context.Context) error { return t.checkInit(ctx, rs) }
		steps.beforeApply = t.beforeRestoredApply(rs)
	}
	return steps.run(t.ctx, proj)
}

func (t *applyTask) onCreate(addr string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !slices.Contains(t.creates, addr) {
		t.creates = append(t.creates, addr)
	}
}

// openIntent records what the apply may change before the apply starts: it
// stores the sealed intent, then makes it the open intent of the record
// under the claim. The apply starts only when the record holds it.
func (t *applyTask) openIntent(ctx context.Context, actions map[string]string) error {
	plan := t.runner.PlanDigest()
	if !validDigest(plan) {
		return errors.New("the plan has no digest; no resource is changed")
	}
	in := ApplyIntent{AccountID: t.accountID, MigrationID: t.id, Gen: t.gen, Epoch: t.epoch, RunID: t.runID, PlanDigest: plan}
	if cp := t.snapshot().Checkpoint; cp != nil {
		in.BaseCheckpoint = cp.Digest
	}
	for addr, act := range actions {
		switch act {
		case "create":
			in.Creates = append(in.Creates, addr)
		case "import":
			in.Imports = append(in.Imports, addr)
		case "update":
			in.Updates = append(in.Updates, addr)
		}
	}
	if n := len(in.Creates) + len(in.Imports) + len(in.Updates); n > t.resources {
		return fmt.Errorf("the plan changes %d resources, more than the %d of the project; no resource is changed", n, t.resources)
	}
	slices.Sort(in.Creates)
	slices.Sort(in.Imports)
	slices.Sort(in.Updates)
	raw, err := encodeIntent(&in)
	if err != nil {
		return err
	}
	d := digestOf(raw)
	ptr := IntentPointer{Key: intentKey(t.accountID, t.id, t.gen, t.epoch, d), Digest: d, Gen: t.gen, Epoch: t.epoch,
		RunID: t.runID, State: IntentOpen}
	if err := t.e.Store.putPrivate(ctx, t.e.Seal, ptr.Key, raw); err != nil {
		return fmt.Errorf("store the apply intent: %w", err)
	}
	_, err = t.write(ctx, false, func(cur *Migration) error {
		if cur.Intent != nil && cur.Intent.State != IntentSettled {
			return errIntentOpen
		}
		cur.Intent = &ptr
		return nil
	})
	if err != nil && !errors.Is(err, errLostClaim) && !errors.Is(err, errDeleteStop) && !errors.Is(err, errIntentOpen) {
		// The write may have landed. Go on only if the record shows it.
		cur, gerr := t.e.Store.GetMigration(ctx, t.accountID, t.id)
		if gerr == nil && cur.holdsApply(t.node, t.epoch) && cur.Intent != nil && *cur.Intent == ptr {
			err = nil
		}
	}
	if err != nil {
		return fmt.Errorf("open the apply intent: %w", err)
	}
	t.mu.Lock()
	t.intent = &ptr
	t.mu.Unlock()
	return nil
}

// leave removes the project of the generation and frees the job directory.
// A run marker stays until its worker state is cleaned.
func (t *applyTask) leave() {
	if !t.entered {
		return
	}
	if err := os.RemoveAll(filepath.Join(t.dir, daemonProjectDir)); err != nil {
		slog.Warn("migration apply: remove the project", "migrationId", t.id, "err", err)
	}
	t.e.WorkDirs.tidy(t.dir)
	t.e.WorkDirs.leave(t.dir)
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
	defer t.leave()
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
	var last *WorkerResult
	var files map[string][]byte
	if t.runner != nil {
		last, files = t.runner.Last()
	}
	t.mu.Lock()
	intent := t.intent
	t.mu.Unlock()
	var he *holdError
	switch {
	case errors.Is(err, ErrWorkersRemain), errors.Is(err, ErrRevokeFailed):
		t.hold(ctx, err.Error())
		return false
	case errors.Is(cause, errLostClaim), errors.Is(err, errLostClaim):
		slog.WarnContext(t.base, "migration apply: claim lost", "migrationId", t.id, "epoch", t.epoch)
		return true
	case intent == nil && errors.As(err, &he):
		t.hold(ctx, he.reason)
		return last == nil || last.Stop != nil
	case intent != nil:
		return t.settle(ctx, err, cause, last, files)
	}
	got, werr := t.write(ctx, true, t.outcome(err, cause))
	if werr != nil {
		slog.ErrorContext(t.base, "migration apply: store the end", "migrationId", t.id, "err", werr)
		return true
	}
	t.published(got)
	// No intent opened, so the apply changed nothing: a proven stop lets the run go.
	if last == nil || last.Stop != nil {
		t.cleanRun(ctx)
	}
	return true
}

// outcome is the record change of an apply that ends done or failed.
func (t *applyTask) outcome(err, cause error) func(cur *Migration) error {
	now := ms(t.e.now())
	if err == nil {
		return func(cur *Migration) error {
			cur.ApplyState, cur.Status, cur.Phase, cur.Progress = ApplyDone, StatusSucceeded, PhaseComplete, 100
			cur.StatusMessage, cur.FinishedAt = "Migration complete", now
			return nil
		}
	}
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
	return func(cur *Migration) error {
		cur.ApplyState, cur.Status, cur.StatusMessage, cur.FinishedAt = ApplyFailed, StatusFailed, msg, now
		return nil
	}
}

// published sends the retry permit of a failed apply. A stopping daemon
// leaves it to the reconcile of the next scan.
func (t *applyTask) published(got *Migration) {
	if got.ApplyState == ApplyFailed && t.base.Err() == nil {
		if perr := t.e.publishPermit(t.base, got); perr != nil {
			slog.WarnContext(t.base, "migration apply: publish the retry permit", "migrationId", t.id, "err", perr)
		}
	}
}

// hold marks the apply held. Its intent stays open and its run keeps its
// worker state for an operator.
func (t *applyTask) hold(ctx context.Context, reason string) {
	slog.ErrorContext(t.base, "migration apply: held", "migrationId", t.id, "epoch", t.epoch, "reason", reason)
	_, err := t.write(ctx, true, func(cur *Migration) error {
		cur.ApplyState, cur.StatusMessage = ApplyHeld, msgApplyHeld+": "+reason
		return nil
	})
	if err != nil {
		slog.ErrorContext(t.base, "migration apply: store the hold", "migrationId", t.id, "err", err)
	}
}

// errNotSettled refuses a checkpoint that does not cover every effect.
var errNotSettled = errors.New("the apply is not quiescent")

// errIntentOpen refuses a second open intent.
var errIntentOpen = errors.New("another apply intent is open")

// unsettled says why the effects of the record are not all known. Each
// create that reached apply_start needs an applied entry with its ID.
func (t *applyTask) unsettled(m *Migration) string {
	if len(m.Started) > 0 {
		return fmt.Sprintf("%d resource(s) started and did not end", len(m.Started))
	}
	t.mu.Lock()
	creates := slices.Clone(t.creates)
	t.mu.Unlock()
	for _, addr := range creates {
		if !slices.ContainsFunc(m.Applied, func(a AppliedResource) bool { return a.Address == addr && a.ID != "" }) {
			return "the create of " + addr + " has no recorded ID"
		}
	}
	return ""
}

// settle commits the checkpoint of a quiescent apply and settles its intent
// in one write under the claim. Any other end holds the apply.
func (t *applyTask) settle(ctx context.Context, err, cause error, last *WorkerResult, files map[string][]byte) bool {
	released := last != nil && last.Stop != nil
	reason := ""
	switch {
	case last == nil || last.Stop == nil:
		reason = "the worker stop is not proven"
	case last.Exit == nil:
		reason = "the OpenTofu exit is not known"
	case len(last.Lock) == 0:
		reason = "the worker returned no lock file"
	default:
		reason = t.unsettled(t.snapshot())
	}
	var hdr stateHeader
	if reason == "" {
		var herr error
		if hdr, herr = readStateHeader(last.State); herr != nil {
			reason = "the worker returned no valid state: " + herr.Error()
		} else if t.from != nil && (hdr.Lineage != t.from.Lineage || hdr.Serial < t.from.Serial) {
			reason = "the state is not a successor of the restored checkpoint"
		}
	}
	if reason != "" {
		t.hold(ctx, reason)
		return released
	}
	d := digestOf(last.State)
	receipt := *last.Stop
	receipt.Node, receipt.Epoch, receipt.Gen = t.node, t.epoch, t.gen
	cp := CheckpointPointer{Key: checkpointKey(t.accountID, t.id, t.gen, t.epoch, d), Digest: d,
		Size: int64(len(last.State)), Lineage: hdr.Lineage, Serial: hdr.Serial, TofuVersion: hdr.TofuVersion,
		ProviderVersion: lockVersion(last.Lock), ProjectDigest: projectDigest(files), LockDigest: digestOf(last.Lock),
		Gen: t.gen, Epoch: t.epoch, Receipt: receipt}
	if perr := t.e.Store.putPrivate(ctx, t.e.Seal, cp.Key, last.State); perr != nil {
		t.hold(ctx, "store the checkpoint: "+perr.Error())
		return released
	}
	t.mu.Lock()
	intent := *t.intent
	t.mu.Unlock()
	end := t.outcome(err, cause)
	endpoint := ""
	if err == nil {
		endpoint = t.endpoint(last.State)
	}
	got, werr := t.write(ctx, true, func(cur *Migration) error {
		if cur.Intent == nil || *cur.Intent != intent {
			return errLostClaim
		}
		if why := t.unsettled(cur); why != "" {
			return fmt.Errorf("%w: %s", errNotSettled, why)
		}
		ledger, lerr := ledgerDigest(cur)
		if lerr != nil {
			return lerr
		}
		ptr := cp
		ptr.LedgerDigest = ledger
		settled := intent
		settled.State = IntentSettled
		cur.Checkpoint, cur.Intent = &ptr, &settled
		if endpoint != "" {
			cur.Endpoint = endpoint
		}
		return end(cur)
	})
	switch {
	case errors.Is(werr, errLostClaim):
		slog.WarnContext(t.base, "migration apply: claim lost before the checkpoint", "migrationId", t.id, "epoch", t.epoch)
		return true
	case werr != nil:
		t.hold(ctx, "commit the checkpoint: "+werr.Error())
		return released
	}
	t.published(got)
	t.cleanRun(ctx)
	return true
}

// endpoint is the DNS name of the first load balancer of the project, read
// from the final state. It is empty when the project has none.
func (t *applyTask) endpoint(state []byte) string {
	if len(t.lbs) == 0 {
		return ""
	}
	insts, err := stateInstances(state)
	if err != nil {
		slog.WarnContext(t.base, "migration apply: no endpoint, the state does not decode", "migrationId", t.id, "err", err)
		return ""
	}
	for _, in := range insts {
		if in.addr != t.lbs[0] {
			continue
		}
		if dns, ok := in.attrs["dns_name"].(string); ok && dns != "" {
			return dns
		}
		break
	}
	slog.WarnContext(t.base, "migration apply: no endpoint, the state has no DNS name", "migrationId", t.id, "address", t.lbs[0])
	return ""
}

// cleanRun removes the worker state of this generation's run and its marker.
func (t *applyTask) cleanRun(ctx context.Context) {
	if t.runID == "" {
		return
	}
	if err := t.e.WorkDirs.cleanRun(ctx, t.dir, t.runID); err != nil {
		slog.WarnContext(t.base, "migration apply: the worker state stays", "migrationId", t.id, "runId", t.runID, "err", err)
	}
}

// cleanCovered cleans the worker state of the run that the checkpoint of m
// covers, when this node still has its marker after a crash.
func (e *Executor) cleanCovered(ctx context.Context, m *Migration) {
	cp := m.Checkpoint
	if e.WorkDirs == nil || cp == nil || cp.Receipt.Node != e.NodeID || !validRunID(cp.Receipt.RunID) {
		return
	}
	dir := e.WorkDirs.jobDir(m.AccountID, m.MigrationID)
	if _, err := os.Lstat(filepath.Join(dir, daemonRunsDir, cp.Receipt.RunID)); err != nil {
		return
	}
	if !e.WorkDirs.enter(dir) {
		return
	}
	defer e.WorkDirs.leave(dir)
	if err := e.WorkDirs.cleanRun(ctx, dir, cp.Receipt.RunID); err != nil {
		slog.WarnContext(ctx, "migration apply: clean a covered run", "migrationId", m.MigrationID, "err", err)
		return
	}
	e.WorkDirs.tidy(dir)
}
