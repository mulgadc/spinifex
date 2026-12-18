package run

import (
	"cmp"
	"context"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	ec2v1 "github.com/aws/aws-sdk-go/service/ec2"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/datacopy"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
	"github.com/nats-io/nats.go/jetstream"
)

// VolumeService makes and releases the Spinifex target volumes. A volume made
// by CreateVolumeForPreparation stays "creating", which no public caller can
// attach, delete, modify or snapshot, until CompleteVolumePreparation.
type VolumeService interface {
	CreateVolumeForPreparation(ctx context.Context, input *ec2v1.CreateVolumeInput, accountID string) (*ec2v1.Volume, error)
	CompleteVolumePreparation(ctx context.Context, accountID, volumeID string) error
	DescribeVolumes(ctx context.Context, input *ec2v1.DescribeVolumesInput, accountID string) (*ec2v1.DescribeVolumesOutput, error)
}

// Exports publishes a Spinifex volume for the copy to write.
type Exports interface {
	// Publish exports the volume on this node and returns its NBD URI. An
	// error wraps ErrPublishUnusable only when the node published an export
	// that the copy cannot use; any other error leaves the export unknown.
	Publish(ctx context.Context, accountID, volumeID string) (nbdURI string, err error)
	// Unpublish closes the export on nodeID and returns nil only when that
	// node says that it closed an export of the volume.
	Unpublish(ctx context.Context, accountID, volumeID, nodeID string) error
}

// ErrPublishUnusable marks a publish that the node completed with an export
// that the copy cannot use, so the export is open and can be closed.
var ErrPublishUnusable = errors.New("the node published an export that cannot be used")

// VolumeQuota is the volume quota check of the EC2 CreateVolume action.
type VolumeQuota interface {
	EnforceVolumeCreate(ctx context.Context, accountID string, requestedGiB int) error
}

// BlockConn is an open export of a volume.
type BlockConn interface {
	datacopy.BlockTarget
	Close() error
}

// BlockDialer opens an export from its URI.
type BlockDialer func(ctx context.Context, uri string) (BlockConn, error)

// DialNBD opens an NBD export.
func DialNBD(ctx context.Context, uri string) (BlockConn, error) {
	return datacopy.DialNBD(ctx, uri)
}

// SourceEC2 is the part of the AWS EC2 client the copy uses.
type SourceEC2 interface {
	CreateSnapshot(ctx context.Context, in *ec2.CreateSnapshotInput, optFns ...func(*ec2.Options)) (*ec2.CreateSnapshotOutput, error)
	DescribeSnapshots(ctx context.Context, in *ec2.DescribeSnapshotsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSnapshotsOutput, error)
}

// LocalEC2 is the part of the Spinifex EC2 client the copy uses.
type LocalEC2 interface {
	SourceEC2
	CreateVolume(ctx context.Context, in *ec2.CreateVolumeInput, optFns ...func(*ec2.Options)) (*ec2.CreateVolumeOutput, error)
	RegisterImage(ctx context.Context, in *ec2.RegisterImageInput, optFns ...func(*ec2.Options)) (*ec2.RegisterImageOutput, error)
	DescribeImages(ctx context.Context, in *ec2.DescribeImagesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeImagesOutput, error)
}

// LocalS3 is the part of the Spinifex S3 client the copy uses.
type LocalS3 interface {
	datacopy.ObjectTarget
	CreateBucket(ctx context.Context, in *s3.CreateBucketInput, optFns ...func(*s3.Options)) (*s3.CreateBucketOutput, error)
}

var (
	_ SourceEC2 = (*ec2.Client)(nil)
	_ LocalEC2  = (*ec2.Client)(nil)
	_ LocalS3   = (*s3.Client)(nil)
)

// AWSClients reads the customer's AWS account with the data role.
type AWSClients struct {
	EC2 SourceEC2
	EBS datacopy.SnapshotReader
	// S3 returns a reader for the bucket location.
	S3 func(location string) datacopy.ObjectSource
}

// LocalClients calls the Spinifex endpoints as the caller of the migration.
type LocalClients struct {
	EC2 LocalEC2
	S3  LocalS3
}

// ClientFactory opens the AWS and Spinifex clients of one migration.
type ClientFactory interface {
	AWS(rec connect.Record) AWSClients
	Local(lc localCredentials) LocalClients
}

// Executor runs the data copy of the migrations that other processes record.
// One claim holds a whole migration. Many executors can run: the claim, by a
// compare-and-swap on the record, decides which one copies.
type Executor struct {
	Store       *Store
	Connections Connections
	Local       LocalSessions
	Clients     ClientFactory
	Volumes     VolumeService
	Exports     Exports
	Quota       VolumeQuota
	Dial        BlockDialer
	// Generate makes the project of an assessment. It is the same generation
	// that the apply uses.
	Generate func(a *Assessment, accountID, migrationID string) (*generate.Project, error)
	NodeID   string
	Region   string
	// Zone is the availability zone of this node. The executor copies only
	// migrations whose volumes are all in it.
	Zone string
	// Placement lists the zones of the volumes of an assessment. It is
	// generate.CopyZones when nil.
	Placement func(a *Assessment) []string
	Now       func() time.Time
	// FlushEvery is how often progress and the lease are written.
	FlushEvery time.Duration
	// ScanEvery is how often the executor looks for work that a watch missed.
	ScanEvery time.Duration

	// Admissions admits each claim for an account that is not sealed. Nil
	// admits nothing, so nothing is claimed.
	Admissions accounttermination.Admitter
	// Roles issues the passed-role sessions of jobs with a role binding. A
	// node without it copies no bound job.
	Roles RoleSessions
	// CleanupOnly runs only the stop close of delete-requested copies. The
	// executor claims nothing, so it needs no admission, session or client.
	CleanupOnly bool
	// Workers runs the apply of jobs with a role in isolated workers. Nil
	// claims no apply.
	Workers ApplyWorkers
	// WorkDirs hold the project and the run markers of each apply.
	WorkDirs *DaemonWorkDirs
	// Seal encrypts the apply intents and state checkpoints. Nil runs no apply.
	Seal cipher.AEAD
	// Identities reads the immutable IDs of migrated objects whose provider
	// ID is a reusable name. Nil holds each restore of such an object.
	Identities IdentityProbe

	slotsOnce  sync.Once
	slots      chan struct{}
	applySlots chan struct{}
	applies    sync.WaitGroup
	// results writes the results snapshots of the applies of this daemon.
	resultsOnce  sync.Once
	results      *resultsWriter
	resultsEvery time.Duration
	// elsewhere remembers requests whose volumes are in another zone, so a scan does not make their plan again.
	elsewhere sync.Map
}

func (e *Executor) region() string { return e.Region }

func (e *Executor) now() time.Time {
	if e.Now == nil {
		return time.Now()
	}
	return e.Now()
}

// resultsFor returns the one results writer of this executor. Its writes
// stop with the ctx of the first apply.
func (e *Executor) resultsFor(ctx context.Context) *resultsWriter {
	e.resultsOnce.Do(func() {
		admit := func(ctx context.Context, accountID, action string) (accounttermination.Release, error) {
			if e.Admissions == nil {
				return nil, fmt.Errorf("%w: no admission gate", accounttermination.ErrUnknown)
			}
			return e.Admissions.Admit(ctx, accountID, action)
		}
		e.results = &resultsWriter{store: e.Store, admit: admit, now: e.now,
			interval: cmp.Or(e.resultsEvery, resultsEvery), ctx: ctx, jobs: map[string]*resultsJob{}}
	})
	return e.results
}

func (e *Executor) init() {
	e.slotsOnce.Do(func() {
		e.slots = make(chan struct{}, writeSlots)
		e.applySlots = make(chan struct{}, applySlots)
	})
}

// Run copies migrations until ctx ends. A watch of the migration records
// wakes it, and a scan every ScanEvery finds what the watch missed and the
// claims whose lease ended. It returns after every apply that it started ends.
func (e *Executor) Run(ctx context.Context) {
	e.init()
	defer e.applies.Wait()
	poke := make(chan struct{}, 1)
	pokeOn := func(w jetstream.KeyWatcher) {
		go func() {
			for range w.Updates() {
				select {
				case poke <- struct{}{}:
				default:
				}
			}
		}()
	}
	if w, err := e.Store.WatchMigrations(ctx); err != nil {
		slog.WarnContext(ctx, "migration copy: watch failed; scanning only", "err", err)
	} else {
		defer func() { _ = w.Stop() }()
		pokeOn(w)
	}
	if e.Workers != nil && !e.CleanupOnly {
		if w, err := e.Store.WatchRetryPermits(ctx); err != nil {
			slog.WarnContext(ctx, "migration apply: permit watch failed; scanning only", "err", err)
		} else {
			defer func() { _ = w.Stop() }()
			pokeOn(w)
		}
	}
	every := e.ScanEvery
	if every <= 0 {
		every = 30 * time.Second
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		e.Scan(ctx)
		select {
		case <-ctx.Done():
			return
		case <-poke:
		case <-tick.C:
		}
	}
}

// Scan copies each migration that this executor can claim, one at a time,
// ends each delete-requested copy whose holder is gone, and starts the apply
// of each copied job with a role when it has workers.
func (e *Executor) Scan(ctx context.Context) {
	e.init()
	all, err := e.Store.ListAllMigrations(ctx)
	if err != nil {
		slog.WarnContext(ctx, "migration copy: list records", "err", err)
		return
	}
	for i := range all {
		if ctx.Err() != nil {
			return
		}
		if !e.CleanupOnly && e.Workers != nil && all[i].Role != nil &&
			(all[i].ApplyState == ApplyFailed || all[i].ApplyState == ApplyQueued) {
			e.reconcilePermit(ctx, &all[i])
		}
		if !e.CleanupOnly && all[i].Checkpoint != nil {
			e.cleanCovered(ctx, &all[i])
		}
		switch {
		case all[i].stopCloseDue(e.now()):
			e.stopClose(ctx, all[i].AccountID, all[i].MigrationID)
		case !e.CleanupOnly && all[i].canClaim(e.now(), e.Zone) == nil:
			e.process(ctx, all[i].AccountID, all[i].MigrationID)
		case e.CleanupOnly || e.Workers == nil:
		case all[i].canClaimApply() == nil:
			e.startApply(ctx, all[i].AccountID, all[i].MigrationID, 0)
		case all[i].takeoverReady(e.now()):
			e.startApply(ctx, all[i].AccountID, all[i].MigrationID, all[i].ClaimEpoch)
		case all[i].applyLeaseEnded(e.now()):
			e.fenceApply(ctx, &all[i])
		case all[i].releasable():
			e.releaseHeld(ctx, &all[i])
		}
	}
}

// process claims one migration and copies it.
func (e *Executor) process(ctx context.Context, accountID, id string) {
	start := e.now()
	if e.Zone != "" {
		// A node that does not serve the volume zone leaves the first claim to one that does.
		if _, skip := e.elsewhere.Load(heldKey(accountID, id, "")); skip {
			return
		}
		if cur, err := e.Store.GetMigration(ctx, accountID, id); err == nil && !cur.PlanStored && cur.canClaim(start, e.Zone) == nil {
			zones, ok := e.placement(ctx, accountID, cur.AssessmentID)
			if !ok {
				// The placement is unknown. Leave the claim to the next scan.
				return
			}
			if len(zones) == 1 && zones[0] != e.Zone {
				e.elsewhere.Store(heldKey(accountID, id, ""), struct{}{})
				return
			}
		}
	}
	if e.Admissions == nil {
		slog.WarnContext(ctx, "migration copy: no admission gate, nothing claimed", "migrationId", id)
		return
	}
	// The admission covers the claim and the whole copy.
	release, err := e.Admissions.Admit(ctx, accountID, "copy")
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "migration copy: not claimed, no admission", "migrationId", id, "err", err)
		}
		return
	}
	defer release()
	claimed, err := e.Store.UpdateMigration(ctx, accountID, id, func(m *Migration) error {
		if err := m.canClaim(start, e.Zone); err != nil {
			return err
		}
		m.claim(e.NodeID, start)
		return nil
	})
	if err != nil {
		if !errors.Is(err, errNotClaimable) && !errors.Is(err, ErrNotFound) && ctx.Err() == nil {
			slog.WarnContext(ctx, "migration copy: claim failed", "migrationId", id, "err", err)
		}
		return
	}
	slog.InfoContext(ctx, "migration copy: claimed", "migrationId", id, "node", e.NodeID, "epoch", claimed.ClaimEpoch)
	t := &task{e: e, base: ctx, accountID: accountID, id: id, node: e.NodeID, epoch: claimed.ClaimEpoch, m: claimed.clone()}
	t.lastOK.Store(ms(start))
	t.ctx, t.cancel = context.WithCancelCause(ctx)
	defer t.cancel(nil)

	var wg sync.WaitGroup
	stopBg := make(chan struct{})
	wg.Go(func() { t.watch(stopBg) })
	wg.Go(func() { t.flushLoop(stopBg) })

	err = t.run()
	close(stopBg)
	wg.Wait()
	cause := context.Cause(t.ctx)
	switch {
	case ctx.Err() != nil:
		// The daemon is stopping. The lease ends and another claim resumes.
	case errors.Is(cause, errLostClaim), errors.Is(cause, errFenced):
		slog.WarnContext(ctx, "migration copy: stopped", "migrationId", id, "reason", cause.Error())
	case errors.Is(cause, errDeleteStop):
		t.finishStopped()
	case errors.Is(cause, errRoleUnavailable), errors.Is(cause, errSealedAccount):
		t.awaitRetry(cause)
	case errors.Is(cause, ErrRoleRefused):
		t.finishFailed(cause)
	case errors.Is(err, errRoleUnavailable):
		t.awaitRetry(err)
	case errors.Is(err, errWrongZone):
		t.releaseClaim()
		e.elsewhere.Store(heldKey(accountID, id, ""), struct{}{})
	case err != nil:
		t.finishFailed(err)
	default:
		t.finishCopied()
	}
	if claimed.Role != nil {
		t.revokeRoles()
	}
}

// releaseClaim gives the claim back before any work started, so a node of the right zone can take it.
func (t *task) releaseClaim() {
	_, err := t.write(true, false, func(cur, _ *Migration) error {
		cur.CopyState, cur.ClaimNode = CopyRequested, ""
		return nil
	})
	if err != nil && !errors.Is(err, errLostClaim) {
		slog.WarnContext(t.base, "migration copy: release claim", "migrationId", t.id, "err", err)
	}
}

// task is the copy of one claimed migration.
type task struct {
	e         *Executor
	base      context.Context
	ctx       context.Context
	cancel    context.CancelCauseFunc
	accountID string
	id        string
	node      string
	epoch     int64

	mu sync.Mutex
	m  *Migration
	// wmu allows one record write at a time, so an older snapshot never lands after a newer one.
	wmu sync.Mutex

	// lastOK is the start time of the newest record write that held the claim.
	lastOK atomic.Int64
	// latest is the newest record that the watch saw.
	latest atomic.Pointer[Migration]

	lc  localCredentials
	rec connect.Record
	src AWSClients
	dst LocalClients
	// role is the passed-role session of a bound job, nil for any other.
	role *roleSession
}

// snapshot returns a copy of the local record.
func (t *task) snapshot() *Migration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m.clone()
}

// check is the guard that runs before each write to Spinifex or the record
// of an object or block. It fails after a delete request, a changed claim,
// or a lease that is too old to write under.
func (t *task) check() error {
	if err := t.ctx.Err(); err != nil {
		return context.Cause(t.ctx)
	}
	if cur := t.latest.Load(); cur != nil {
		if cur.DeleteRequested {
			t.cancel(errDeleteStop)
			return errDeleteStop
		}
		if !cur.holds(t.node, t.epoch) {
			t.cancel(errLostClaim)
			return errLostClaim
		}
	}
	if t.e.now().UnixMilli() > t.lastOK.Load()+(leaseDuration-fenceMargin).Milliseconds() {
		return errFenced
	}
	return nil
}

// guard is check that waits out a lease that is too old to write under. The
// flush loop renews it, or the claim moves and the wait ends.
func (t *task) guard() error {
	for {
		err := t.check()
		if err == nil {
			return t.roleFresh()
		}
		if !errors.Is(err, errFenced) {
			return err
		}
		select {
		case <-t.ctx.Done():
			return context.Cause(t.ctx)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// watch follows the record, so a delete request or a new holder stops the
// copy at once.
func (t *task) watch(stop <-chan struct{}) {
	w, err := t.e.Store.WatchMigration(t.base, t.accountID, t.id)
	if err != nil {
		slog.WarnContext(t.base, "migration copy: watch record", "migrationId", t.id, "err", err)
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
			t.latest.Store(&cur)
			_ = t.check()
		}
	}
}

// flushLoop writes progress and renews the lease.
func (t *task) flushLoop(stop <-chan struct{}) {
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
			if err := t.flush(); err != nil && t.ctx.Err() == nil {
				slog.WarnContext(t.base, "migration copy: store progress", "migrationId", t.id, "err", err)
			}
		}
	}
}

// ownedFields copies the fields that only the holder writes.
func ownedFields(cur, snap *Migration) {
	cur.Volumes, cur.Buckets = snap.Volumes, snap.Buckets
	cur.Progress, cur.StatusMessage, cur.Differences = snap.Progress, snap.StatusMessage, snap.Differences
}

// write changes the record under the claim. fn runs on the newest record, after
// the holder fields are applied. A lost claim or a delete request stops the
// write and the task. stopping lets the final write of a delete stop go on.
func (t *task) write(stopping, adopt bool, fn func(cur, snap *Migration) error) (*Migration, error) {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	started := t.e.now()
	snap := t.snapshot()
	got, err := t.e.Store.UpdateMigration(t.base, t.accountID, t.id, func(cur *Migration) error {
		if !cur.holds(t.node, t.epoch) {
			return errLostClaim
		}
		if cur.DeleteRequested && !stopping {
			return errDeleteStop
		}
		ownedFields(cur, snap)
		if fn != nil {
			if err := fn(cur, snap); err != nil {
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
	t.lastOK.Store(ms(started))
	if adopt {
		t.mu.Lock()
		t.m = got.clone()
		t.mu.Unlock()
	}
	return got, nil
}

// flush writes the local progress and renews the lease.
func (t *task) flush() error {
	_, err := t.write(false, false, nil)
	return err
}

// transition writes a state change and takes the result as the local record.
// Nothing else changes the local record while it runs.
func (t *task) transition(fn func(cur *Migration) error) error {
	_, err := t.write(false, true, func(cur, _ *Migration) error { return fn(cur) })
	return err
}

func (e *Executor) generateProject(a *Assessment, accountID, id string) (*generate.Project, error) {
	if e.Generate == nil {
		return nil, errors.New("project generation is not configured")
	}
	return e.Generate(a, accountID, id)
}

// run connects the clients, stores the copy plan and copies.
func (t *task) run() error {
	m := t.snapshot()
	var lc localCredentials
	var err error
	if m.Role != nil {
		if lc, err = t.openRole(*m.Role); err != nil {
			return err
		}
	} else {
		if m.Principal == nil {
			return errors.New("the record names no caller")
		}
		lc, err = mintLocal(t.e.Local, *m.Principal)
		if err != nil {
			return fmt.Errorf("open the caller session: %w", err)
		}
	}
	rec, err := t.e.Connections.Get(t.ctx, t.accountID, m.ConnectionID)
	if err != nil {
		return fmt.Errorf("read the connection: %w", err)
	}
	if rec.DataRoleARN == "" {
		return errors.New("the connection has no data-copy role")
	}
	t.lc, t.rec = lc, rec
	t.src, t.dst = t.e.Clients.AWS(rec), t.e.Clients.Local(lc)

	var plan *copyPlan
	if !m.PlanStored {
		if plan, err = t.buildPlan(m); err != nil {
			return err
		}
	}
	if err := t.transition(func(cur *Migration) error {
		cur.Status, cur.Phase, cur.StatusMessage = StatusRunning, PhaseCopy, "Copying data from AWS"
		return cur.startCopying(plan)
	}); err != nil {
		return err
	}
	return t.copyAll()
}

// placement lists the zones of the volumes of an assessment. ok is false when they cannot be read.
// An assessment with no volume has no zone and is ok.
func (e *Executor) placement(ctx context.Context, accountID, assessmentID string) (zones []string, ok bool) {
	a, err := e.Store.GetAssessment(ctx, accountID, assessmentID)
	if err != nil || a.Map == nil || a.Summary == nil {
		return nil, false
	}
	if e.Placement != nil {
		return e.Placement(a), true
	}
	return generate.CopyZones(a.Map, a.Summary.AZMap), true
}

var (
	// errWrongZone says that this node does not serve the zone of a volume.
	errWrongZone = errors.New("the node does not serve the zone of a volume")
	// errMultiZone says that the volumes are in more than one zone. One executor copies a whole migration.
	errMultiZone = errors.New("the volumes are in more than one availability zone")
)

// buildPlan generates the project and the copy plan of an assessment and
// stores the project.
func (t *task) buildPlan(m *Migration) (*copyPlan, error) {
	proj, plan, err := t.e.generatePlan(t.ctx, t.accountID, t.id, m.AssessmentID)
	if err != nil {
		return nil, err
	}
	if err := t.e.Store.PutProject(t.ctx, t.accountID, t.id, proj.Files); err != nil {
		return nil, err
	}
	return plan, nil
}

// generatePlan makes the project and the copy plan of a migration. It writes nothing.
func (e *Executor) generatePlan(ctx context.Context, accountID, id, assessmentID string) (*generate.Project, *copyPlan, error) {
	a, err := e.Store.GetAssessment(ctx, accountID, assessmentID)
	if err != nil {
		return nil, nil, fmt.Errorf("read the assessment: %w", err)
	}
	if a.Map == nil || a.Summary == nil {
		return nil, nil, fmt.Errorf("assessment %s is not complete", assessmentID)
	}
	proj, err := e.generateProject(a, accountID, id)
	if err != nil {
		return nil, nil, fmt.Errorf("generate the project: %w", err)
	}
	plan := &copyPlan{Planned: len(proj.Resources), Differences: proj.Differences}
	plan.Volumes, plan.Buckets = copyEntries(proj, a.Map)
	zones := map[string]struct{}{}
	for _, v := range plan.Volumes {
		zones[v.AZ] = struct{}{}
	}
	if len(zones) > 1 {
		return nil, nil, fmt.Errorf("%w; one executor copies a whole migration, so migrate the workload of each zone on its own", errMultiZone)
	}
	for _, v := range plan.Volumes {
		if e.Zone != "" && v.AZ != e.Zone {
			return nil, nil, fmt.Errorf("%w: volume %s is in zone %q, and this node serves zone %q", errWrongZone, v.SourceVolumeID, v.AZ, e.Zone)
		}
	}
	return proj, plan, nil
}

// finishCopied writes copied with the results.
func (t *task) finishCopied() {
	if err := t.transition(func(cur *Migration) error { return cur.finishCopied() }); err != nil {
		if errors.Is(err, errDeleteStop) {
			t.finishStopped()
			return
		}
		slog.WarnContext(t.base, "migration copy: write copied", "migrationId", t.id, "err", err)
		return
	}
	slog.InfoContext(t.base, "migration copy: copied", "migrationId", t.id)
}

// finishFailed writes failed with the error. Every volume and object stays.
func (t *task) finishFailed(cause error) {
	slog.WarnContext(t.base, "migration copy: failed", "migrationId", t.id, "err", cause)
	err := t.transition(func(cur *Migration) error { return cur.finishFailed(cause.Error(), t.e.now()) })
	if errors.Is(err, errDeleteStop) {
		t.finishStopped()
		return
	}
	if err != nil && !errors.Is(err, errLostClaim) {
		slog.WarnContext(t.base, "migration copy: write failed", "migrationId", t.id, "err", err)
	}
}

// finishStopped writes failed after a delete request. It deletes nothing: a
// target volume stays creating and a target bucket keeps its objects.
func (t *task) finishStopped() {
	_, err := t.write(true, false, func(cur, _ *Migration) error {
		msg := msgDeleteStopped
		for _, v := range cur.Volumes {
			if v.ExportOpen {
				// A closed export is the proof of a drained stop. Until a node confirms it, the record stays
				// claimed and not terminal.
				cur.StatusMessage = msg + "; the export of volume " + v.SourceVolumeID + " is not confirmed closed"
				return nil
			}
		}
		if err := cur.finishFailed(msg, t.e.now()); err != nil {
			return err
		}
		cur.ClaimNode = ""
		return nil
	})
	if err != nil && !errors.Is(err, errLostClaim) {
		slog.WarnContext(t.base, "migration copy: write stopped", "migrationId", t.id, "err", err)
	}
}

// mintLocal opens a Spinifex session that continues the caller's identity.
func mintLocal(sessions LocalSessions, p Principal) (localCredentials, error) {
	c, err := sessions.ContinueSession(p.AccountID, p.PrincipalType, p.UserName, p.RoleARN)
	if err != nil {
		return localCredentials{}, err
	}
	return localCredentials{cred: aws.Credentials{
		AccessKeyID: aws.ToString(c.AccessKeyId), SecretAccessKey: aws.ToString(c.SecretAccessKey),
		SessionToken: aws.ToString(c.SessionToken), CanExpire: true, Expires: aws.ToTime(c.Expiration), Source: "spinifex-migration",
	}}, nil
}
