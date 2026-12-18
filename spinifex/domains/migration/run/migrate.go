package run

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	elbv2 "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/discover"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/nats-io/nats.go/jetstream"
)

// TagKey marks every AWS snapshot and Spinifex resource a migration makes.
const TagKey = "spinifex-migration"

const (
	snapshotWait  = 2 * time.Hour
	volumeWait    = 10 * time.Minute
	copyWorkers   = 16
	objectWorkers = 8
	waitMaxDelay  = 15 * time.Second
	writeSlots    = 2
)

// fastPoll caps the backoff of an SDK waiter so a finished snapshot is seen soon.
func fastPoll[T any](o *T) {
	switch w := any(o).(type) {
	case *ec2.SnapshotCompletedWaiterOptions:
		w.MaxDelay = waitMaxDelay
	case *ec2.VolumeAvailableWaiterOptions:
		w.MinDelay, w.MaxDelay = 2*time.Second, waitMaxDelay
	}
}

func (s *Service) localEC2(lc localCredentials) *ec2.Client {
	return ec2.NewFromConfig(s.localConfig(lc), func(o *ec2.Options) { o.BaseEndpoint = aws.String(s.Config.Endpoints.EC2) })
}

func (s *Service) localELB(lc localCredentials) *elbv2.Client {
	return elbv2.NewFromConfig(s.localConfig(lc), func(o *elbv2.Options) { o.BaseEndpoint = aws.String(s.Config.Endpoints.ELBv2) })
}

func (s *Service) localZones(ctx context.Context, lc localCredentials) ([]string, error) {
	out, err := s.localEC2(lc).DescribeAvailabilityZones(ctx, &ec2.DescribeAvailabilityZonesInput{})
	if err != nil {
		return nil, err
	}
	var azs []string
	for _, z := range out.AvailabilityZones {
		azs = append(azs, aws.ToString(z.ZoneName))
	}
	slices.Sort(azs)
	return azs, nil
}

// StartMigration records the copy obligation and returns. The daemon executor
// copies the data, and the apply watcher then applies the project. While the
// daemons apply, a start must pass a role.
func (s *Service) StartMigration(ctx context.Context, p Principal, assessmentID, clientToken string) (string, error) {
	if s.roleStarts() {
		return "", ErrRoleRequired
	}
	release, err := s.admit(ctx, p.AccountID, "start-migration")
	if err != nil {
		return "", err
	}
	defer release()
	rec, err := s.startable(ctx, p.AccountID, assessmentID)
	if err != nil {
		return "", err
	}
	id, err := newID("mig")
	if err != nil {
		return "", err
	}
	if clientToken != "" {
		bound, err := s.Store.ClaimToken(ctx, p.AccountID, clientToken, id)
		if err != nil {
			return "", err
		}
		if bound != id {
			// A repeated request names the migration of the first one and leaves its apply session alone.
			if _, err := s.Store.GetMigration(ctx, p.AccountID, bound); !errors.Is(err, ErrNotFound) {
				return bound, err
			}
			id = bound
		}
	}
	lc, err := s.mintLocal(p)
	if err != nil {
		return "", err
	}
	token, err := newID("sess")
	if err != nil {
		return "", err
	}
	s.hold(p.AccountID, id, token, lc)
	m := &Migration{MigrationID: id, AccountID: p.AccountID, AssessmentID: assessmentID, ConnectionID: rec.ConnectionID,
		Status: StatusRunning, Phase: PhaseCopy, StatusMessage: "Waiting for a node to copy the data", CreatedAt: s.now().UnixMilli(),
		Applied: []AppliedResource{}, CopyState: CopyRequested, Principal: &p, ApplyNode: s.NodeID, ApplyToken: token}
	if err := s.Store.CreateMigration(ctx, m); err != nil {
		// The session of this request is dropped. The record keeps the session of the request that made it.
		s.take(p.AccountID, id, token)
		if errors.Is(err, ErrExists) {
			return id, nil
		}
		return "", err
	}
	return id, nil
}

// startable checks that an assessment can start a migration and returns
// its connection.
func (s *Service) startable(ctx context.Context, accountID, assessmentID string) (connect.Record, error) {
	a, err := s.Store.GetAdmission(ctx, accountID, assessmentID)
	if errors.Is(err, ErrNotFound) {
		return connect.Record{}, refused("assessment %s has no admission record, for example because it was made before this release; run a new assessment", assessmentID)
	}
	if err != nil {
		return connect.Record{}, err
	}
	if a.Status != StatusSucceeded || !a.Complete {
		return connect.Record{}, refused("assessment %s is not complete", assessmentID)
	}
	if a.Blocked {
		return connect.Record{}, refused("assessment %s holds resources that Spinifex cannot create", assessmentID)
	}
	switch {
	case a.RecordBytes == 0 || a.ProjectBytes == 0:
		return connect.Record{}, refused("assessment %s has no size record, for example because it was made before this release; run a new assessment", assessmentID)
	case a.RecordBytes > maxRecordBytes:
		return connect.Record{}, refused("a migration of assessment %s needs a record of %d KiB, above the limit of %d KiB; split the workload with the selector", assessmentID, a.RecordBytes>>10, maxRecordBytes>>10)
	case a.ProjectBytes > maxProjectBytes:
		return connect.Record{}, refused("the project of assessment %s is %d KiB, above the limit of %d MiB; split the workload with the selector", assessmentID, a.ProjectBytes>>10, maxProjectBytes>>20)
	}
	rec, err := s.activeConnection(ctx, accountID, a.ConnectionID)
	if err != nil {
		return connect.Record{}, err
	}
	if rec.DataRoleARN == "" {
		return connect.Record{}, refused("the connection has no data-copy role; update the stack")
	}
	return rec, nil
}

// ErrRoleRequired refuses a start with no role while the daemons apply.
var ErrRoleRequired = fmt.Errorf("%w: ServiceRoleArn is required", ErrRefused)

// roleStarts is true while this gateway admits the jobs that pass a role.
func (s *Service) roleStarts() bool { return s.RoleStarts != nil && s.RoleStarts() }

// ErrStartMismatch means the client token is bound to another start.
var ErrStartMismatch = fmt.Errorf("%w: the client token is bound to another start", ErrRefused)

// RoleDelegate checks that the caller may pass roleARN to the migration
// service and that the role trusts it, and returns the role it checked. It is
// the only IAM read of a start or a retry.
type RoleDelegate func(ctx context.Context, roleARN string) (RoleBinding, error)

// StartMigrationWithRole binds the client token to the exact assessment and
// role of a start, then makes its job. A replay of the same start returns the
// bound job, reads no role and writes nothing; any other start under the
// token is a mismatch. Only a new start calls delegate.
func (s *Service) StartMigrationWithRole(ctx context.Context, p Principal, assessmentID, clientToken, roleARN string, delegate RoleDelegate) (string, error) {
	if !s.roleStarts() {
		return "", capability.Refusal()
	}
	release, err := s.admit(ctx, p.AccountID, "start-migration")
	if err != nil {
		return "", err
	}
	defer release()
	if clientToken != "" {
		cur, err := s.Store.readToken(ctx, p.AccountID, clientToken)
		if err == nil {
			return replayedStart(cur, assessmentID, roleARN)
		}
		if !errors.Is(err, ErrNotFound) {
			return "", err
		}
	}
	role, err := delegate(ctx, roleARN)
	if err != nil {
		return "", err
	}
	if _, err := s.startable(ctx, p.AccountID, assessmentID); err != nil {
		return "", err
	}
	id, err := newID("mig")
	if err != nil {
		return "", err
	}
	role.SessionName = roleSessionName(id)
	b := StartBinding{AccountID: p.AccountID, AssessmentID: assessmentID, MigrationID: id, Role: role}
	cur, err := s.Store.bindStart(ctx, cmp.Or(clientToken, id), b)
	if err != nil {
		return "", err
	}
	if cur.ID != id {
		return replayedStart(cur, assessmentID, roleARN)
	}
	return id, s.materialise(ctx, b)
}

// replayedStart returns the job of a bound token when the replay names the
// same assessment and role. A bare legacy token binds no role.
func replayedStart(cur boundToken, assessmentID, roleARN string) (string, error) {
	if cur.Start == nil || cur.Start.AssessmentID != assessmentID || cur.Start.Role.RoleARN != roleARN {
		return "", ErrStartMismatch
	}
	return cur.ID, nil
}

// MaterialiseStart makes the job of an accepted start under its original ID
// when the process that accepted it stopped first. A sealed account is
// refused, and a job that is there already is left as it is.
func (s *Service) MaterialiseStart(ctx context.Context, b StartBinding) error {
	release, err := s.admit(ctx, b.AccountID, "materialise-start")
	if err != nil {
		return err
	}
	defer release()
	return s.materialise(ctx, b)
}

func (s *Service) materialise(ctx context.Context, b StartBinding) error {
	if err := b.check(b.AccountID); err != nil {
		return err
	}
	a, err := s.Store.GetAdmission(ctx, b.AccountID, b.AssessmentID)
	if err != nil {
		return err
	}
	role := b.Role
	m := &Migration{MigrationID: b.MigrationID, AccountID: b.AccountID, AssessmentID: b.AssessmentID, ConnectionID: a.ConnectionID,
		Status: StatusRunning, Phase: PhaseCopy, StatusMessage: "Waiting for a node to copy the data", CreatedAt: s.now().UnixMilli(),
		Applied: []AppliedResource{}, CopyState: CopyRequested, Role: &role}
	permit := &RetryPermit{AccountID: b.AccountID, MigrationID: b.MigrationID, Role: role, Gen: 1, State: PermitIdle}
	if err := s.Store.createPermit(ctx, permit); err != nil {
		return err
	}
	if err := s.Store.CreateMigration(ctx, m); err != nil && !errors.Is(err, ErrExists) {
		return err
	}
	return nil
}

// GenerateProject makes the project of an assessment. The executor and the
// apply use the same generation.
func GenerateProject(cfg Config, a *Assessment, accountID, id string) (*generate.Project, error) {
	return generate.Generate(a.Map, generate.Options{MigrationID: id, AccountID: accountID, Region: cfg.Region,
		Endpoints: cfg.Endpoints, GuestS3Endpoint: cfg.GuestS3Endpoint, CAPEM: cfg.CAPEM, AZMap: a.Summary.AZMap})
}

func (s *Service) generate(a *Assessment, accountID, id string) (*generate.Project, error) {
	return GenerateProject(s.Config, a, accountID, id)
}

func heldKey(accountID, id, token string) string { return accountID + "/" + id + "/" + token }

// hold keeps the caller session of one start request in memory for its apply.
// The token names the request, so a request that loses the record cannot touch
// the session of the request that made it.
func (s *Service) hold(accountID, id, token string, lc localCredentials) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == nil {
		s.held = map[string]localCredentials{}
	}
	s.held[heldKey(accountID, id, token)] = lc
}

func (s *Service) take(accountID, id, token string) (localCredentials, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lc, ok := s.held[heldKey(accountID, id, token)]
	delete(s.held, heldKey(accountID, id, token))
	return lc, ok
}

// ErrRoleReplaced means the role of a job was deleted and made again under
// the same ARN, so the job cannot act as the role that it started with.
var ErrRoleReplaced = fmt.Errorf("%w: the role of the migration was replaced", ErrRefused)

// RetryMigration runs the plan and the apply of a failed migration again in its
// project directory and state, with the data it already copied. A job with a
// role checks the role again through delegate before it writes. A job with a
// retry permit only records the request; the daemon applies it.
func (s *Service) RetryMigration(ctx context.Context, p Principal, migrationID string, delegate RoleDelegate) error {
	release, err := s.admit(ctx, p.AccountID, "retry-migration")
	if err != nil {
		return err
	}
	running := false
	defer func() {
		if !running {
			release()
		}
	}()
	if len(migrationID) <= maxJobIDBytes && validJobID("mig", migrationID) {
		if handled, err := s.retryByPermit(ctx, p.AccountID, migrationID, delegate); handled {
			return err
		}
	}
	m, err := s.Store.GetMigration(ctx, p.AccountID, migrationID)
	if err != nil {
		return err
	}
	authorized, err := retryRole(ctx, m, s.roleStarts(), delegate)
	if err != nil {
		return err
	}
	if m.Status != StatusFailed {
		return refused("migration %s has not failed", migrationID)
	}
	if err := s.applyHere(m); err != nil {
		return err
	}
	results, ok := copiedResults(m)
	if !ok || !m.PlanStored || m.CopyState != CopyCopied {
		return refused("migration %s did not finish its copy; start a new migration", migrationID)
	}
	lc, err := s.mintLocal(p)
	if err != nil {
		return err
	}
	cur, err := s.Store.UpdateMigration(ctx, p.AccountID, migrationID, func(cur *Migration) error {
		if cur.Status != StatusFailed {
			return refused("migration %s is running", migrationID)
		}
		if authorized != nil && (cur.Role == nil || *cur.Role != *authorized || cur.FinishedAt != m.FinishedAt) {
			return refused("migration %s changed while its role was checked; try again", migrationID)
		}
		if err := s.applyHere(cur); err != nil {
			return err
		}
		cur.Status, cur.Phase, cur.StatusMessage, cur.FinishedAt = StatusRunning, PhasePlan, "Planning the generated project", 0
		if !cur.ApplyStarted {
			cur.ApplyNode = s.NodeID
		}
		return nil
	})
	if err != nil {
		return err
	}
	running = true
	go s.prepareApply(cur, results, lc, release)
	return nil
}

// retryRole checks the role of a job through delegate and returns the binding
// that it authorized. A job without a role needs no check; a job with one is
// refused while this gateway admits no role jobs.
func retryRole(ctx context.Context, m *Migration, roleStarts bool, delegate RoleDelegate) (*RoleBinding, error) {
	if m.Role == nil {
		return nil, nil
	}
	if !roleStarts || delegate == nil {
		return nil, capability.Refusal()
	}
	role, err := delegate(ctx, m.Role.RoleARN)
	if err != nil {
		return nil, err
	}
	if role.RoleID != m.Role.RoleID {
		return nil, fmt.Errorf("%w: migration %s", ErrRoleReplaced, m.MigrationID)
	}
	authorized := *m.Role
	return &authorized, nil
}

// prepareApply loads the assessment and makes the project, off the request,
// and applies. The apply takes over the request's admission.
func (s *Service) prepareApply(m *Migration, results generate.CopyResults, lc localCredentials, release accounttermination.Release) {
	handed := false
	defer func() {
		if !handed {
			release()
		}
	}()
	ctx, untrack := s.track(s.background(), m.AccountID)
	defer untrack()
	a, err := s.Store.GetAssessment(ctx, m.AccountID, m.AssessmentID)
	if err == nil && (a.Map == nil || a.Summary == nil) {
		err = fmt.Errorf("assessment %s is not complete", m.AssessmentID)
	}
	var proj *generate.Project
	if err == nil {
		proj, err = s.generate(a, m.AccountID, m.MigrationID)
	}
	if err == nil {
		err = context.Cause(ctx)
	}
	if err != nil {
		s.failMigration(context.WithoutCancel(ctx), m.AccountID, m.MigrationID, stoppedMessage(ctx, err))
		return
	}
	handed = true
	s.runApply(m, a, proj, results, lc, release)
}

// applyHere refuses a retry on a gateway that does not hold the OpenTofu
// state of the migration.
func (s *Service) applyHere(m *Migration) error {
	if m.ApplyNode == ApplyNodeDaemon {
		return refused("migration %s is applied by the daemon; retry it when its apply failed", m.MigrationID)
	}
	if m.ApplyStarted && m.ApplyNode != s.NodeID {
		return refused("Retry this migration through the gateway on node %s; its OpenTofu state is there.", m.ApplyNode)
	}
	return nil
}

// copiedResults returns the copy results of a migration whose every copy succeeded.
func copiedResults(m *Migration) (generate.CopyResults, bool) {
	r := generate.CopyResults{RootAMI: map[string]string{}, Volumes: map[string]string{}}
	for _, b := range m.Buckets {
		if b.Status != StatusSucceeded {
			return r, false
		}
	}
	for _, v := range m.Volumes {
		switch {
		case v.Status != StatusSucceeded:
			return r, false
		case v.Root && v.ImageID != "":
			r.RootAMI[v.Address] = v.ImageID
		case !v.Root && v.TargetVolumeID != "":
			r.Volumes[v.Address] = v.TargetVolumeID
		default:
			return r, false
		}
	}
	return r, true
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "instance"
	}
	return b.String()
}

// applyRun is the local copy of a record that an apply changes. The apply
// owns these fields: the phase, the progress and the lines of its tofu runs.
type applyRun struct {
	s  *Service
	mu sync.Mutex
	m  *Migration
}

func (r *applyRun) update(fn func(*Migration)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(r.m)
}

// flush writes the apply fields on the newest record.
func (r *applyRun) flush(ctx context.Context, final func(cur *Migration)) error {
	r.mu.Lock()
	snap := r.m.clone()
	r.mu.Unlock()
	_, err := r.s.Store.UpdateMigration(ctx, snap.AccountID, snap.MigrationID, func(cur *Migration) error {
		cur.Phase, cur.StatusMessage, cur.Progress = snap.Phase, snap.StatusMessage, snap.Progress
		cur.Applied, cur.Started, cur.Plan, cur.Planned, cur.Log = snap.Applied, snap.Started, snap.Plan, snap.Planned, snap.Log
		cur.Endpoint, cur.ApplyStarted = snap.Endpoint, snap.ApplyStarted
		if final != nil {
			final(cur)
		}
		return nil
	})
	return err
}

// runApply applies a project, writes its end and then releases the admission,
// before a drain sees the apply end. The admission stays held while a process
// that OpenTofu started may still run.
func (s *Service) runApply(m *Migration, a *Assessment, proj *generate.Project, results generate.CopyResults, lc localCredentials, release accounttermination.Release) {
	base, ok := s.beginApply()
	if !ok {
		s.failMigration(s.background(), m.AccountID, m.MigrationID, "The gateway is stopping. Retry the migration.")
		release()
		return
	}
	defer s.applies.Done()
	joined := true
	defer func() {
		if joined {
			release()
			return
		}
		slog.Error("migration apply left a process running; its admission stays held", "migrationId", m.MigrationID)
	}()
	tracked, untrack := s.track(base, m.AccountID)
	defer untrack()
	ctx, cancel := context.WithTimeout(tracked, 12*time.Hour)
	defer cancel()
	r := &applyRun{s: s, m: m.clone()}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if err := r.flush(ctx, nil); err != nil {
					slog.WarnContext(ctx, "store migration progress", "migrationId", m.MigrationID, "err", err)
				}
			}
		}
	}()
	err := s.apply(ctx, r, proj, results, lc, a.Map)
	close(stop)
	<-done
	now := s.now().UnixMilli()
	if err != nil {
		slog.WarnContext(ctx, "migration apply failed", "migrationId", m.MigrationID, "err", err)
	}
	werr := r.flush(context.WithoutCancel(ctx), func(cur *Migration) {
		cur.FinishedAt = now
		if err != nil {
			cur.Status, cur.StatusMessage = StatusFailed, stoppedMessage(ctx, err)
			return
		}
		cur.Status, cur.Phase, cur.Progress, cur.StatusMessage = StatusSucceeded, PhaseComplete, 100, "Migration complete"
	})
	if werr != nil {
		slog.ErrorContext(ctx, "store migration end", "migrationId", m.MigrationID, "err", werr)
	}
	joined = !errors.Is(err, ErrWorkersRemain) && !errors.Is(err, ErrRevokeFailed)
}

// failMigration ends a record in failed with a message.
func (s *Service) failMigration(ctx context.Context, accountID, id, msg string) {
	_, err := s.Store.UpdateMigration(ctx, accountID, id, func(cur *Migration) error {
		cur.Status, cur.StatusMessage, cur.FinishedAt = StatusFailed, msg, s.now().UnixMilli()
		return nil
	})
	if err != nil {
		slog.WarnContext(ctx, "store migration failure", "migrationId", id, "err", err)
	}
}

// RunApplyWatcher applies the project of each migration that this gateway
// records and whose copy is done. It also ends the applies that a restart lost.
func (s *Service) RunApplyWatcher(ctx context.Context) {
	w, err := s.Store.WatchMigrations(ctx)
	if err != nil {
		slog.WarnContext(ctx, "migration apply watcher unavailable", "err", err)
		return
	}
	defer func() { _ = w.Stop() }()
	s.mu.Lock()
	if s.results == nil {
		s.results = &resultsWriter{store: s.Store, admit: s.admit, now: s.now, interval: cmp.Or(s.resultsEvery, resultsEvery), ctx: ctx, jobs: map[string]*resultsJob{}}
	}
	s.mu.Unlock()
	s.scanApplies(ctx, true)
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-w.Updates():
			if !ok {
				return
			}
			if e == nil || e.Operation() != jetstream.KeyValuePut {
				continue
			}
			var m Migration
			if json.Unmarshal(e.Value(), &m) == nil {
				s.followRecord(ctx, &m, e.Revision())
				s.dispatchApply(ctx, m, false)
			}
		}
	}
}

func (s *Service) scanApplies(ctx context.Context, atStart bool) {
	all, err := s.Store.ListAllMigrationRevisions(ctx)
	if err != nil {
		slog.WarnContext(ctx, "list migrations for the apply watcher", "err", err)
		return
	}
	for _, m := range all {
		s.followRecord(ctx, &m.Migration, m.Revision)
		s.dispatchApply(ctx, m.Migration, atStart)
	}
}

// followRecord writes the status of a record revision when the stored status
// is older, and notes a results snapshot when this gateway applies the migration.
func (s *Service) followRecord(ctx context.Context, m *Migration, rev uint64) {
	release, err := s.admit(ctx, m.AccountID, "sync-status")
	if err != nil {
		slog.WarnContext(ctx, "migration status not synced: no admission", "migrationId", m.MigrationID, "err", err)
		return
	}
	st, err := s.Store.syncStatus(ctx, m, rev)
	release()
	if err != nil {
		slog.WarnContext(ctx, "store migration status", "migrationId", m.MigrationID, "err", err)
		return
	}
	if m.ApplyNode == s.NodeID && m.ApplyNode != ApplyNodeDaemon && st.ResultsRevision < rev && s.results != nil {
		s.results.note(m, rev)
	}
}

// dispatchApply acts on one record that names this gateway. atStart is true
// for the first scan, when no apply of this process can be running.
func (s *Service) dispatchApply(ctx context.Context, m Migration, atStart bool) {
	if m.ApplyNode != s.NodeID || m.ApplyNode == ApplyNodeDaemon || m.Status != StatusRunning {
		return
	}
	switch {
	case atStart && (m.Phase == PhasePlan || m.Phase == PhaseApply):
		release, err := s.admit(ctx, m.AccountID, "end-lost-apply")
		if err != nil {
			slog.WarnContext(ctx, "lost migration apply not ended: no admission", "migrationId", m.MigrationID, "err", err)
			return
		}
		defer release()
		s.failMigration(ctx, m.AccountID, m.MigrationID, "The gateway restarted during apply. Retry the migration.")
	case m.CopyState == CopyCopied && m.Phase == PhaseCopy:
		s.startApply(ctx, m)
	}
}

// startApply takes the copy to the apply once, with a compare-and-swap on the
// phase. Its admission covers the claim and the whole apply.
func (s *Service) startApply(ctx context.Context, m Migration) {
	release, err := s.admit(ctx, m.AccountID, "apply")
	if err != nil {
		slog.WarnContext(ctx, "migration apply not started: no admission", "migrationId", m.MigrationID, "err", err)
		return
	}
	running := false
	defer func() {
		if !running {
			release()
		}
	}()
	cur, err := s.Store.UpdateMigration(ctx, m.AccountID, m.MigrationID, func(cur *Migration) error {
		if cur.ApplyNode != s.NodeID || cur.ApplyNode == ApplyNodeDaemon || cur.Status != StatusRunning || cur.Phase != PhaseCopy || cur.CopyState != CopyCopied {
			return errNotClaimable
		}
		cur.Phase, cur.StatusMessage, cur.Progress = PhasePlan, "Planning the generated project", 60
		return nil
	})
	if err != nil {
		if !errors.Is(err, errNotClaimable) {
			slog.WarnContext(ctx, "start migration apply", "migrationId", m.MigrationID, "err", err)
		}
		return
	}
	lc, ok := s.take(cur.AccountID, cur.MigrationID, cur.ApplyToken)
	if !ok || cur.CopyResults == nil {
		s.failMigration(ctx, cur.AccountID, cur.MigrationID, "The copy is complete. Retry the migration to apply.")
		return
	}
	a, err := s.Store.GetAssessment(ctx, cur.AccountID, cur.AssessmentID)
	if err == nil && (a.Map == nil || a.Summary == nil) {
		err = fmt.Errorf("assessment %s is not complete", cur.AssessmentID)
	}
	var proj *generate.Project
	if err == nil {
		proj, err = s.generate(a, cur.AccountID, cur.MigrationID)
	}
	if err != nil {
		s.failMigration(ctx, cur.AccountID, cur.MigrationID, err.Error())
		return
	}
	running = true
	go s.runApply(cur, a, proj, *cur.CopyResults, lc, release)
}

// apply writes the project with the copy results and runs OpenTofu as the
// account that started the migration.
func (s *Service) apply(ctx context.Context, r *applyRun, proj *generate.Project, results generate.CopyResults, lc localCredentials, src *discover.Map) error {
	m := r.m
	r.update(func(m *Migration) {
		m.Phase, m.StatusMessage, m.Progress, m.ApplyStarted = PhasePlan, "Planning the generated project", 60, true
	})
	if err := r.flush(ctx, nil); err != nil {
		return fmt.Errorf("record the apply start: %w", err)
	}
	dir := filepath.Join(s.Config.WorkDir, m.AccountID, m.MigrationID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("project directory: %w", err)
	}
	if !s.enterDir(dir) {
		return errors.New("another run of this process uses the project directory; no resource is changed")
	}
	defer s.leaveDir(dir)
	if err := clearStaleLock(dir); err != nil {
		return err
	}
	prior := slices.Clone(m.Applied)
	priorStarted := slices.Clone(m.Started)
	proj.Files["copy-results.auto.tfvars.json"] = generate.CopyResultsFile(results)
	if err := writeProject(dir, proj.Files); err != nil {
		return err
	}
	if err := s.Store.PutProject(ctx, m.AccountID, m.MigrationID, proj.Files); err != nil {
		return err
	}
	plugins := filepath.Join(s.Config.WorkDir, pluginDir)
	if err := os.MkdirAll(plugins, 0o700); err != nil {
		return fmt.Errorf("plugin cache: %w", err)
	}
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + dir, "TF_IN_AUTOMATION=1", "TF_INPUT=0",
		"CHECKPOINT_DISABLE=1", "TF_PLUGIN_CACHE_DIR=" + plugins, "AWS_EC2_METADATA_DISABLED=true",
		"AWS_REGION=" + s.Config.Region, "AWS_ACCESS_KEY_ID=" + lc.cred.AccessKeyID,
		"AWS_SECRET_ACCESS_KEY=" + lc.cred.SecretAccessKey, "AWS_SESSION_TOKEN=" + lc.cred.SessionToken}
	if s.Config.CAPath != "" {
		env = append(env, "AWS_CA_BUNDLE="+s.Config.CAPath)
	}
	steps := tofuRun{r: r, tofu: s.Tofu, dir: dir, env: env, id: m.MigrationID, prior: prior, started: priorStarted}
	if err := steps.run(ctx, proj); err != nil {
		return err
	}
	if ep := s.endpoint(ctx, lc, src); ep != "" {
		r.update(func(m *Migration) { m.Endpoint = ep })
	}
	return nil
}

// applyRecorder is the local record of an apply and its write on demand.
type applyRecorder interface {
	update(fn func(*Migration))
	flushNow(ctx context.Context) error
}

func (r *applyRun) flushNow(ctx context.Context) error { return r.flush(ctx, nil) }

// tofuRun is the OpenTofu command sequence of one apply, with its guards.
// The gateway and the daemon run the same sequence.
type tofuRun struct {
	r       applyRecorder
	tofu    Runner
	dir     string
	env     []string
	id      string
	prior   []AppliedResource
	started []string
	// beforeApply runs after the plan guards and before the apply. Nil skips it.
	beforeApply func(ctx context.Context, actions map[string]string) error
	// onCreate gets each create address that reached apply_start. Nil skips it.
	onCreate func(addr string)
	// restored runs from the state that init installs. It writes no import
	// blocks and refuses a plan that creates an address in kept.
	restored bool
	kept     []string
	// afterInit runs after init and before the plan. Nil skips it.
	afterInit func(ctx context.Context) error
}

// run initialises the project, recovers the state, plans, refuses a plan
// that deletes or creates again, and applies.
func (t tofuRun) run(ctx context.Context, proj *generate.Project) error {
	kinds := map[string]generate.Planned{}
	for _, p := range proj.Resources {
		kinds[p.Address] = p
	}
	actions := map[string]string{}
	handle := func(line string) {
		e, ok := parseEvent(line)
		if !ok {
			return
		}
		t.r.update(func(m *Migration) { onEvent(m, e, kinds, actions) })
		if e.Type == "apply_start" && e.Hook != nil && actions[e.Hook.Resource.Addr] == "create" && t.onCreate != nil {
			t.onCreate(e.Hook.Resource.Addr)
		}
		if e.Type == "apply_start" && e.Hook != nil && actions[e.Hook.Resource.Addr] != "import" {
			// The create may finish before the next scheduled flush, so record the start now.
			if err := t.r.flushNow(context.WithoutCancel(ctx)); err != nil {
				slog.WarnContext(ctx, "store migration apply start", "migrationId", t.id, "err", err)
			}
		}
	}
	if err := t.tofu.Run(ctx, t.dir, t.env, handle, "init", "-input=false", "-no-color", "-json"); err != nil {
		return err
	}
	if t.afterInit != nil {
		if err := t.afterInit(ctx); err != nil {
			return err
		}
	}
	if !t.restored {
		if err := recoverState(ctx, t.tofu, t.dir, t.env, t.prior, t.started); err != nil {
			return err
		}
	}
	t.r.update(func(m *Migration) { m.Plan = nil })
	clear(actions)
	if err := t.tofu.Run(ctx, t.dir, t.env, handle, "plan", "-input=false", "-no-color", "-json", "-out=tfplan"); err != nil {
		return err
	}
	destroys, summarised := 0, false
	t.r.update(func(m *Migration) {
		if m.Plan != nil {
			destroys, summarised = m.Plan.Destroy, true
		}
	})
	if !summarised {
		return errors.New("the plan gave no summary, so it cannot be shown to keep every resource; no resource is changed")
	}
	if addrs := destructiveActions(actions); destroys > 0 || len(addrs) > 0 {
		return fmt.Errorf("the saved plan would delete or replace %d resource(s) %v; no resource is changed", max(destroys, len(addrs)), addrs)
	}
	if dups := duplicateCreates(actions, t.prior); len(dups) > 0 {
		return fmt.Errorf("the plan would create %v again, but the record lists them as applied; no resource is changed", dups)
	}
	if kept := keptCreates(actions, t.kept); len(kept) > 0 {
		return fmt.Errorf("the plan would create %v, but the restored state holds them; no resource is changed", kept)
	}
	if t.beforeApply != nil {
		if err := t.beforeApply(ctx, actions); err != nil {
			return err
		}
	}
	t.r.update(func(m *Migration) {
		m.Phase, m.StatusMessage, m.Progress = PhaseApply, "Creating resources on Spinifex", 65
	})
	if err := t.tofu.Run(ctx, t.dir, t.env, handle, "apply", "-input=false", "-no-color", "-json", "tfplan"); err != nil {
		return err
	}
	return nil
}

// writeProject writes the files under dir, with their subdirectories.
func writeProject(dir string, files map[string][]byte) error {
	for name, body := range files {
		if !filepath.IsLocal(name) {
			return fmt.Errorf("project file %q is outside the project", name)
		}
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

// destructiveActions lists the addresses whose planned action is not known to keep the resource.
func destructiveActions(actions map[string]string) []string {
	var out []string
	for addr, act := range actions {
		switch act {
		case "noop", "create", "read", "update", "import", "move":
		default:
			// An unknown action fails closed.
			out = append(out, addr)
		}
	}
	slices.Sort(out)
	return out
}

// importSafe is true for an action that keeps the resource it imports.
func importSafe(act string) bool {
	switch act {
	case "noop", "create", "read", "update", "move":
		return true
	}
	return false
}

func onEvent(m *Migration, e event, kinds map[string]generate.Planned, actions map[string]string) {
	if e.Diagnostic != nil && e.Diagnostic.Severity == "error" {
		m.logLine("error: " + e.Diagnostic.Summary + ": " + e.Diagnostic.Detail)
		return
	}
	switch e.Type {
	case "planned_change":
		if e.Change == nil {
			return
		}
		act := e.Change.Action
		if act == "import" || (e.Change.Importing != nil && importSafe(act)) {
			act = "import"
		}
		actions[e.Change.Resource.Addr] = act
	case "change_summary":
		if e.Changes != nil && e.Changes.Operation == "plan" {
			if e.Changes.Remove == nil {
				// A summary without a removal count proves nothing, so the apply guard sees no plan.
				return
			}
			m.Plan = &PlanCounts{Add: e.Changes.Add, Import: e.Changes.Import, Change: e.Changes.Change, Destroy: *e.Changes.Remove}
			m.Planned = e.Changes.Add + e.Changes.Import
		}
	case "apply_start":
		if e.Hook != nil && !slices.Contains(m.Started, e.Hook.Resource.Addr) {
			m.Started = append(m.Started, e.Hook.Resource.Addr)
		}
	case "apply_errored":
		if e.Hook != nil {
			m.Started = slices.DeleteFunc(m.Started, func(a string) bool { return a == e.Hook.Resource.Addr })
		}
	case "apply_complete":
		if e.Hook == nil {
			return
		}
		addr := e.Hook.Resource.Addr
		m.Started = slices.DeleteFunc(m.Started, func(a string) bool { return a == addr })
		p := kinds[addr]
		act := actions[addr]
		if act != "import" {
			act = "create"
		}
		name := p.Name
		if name == "" {
			name = e.Hook.Resource.ResourceName
		}
		kind := p.Kind
		if kind == "" {
			kind = e.Hook.Resource.ResourceType
		}
		state := stateOf(e.Hook.Resource.ResourceType)
		if act == "import" {
			state = "adopted"
		}
		m.Applied = append(m.Applied, AppliedResource{Address: addr, Kind: kind, Name: name, Action: act, State: state, ID: e.Hook.IDValue})
		if m.Planned > 0 {
			m.Progress = 65 + 35*min(len(m.Applied), m.Planned)/m.Planned
		}
	}
	if e.Message != "" && (e.Level == "error" || e.Type == "apply_complete" || e.Type == "apply_errored" || e.Type == "change_summary") {
		m.logLine(e.Message)
	}
}

// endpoint is the DNS name of the first migrated load balancer.
func (s *Service) endpoint(ctx context.Context, lc localCredentials, src *discover.Map) string {
	var names []string
	for _, r := range src.OfKind(discover.KindLoadBalancer) {
		names = append(names, r.LoadBalancer.LBName)
	}
	if len(names) == 0 {
		return ""
	}
	out, err := s.localELB(lc).DescribeLoadBalancers(ctx, &elbv2.DescribeLoadBalancersInput{Names: names})
	if err != nil || len(out.LoadBalancers) == 0 {
		return ""
	}
	return aws.ToString(out.LoadBalancers[0].DNSName)
}
