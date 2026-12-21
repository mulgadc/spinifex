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
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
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

// ErrRoleRequired refuses a start with no role.
var ErrRoleRequired = fmt.Errorf("%w: ServiceRoleArn is required", ErrRefused)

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

func heldKey(accountID, id, token string) string { return accountID + "/" + id + "/" + token }

// ErrRoleReplaced means the role of a job was deleted and made again under
// the same ARN, so the job cannot act as the role that it started with.
var ErrRoleReplaced = fmt.Errorf("%w: the role of the migration was replaced", ErrRefused)

// ErrRetryNeedsRole refuses the retry of a job that was started without a role.
var ErrRetryNeedsRole = fmt.Errorf("%w: the migration has no ServiceRoleArn", ErrRefused)

// RetryMigration requests the next apply generation of a failed migration
// through its retry permit; the daemon applies it. A job with no permit
// cannot be retried, and the request writes nothing.
func (s *Service) RetryMigration(ctx context.Context, p Principal, migrationID string, delegate RoleDelegate) error {
	release, err := s.admit(ctx, p.AccountID, "retry-migration")
	if err != nil {
		return err
	}
	defer release()
	if len(migrationID) <= maxJobIDBytes && validJobID("mig", migrationID) {
		if handled, err := s.retryByPermit(ctx, p.AccountID, migrationID, delegate); handled {
			return err
		}
	}
	m, err := s.Store.GetMigration(ctx, p.AccountID, migrationID)
	if err != nil {
		return err
	}
	if m.Role == nil {
		return fmt.Errorf("%w: migration %s", ErrRetryNeedsRole, migrationID)
	}
	return refused("migration %s is not ready to retry", migrationID)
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

// RunStatusFollower writes the status record of each migration revision
// whose stored status is older, until ctx ends.
func (s *Service) RunStatusFollower(ctx context.Context) {
	w, err := s.Store.WatchMigrations(ctx)
	if err != nil {
		slog.WarnContext(ctx, "migration status follower unavailable", "err", err)
		return
	}
	defer func() { _ = w.Stop() }()
	s.scanStatus(ctx)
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
			}
		}
	}
}

func (s *Service) scanStatus(ctx context.Context) {
	all, err := s.Store.ListAllMigrationRevisions(ctx)
	if err != nil {
		slog.WarnContext(ctx, "list migrations for the status follower", "err", err)
		return
	}
	for _, m := range all {
		s.followRecord(ctx, &m.Migration, m.Revision)
	}
}

// followRecord writes the status of a record revision when the stored status is older.
func (s *Service) followRecord(ctx context.Context, m *Migration, rev uint64) {
	release, err := s.admit(ctx, m.AccountID, "sync-status")
	if err != nil {
		slog.WarnContext(ctx, "migration status not synced: no admission", "migrationId", m.MigrationID, "err", err)
		return
	}
	_, err = s.Store.syncStatus(ctx, m, rev)
	release()
	if err != nil {
		slog.WarnContext(ctx, "store migration status", "migrationId", m.MigrationID, "err", err)
	}
}

// applyRecorder is the local record of an apply and its write on demand.
type applyRecorder interface {
	update(fn func(*Migration))
	flushNow(ctx context.Context) error
}

// tofuRun is the OpenTofu command sequence of one apply, with its guards.
type tofuRun struct {
	r       applyRecorder
	tofu    Runner
	dir     string
	env     []string
	id      string
	prior   []AppliedResource
	// beforeApply runs after the plan guards and before the apply. Nil skips it.
	beforeApply func(ctx context.Context, actions map[string]string) error
	// onCreate gets each create address that reached apply_start. Nil skips it.
	onCreate func(addr string)
	// kept are the addresses of the state that init installs. A plan that
	// creates one of them is refused.
	kept []string
	// afterInit runs after init and before the plan. Nil skips it.
	afterInit func(ctx context.Context) error
}

// run initialises the project, plans, refuses a plan that deletes or
// creates again, and applies.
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
