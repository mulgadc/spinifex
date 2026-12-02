package instance

import (
	"context"
	"errors"
	"fmt"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/mulgadc/spinifex/spinifex/domains/ec2/systeminstance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
)

var errFinalSnapshotInProgress = errors.New("rds: final DB snapshot creation is still in progress")

// errFinalSnapshotFailed holds a deletion in deleting with its data volume kept:
// the final snapshot's EC2 snapshot ended in error, so the volume is the only copy.
var errFinalSnapshotFailed = errors.New("rds: the final DB snapshot failed")

// errModifyInProgress defers a teardown until a modify that already holds the
// lease, and may be growing the data volume, has let go of it.
var errModifyInProgress = errors.New("rds: a modification of the DB instance is still in progress")

type finalSnapshotReservation struct {
	creator  bool
	revision uint64
}

// DeleteDBInstance tears the DB instance down. AWS requires the caller to choose explicitly between a
// final snapshot and none, so neither an accidental data loss nor an accidental retained volume can
// happen by omission.
//
// The record is moved to deleting first and every step below tolerates a
// missing resource, so a retried call or a reconciler-resumed teardown
// converges on the same end state rather than failing on what it already did.
func (s *Service) DeleteDBInstance(ctx context.Context, input *rds.DeleteDBInstanceInput, accountID string) (*rds.DeleteDBInstanceOutput, error) {
	finalSnapshot, err := validateDeleteRequest(input)
	if err != nil {
		return nil, err
	}
	id := aws.StringValue(input.DBInstanceIdentifier)

	kv, err := s.bucket(ctx, accountID)
	if err != nil {
		return nil, err
	}
	rec, rev, err := s.getDBInstance(ctx, kv, id)
	if err != nil {
		return nil, err
	}
	if rec.DeletionProtection {
		return nil, awserrors.Errorf(awserrors.ErrorInvalidParameterCombination,
			"Cannot delete protected DB Instance, please disable deletion protection and try again.")
	}
	if err := s.checkFinalSnapshotAvailable(ctx, kv, rec, finalSnapshot); err != nil {
		return nil, err
	}

	// A retry of a delete already under way has to repeat its snapshot choice.
	// Keeping the first one silently would answer a caller who asked for a final
	// snapshot with no snapshot, or snapshot for one who asked to skip.
	if rec.Status == StatusDeleting && finalSnapshot != rec.FinalSnapshotIdentifier {
		return nil, awserrors.Errorf(awserrors.ErrorDBInstanceInvalidState,
			"DB instance %s is already being deleted with %s; a retry must repeat that choice", id, snapshotChoice(rec.FinalSnapshotIdentifier))
	}

	// The handler that accepted the delete tears it down, and the reconciler
	// resumes one whose handler is gone, so a repeat only reports the state.
	if rec.Status == StatusDeleting {
		return &rds.DeleteDBInstanceOutput{DBInstance: s.projectDBInstance(rec)}, nil
	}

	// Reserve the final snapshot before the instance enters deleting. A collision
	// therefore fails while the VM and data volume are still intact, and a crash
	// afterwards leaves a creating record the reconciler can resolve.
	reservation, err := s.reserveFinalSnapshot(ctx, kv, accountID, rec, finalSnapshot)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	rec.Status = StatusDeleting
	rec.FailureReason = ""
	rec.FinalSnapshotIdentifier = finalSnapshot
	rec.TeardownHandedOff = false
	rec.TransitionStartedAt = &now
	rec.UpdatedAt = now
	if err := updateJSON(ctx, kv, DBInstanceKey(id), rev, rec); err != nil {
		if reservation.creator {
			s.rollbackFinalSnapshotReservation(ctx, kv, finalSnapshot, reservation.revision)
		}
		if errors.Is(err, kvstore.ErrConflict) {
			return nil, awserrors.Errorf(awserrors.ErrorDBInstanceInvalidState,
				"DB instance %s changed state concurrently; retry the delete", id)
		}
		return nil, err
	}
	s.RecordEvent(ctx, accountID, EventSourceTypeDBInstance, id, "DB instance deleted.", EventCategoryDeletion)

	// Ends exactly when the reconciler's guard does, so the teardown is this
	// handler's alone until the reconciler may resume it.
	teardownCtx, cancel := context.WithDeadline(ctx, deleteClaimEnds(rec))
	defer cancel()
	if _, err := s.retireDBInstanceVM(teardownCtx, kv, accountID, rec, reservation.creator); err != nil {
		// The reconciler finishes the delete once the modify lets go, or once
		// the final snapshot settles.
		if errors.Is(err, errModifyInProgress) || errors.Is(err, errFinalSnapshotInProgress) ||
			errors.Is(err, errFinalSnapshotFailed) {
			return &rds.DeleteDBInstanceOutput{DBInstance: s.projectDBInstance(rec)}, nil
		}
		return nil, err
	}
	// Purging the automated backups scales with how many are stored, so the rest
	// of the teardown is the reconciler's, which this hands it straight away.
	s.handOffTeardown(teardownCtx, kv, id)

	// Answered with the state the delete recorded, as AWS does, which reports
	// the instance as deleting.
	return &rds.DeleteDBInstanceOutput{DBInstance: s.projectDBInstance(rec)}, nil
}

// Ends the handler's claim early. A write that does not land only leaves the
// reconciler waiting for the claim to run out.
func (s *Service) handOffTeardown(ctx context.Context, kv *kvstore.Bucket, id string) {
	if _, err := s.updateInstanceIf(ctx, kv, id, func(stored *DBInstanceRecord) bool {
		if stored.Status != StatusDeleting {
			return false
		}
		stored.TeardownHandedOff = true
		return true
	}); err != nil {
		slog.WarnContext(ctx, "rds: handing a delete to the reconciler failed; it resumes once the claim ends",
			"dbInstance", id, "err", err)
	}
}

// One of the two is required, exactly as AWS: omitting both is the request that
// would otherwise silently destroy the only copy of the data.
func validateDeleteRequest(input *rds.DeleteDBInstanceInput) (string, error) {
	if input == nil {
		return "", awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "empty request")
	}
	if aws.StringValue(input.DBInstanceIdentifier) == "" {
		return "", awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "DBInstanceIdentifier is required")
	}

	skip := aws.BoolValue(input.SkipFinalSnapshot)
	identifier := aws.StringValue(input.FinalDBSnapshotIdentifier)
	switch {
	case skip && identifier != "":
		return "", awserrors.Errorf(awserrors.ErrorInvalidParameterCombination,
			"Only one of SkipFinalSnapshot and FinalDBSnapshotIdentifier can be specified")
	case !skip && identifier == "":
		return "", awserrors.Errorf(awserrors.ErrorInvalidParameterCombination,
			"FinalDBSnapshotIdentifier is required unless SkipFinalSnapshot is specified.")
	}
	if identifier != "" {
		if err := validateDBSnapshotIdentifier(identifier); err != nil {
			return "", err
		}
	}
	return identifier, nil
}

// How the in-flight delete's snapshot choice reads back to the customer, in the
// terms they supplied it in.
func snapshotChoice(identifier string) string {
	if identifier == "" {
		return "SkipFinalSnapshot"
	}
	return "FinalDBSnapshotIdentifier " + identifier
}

// A snapshot record outlives the DB instance record it was taken from, so an
// identifier reused by a later instance of the same name collides with the
// earlier one. Only a record naming this same instance and its current data
// volume is a resumed teardown's own work.
func finalSnapshotIsOurs(existing *DBSnapshotRecord, rec *DBInstanceRecord) bool {
	sameSource := existing.DBInstanceIdentifier == rec.DBInstanceIdentifier &&
		existing.SourceVolumeID == rec.DataVolumeID
	legacyFinal := rec.Status == StatusDeleting &&
		rec.FinalSnapshotIdentifier == existing.DBSnapshotIdentifier
	return sameSource && (existing.FinalSnapshot || legacyFinal)
}

// Rejects a taken identifier before anything is torn down, as AWS does. Leaving
// it to the snapshot step would terminate the VM first and then fail on an
// error no retry can clear.
func (s *Service) checkFinalSnapshotAvailable(ctx context.Context, kv *kvstore.Bucket, rec *DBInstanceRecord, identifier string) error {
	if identifier == "" {
		return nil
	}
	var existing DBSnapshotRecord
	found, err := getJSON(ctx, kv, DBSnapshotKey(identifier), &existing)
	if err != nil || !found {
		return err
	}
	if finalSnapshotIsOurs(&existing, rec) {
		return nil
	}
	return awserrors.Errorf(awserrors.ErrorDBSnapshotAlreadyExists, "DB snapshot %s already exists", identifier)
}

// The teardown chain. Ordering is forced by what holds what: the VM has to go
// before its ENIs and volume can be released, and the final snapshot is taken
// once the VM is gone so it reads a sealed data volume rather than one a live
// engine is still writing to.
//
// Every step treats a missing resource as done, so this is safe to re-run from
// any point it stopped at.
func (s *Service) teardownDBInstance(ctx context.Context, kv *kvstore.Bucket, accountID string,
	rec *DBInstanceRecord, finalSnapshotCreator bool) error {
	// A handed-off delete has already retired its VM and cut its final snapshot.
	if !rec.TeardownHandedOff {
		retired, err := s.retireDBInstanceVM(ctx, kv, accountID, rec, finalSnapshotCreator)
		if err != nil {
			return err
		}
		rec = retired
	}
	// Before the volume is released, so the automated backups are no longer holding
	// its chunks when that decides between deleting and retaining it. AWS keeps
	// automated backups after a delete as a separate resource; doing that here
	// would pin the data volume indefinitely under the retention rule.
	if err := s.purgeAutomatedBackups(ctx, kv, accountID, rec.DBInstanceIdentifier); err != nil {
		return fmt.Errorf("rds: sweep the automated backups of %s: %w", rec.DBInstanceIdentifier, err)
	}
	if err := s.releaseDataVolume(ctx, kv, accountID, rec); err != nil {
		return err
	}

	s.deleteInstanceENIs(ctx, accountID, rec)

	if rec.InstanceID != "" {
		if err := s.DeleteInstanceIndex(ctx, rec.InstanceID); err != nil {
			return fmt.Errorf("rds: delete the instance index entry for %s: %w", rec.DBInstanceIdentifier, err)
		}
	}
	// Before the record, so a teardown that stops here leaves no ciphertext
	// behind that nothing names.
	if err := deleteBootstrapPayload(ctx, kv, rec.DBInstanceIdentifier); err != nil {
		return err
	}
	// Last: while it exists the instance is still nameable, and everything above
	// is reachable only through it.
	if err := kv.Delete(ctx, DBInstanceKey(rec.DBInstanceIdentifier)); err != nil {
		return fmt.Errorf("rds: delete the DB instance record for %s: %w", rec.DBInstanceIdentifier, err)
	}

	slog.InfoContext(ctx, "rds: DB instance deleted",
		"dbInstance", rec.DBInstanceIdentifier, "accountId", accountID,
		"finalSnapshot", rec.FinalSnapshotIdentifier)
	return nil
}

// The request-scaled head of the teardown, up to a sealed data volume and the
// final snapshot, returning the record it worked from.
func (s *Service) retireDBInstanceVM(ctx context.Context, kv *kvstore.Bucket, accountID string,
	rec *DBInstanceRecord, finalSnapshotCreator bool) (*DBInstanceRecord, error) {
	current, _, err := s.getDBInstance(ctx, kv, rec.DBInstanceIdentifier)
	if err != nil {
		return nil, err
	}
	if current.ModifyLease.live() {
		return nil, errModifyInProgress
	}
	// A modify that finished since the delete was accepted may have replaced the
	// VM, so the teardown works from the record as it is now.
	rec = current

	// Asked to stop cleanly even though the VM is about to go: it is what makes
	// the final snapshot a clean checkpoint rather than one needing WAL replay.
	// Once the final snapshot is cut the VM is already gone, so a resumed
	// teardown waiting on that snapshot has no engine left to stop.
	if rec.FinalSnapshotIdentifier != "" && !s.finalSnapshotCut(ctx, kv, rec) {
		s.stopEngineOrRecordFallback(ctx, accountID, rec, "deleting")
	}

	// The engine stop swallows a deadline, and a handler past its claim must not
	// start a terminate the reconciler may already be running.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.terminateInstanceVM(ctx, rec.InstanceID, rec.DataVolumeID); err != nil {
		return nil, fmt.Errorf("rds: terminate the VM behind %s: %w", rec.DBInstanceIdentifier, err)
	}
	if err := s.requireDataVolumeDetached(ctx, rec.DataVolumeID, rec.InstanceID); err != nil {
		return nil, err
	}
	if err := s.takeFinalSnapshot(ctx, kv, accountID, rec, finalSnapshotCreator); err != nil {
		return nil, err
	}
	return rec, nil
}

// A VM no node owns is either already gone or stopped, and a stopped one is
// terminated from its shared record once its data volume is out of that record.
// An unreadable ownership record, or a record that names a customer instance,
// is returned so the delete stops and nothing is touched.
func (s *Service) terminateInstanceVM(ctx context.Context, instanceID, dataVolumeID string) error {
	if instanceID == "" {
		return nil
	}
	launcher := s.deps.Launch.Instance
	if launcher == nil {
		return errors.New("rds: no system-instance launcher configured")
	}
	err := launcher.TerminateSystemInstance(instanceID)
	if err == nil {
		return nil
	}
	if !errors.Is(err, systeminstance.ErrSystemInstanceNotFound) {
		return err
	}
	if s.deps.Instances == nil {
		return nil
	}
	if err := s.releaseDataVolumeFromStopped(ctx, instanceID, dataVolumeID); err != nil {
		return err
	}
	if err := s.deps.Instances.TerminateStoppedInstance(ctx, instanceID); err != nil {
		return fmt.Errorf("terminate the stopped VM %s: %w", instanceID, err)
	}
	return nil
}

// Anything that later terminates the stopped record, or retries its teardown,
// detaches every volume the record names, whatever that volume is attached to
// by then. So the data volume leaves the record before the volume is released.
func (s *Service) releaseDataVolumeFromStopped(ctx context.Context, instanceID, volumeID string) error {
	if volumeID == "" {
		return nil
	}
	if err := s.deps.Instances.DetachVolumeFromStopped(ctx, instanceID, volumeID); err != nil {
		return fmt.Errorf("rds: remove the data volume %s from the stopped VM %s: %w", volumeID, instanceID, err)
	}
	attachedTo, err := s.dataVolumeAttachment(ctx, volumeID)
	if err != nil || attachedTo != instanceID {
		return err
	}
	// The release a customer's detach from a stopped instance makes, which owes
	// the node still exporting the volume an unpublish.
	// Naming the instance checked above means a volume attached elsewhere, or
	// detached, since that check is refused rather than detached: either way it
	// is no longer this instance's.
	if _, err := s.deps.Storage.ForceDetachVolume(ctx, &ec2.DetachVolumeInput{
		VolumeId: aws.String(volumeID), InstanceId: aws.String(instanceID), Force: aws.Bool(true),
	}, awsidentifiers.GlobalAccountID); err != nil && !releasedElsewhere(err) {
		return fmt.Errorf("rds: release the data volume %s from the stopped VM %s: %w", volumeID, instanceID, err)
	}
	return nil
}

// releasedElsewhere is a forced detach refused because the volume is gone,
// unattached, or attached to another instance.
func releasedElsewhere(err error) bool {
	return awserrors.IsErrorCode(err, awserrors.ErrorInvalidVolumeNotFound) ||
		awserrors.IsErrorCode(err, awserrors.ErrorIncorrectState) ||
		awserrors.IsErrorCode(err, awserrors.ErrorInvalidAttachmentNotFound)
}

// A volume left attached would be retained as if a snapshot held it, so the
// teardown stops here and its retry releases the volume.
func (s *Service) requireDataVolumeDetached(ctx context.Context, volumeID, instanceID string) error {
	if volumeID == "" || instanceID == "" {
		return nil
	}
	attachedTo, err := s.dataVolumeAttachment(ctx, volumeID)
	if err != nil {
		return err
	}
	if attachedTo == instanceID {
		return fmt.Errorf("rds: the data volume %s is still attached to the terminated VM %s", volumeID, instanceID)
	}
	return nil
}

// The instance the data volume is attached to, empty when it is detached, gone
// or there is no volume service to ask.
func (s *Service) dataVolumeAttachment(ctx context.Context, volumeID string) (string, error) {
	if volumeID == "" || s.deps.Storage == nil {
		return "", nil
	}
	_, attachedTo, err := s.dataVolumeState(ctx, volumeID)
	if err != nil {
		if awserrors.IsErrorCode(err, awserrors.ErrorInvalidVolumeNotFound) || errors.Is(err, errDataVolumeGone) {
			return "", nil
		}
		return "", fmt.Errorf("rds: read the data volume %s: %w", volumeID, err)
	}
	return attachedTo, nil
}

// Reserves the final snapshot name before deletion becomes destructive. The
// creator is the only worker allowed to cut new data; retries may adopt data it
// already cut, but cannot race it into making a duplicate snapshot.
func (s *Service) reserveFinalSnapshot(ctx context.Context, kv *kvstore.Bucket, accountID string,
	rec *DBInstanceRecord, identifier string) (finalSnapshotReservation, error) {
	if identifier == "" || rec.DataVolumeID == "" {
		return finalSnapshotReservation{}, nil
	}

	// Manual, deliberately: the customer named it, so only the customer removes it
	// — which is also what keeps the retention sweep away from it.
	record := s.newDBSnapshotRecord(accountID, rec, &validatedSnapshot{
		DBSnapshotIdentifier: identifier,
		SnapshotType:         SnapshotTypeManual,
	})
	record.FinalSnapshot = true
	rev, err := createJSONRevision(ctx, kv, DBSnapshotKey(identifier), &record)
	if err == nil {
		return finalSnapshotReservation{creator: true, revision: rev}, nil
	}
	if !errors.Is(err, kvstore.ErrExists) {
		return finalSnapshotReservation{}, err
	}

	var existing DBSnapshotRecord
	_, found, err := getJSONRevision(ctx, kv, DBSnapshotKey(identifier), &existing)
	if err != nil {
		return finalSnapshotReservation{}, err
	}
	if !found || !finalSnapshotIsOurs(&existing, rec) {
		return finalSnapshotReservation{}, awserrors.Errorf(awserrors.ErrorDBSnapshotAlreadyExists,
			"DB snapshot %s already exists", identifier)
	}
	return finalSnapshotReservation{}, nil
}

// Removes a reservation when the instance never entered deleting or the EC2
// create failed. The revision guard prevents cleanup from deleting a record
// another worker has already completed.
func (s *Service) rollbackFinalSnapshotReservation(ctx context.Context, kv *kvstore.Bucket,
	identifier string, rev uint64) {
	if identifier == "" || rev == 0 {
		return
	}
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	if err := kv.CompareAndDelete(rbCtx, DBSnapshotKey(identifier), rev); err != nil {
		slog.WarnContext(rbCtx, "rds: rollback of a final snapshot reservation failed",
			"dbSnapshot", identifier, "err", err)
	}
}

// Records the final snapshot under the reservation written before teardown. A
// retry first adopts matching EC2 data left by a dead creator; it never cuts a
// second snapshot while that creator may still be running.
func (s *Service) takeFinalSnapshot(ctx context.Context, kv *kvstore.Bucket, accountID string,
	rec *DBInstanceRecord, creator bool) error {
	if rec.FinalSnapshotIdentifier == "" || rec.DataVolumeID == "" {
		return nil
	}
	if s.deps.Snapshots == nil {
		return errors.New("rds: no snapshot service configured")
	}

	key := DBSnapshotKey(rec.FinalSnapshotIdentifier)
	var record DBSnapshotRecord
	rev, found, err := getJSONRevision(ctx, kv, key, &record)
	if err != nil {
		return err
	}
	if !found {
		reservation, err := s.reserveFinalSnapshot(ctx, kv, accountID, rec, rec.FinalSnapshotIdentifier)
		if err != nil {
			return err
		}
		creator = reservation.creator
		rev, found, err = getJSONRevision(ctx, kv, key, &record)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("rds: final snapshot reservation %s is missing", rec.FinalSnapshotIdentifier)
		}
	}
	if !finalSnapshotIsOurs(&record, rec) {
		return awserrors.Errorf(awserrors.ErrorDBSnapshotAlreadyExists,
			"DB snapshot %s already exists", rec.FinalSnapshotIdentifier)
	}
	switch {
	case record.Status == SnapshotStatusAvailable && record.SnapshotID != "":
		return nil
	case record.Status == SnapshotStatusFailed:
		return fmt.Errorf("%w: %s", errFinalSnapshotFailed, rec.FinalSnapshotIdentifier)
	case record.Status != SnapshotStatusCreating:
		return awserrors.Errorf(awserrors.ErrorDBSnapshotInvalidState,
			"DB snapshot %s is %s; expected %s", rec.FinalSnapshotIdentifier, record.Status, SnapshotStatusCreating)
	case record.SnapshotID != "":
		// Already cut and still settling, which reconcileSnapshots records.
		return errFinalSnapshotInProgress
	}

	if !creator {
		snapshotID, state, err := s.findEC2SnapshotFor(ctx, accountID, rec.FinalSnapshotIdentifier)
		if err != nil {
			return err
		}
		if snapshotID == "" {
			return errFinalSnapshotInProgress
		}
		return s.settleFinalSnapshot(ctx, kv, accountID, rec, snapshotID, state)
	}

	// System-owned, like the volume it is taken from: the customer addresses it
	// by its RDS identifier, never by the EC2 snapshot underneath.
	snapshot, err := s.deps.Snapshots.CreateSnapshot(ctx, &ec2.CreateSnapshotInput{
		VolumeId:    aws.String(rec.DataVolumeID),
		Description: aws.String("RDS final snapshot for " + rec.DBInstanceIdentifier),
		TagSpecifications: []*ec2.TagSpecification{{
			ResourceType: aws.String("snapshot"),
			Tags: []*ec2.Tag{
				{Key: aws.String(tags.ManagedByKey), Value: aws.String(tags.ManagedByRDS)},
				{Key: aws.String(rdsInstanceTagKey), Value: aws.String(rec.DBInstanceIdentifier)},
				{Key: aws.String(rdsSnapshotTagKey), Value: aws.String(rec.FinalSnapshotIdentifier)},
				{Key: aws.String(rdsSnapshotAccountTagKey), Value: aws.String(accountID)},
			},
		}},
	}, awsidentifiers.GlobalAccountID)
	if err != nil {
		s.rollbackFinalSnapshotReservation(ctx, kv, rec.FinalSnapshotIdentifier, rev)
		return fmt.Errorf("rds: take the final snapshot of %s: %w", rec.DBInstanceIdentifier, err)
	}
	if snapshot == nil || aws.StringValue(snapshot.SnapshotId) == "" {
		s.rollbackFinalSnapshotReservation(ctx, kv, rec.FinalSnapshotIdentifier, rev)
		return fmt.Errorf("rds: take the final snapshot of %s: empty snapshot id", rec.DBInstanceIdentifier)
	}
	snapshotID := aws.StringValue(snapshot.SnapshotId)
	if err := s.settleFinalSnapshot(ctx, kv, accountID, rec, snapshotID, aws.StringValue(snapshot.State)); err != nil {
		return fmt.Errorf("rds: record the final snapshot of %s: %w", rec.DBInstanceIdentifier, err)
	}
	return nil
}

// Records the final snapshot's EC2 snapshot and its state, reporting a pending
// one as errFinalSnapshotInProgress and an errored or gone one as errFinalSnapshotFailed.
func (s *Service) settleFinalSnapshot(ctx context.Context, kv *kvstore.Bucket, accountID string,
	rec *DBInstanceRecord, snapshotID, state string) error {
	written, err := s.completeFinalSnapshot(ctx, kv, rec, snapshotID, state)
	if err != nil {
		return err
	}
	if written != nil {
		s.recordSnapshotSettled(ctx, accountID, written, state)
	}
	switch status, _ := rdsSnapshotStatus(state); status {
	case SnapshotStatusCreating:
		return errFinalSnapshotInProgress
	case SnapshotStatusFailed:
		return fmt.Errorf("%w: %s", errFinalSnapshotFailed, rec.FinalSnapshotIdentifier)
	}
	return nil
}

// Whether the final snapshot's record already names its EC2 snapshot. A read
// that fails answers false, so the engine stop it guards still runs.
func (s *Service) finalSnapshotCut(ctx context.Context, kv *kvstore.Bucket, rec *DBInstanceRecord) bool {
	var record DBSnapshotRecord
	found, err := getJSON(ctx, kv, DBSnapshotKey(rec.FinalSnapshotIdentifier), &record)
	return err == nil && found && record.SnapshotID != "" && finalSnapshotIsOurs(&record, rec)
}

// How long a deletion has spent tearing down, which transitionTimeout bounds:
// from the later of its start and its final snapshot's creation, so a retaken
// snapshot starts afresh, less the time that snapshot was pending.
func (s *Service) deletionElapsed(ctx context.Context, kv *kvstore.Bucket, rec *DBInstanceRecord) (time.Duration, error) {
	start := transitionStarted(rec)
	if rec.FinalSnapshotIdentifier == "" {
		return time.Since(start), nil
	}
	var record DBSnapshotRecord
	found, err := getJSON(ctx, kv, DBSnapshotKey(rec.FinalSnapshotIdentifier), &record)
	if err != nil {
		return 0, fmt.Errorf("rds: read the final snapshot %s: %w", rec.FinalSnapshotIdentifier, err)
	}
	if !found || !finalSnapshotIsOurs(&record, rec) {
		return time.Since(start), nil
	}
	if record.CreatedAt.After(start) {
		start = record.CreatedAt
	}
	settled := time.Now()
	if record.SettledAt != nil {
		settled = *record.SettledAt
	}
	return time.Since(start) - max(settled.Sub(record.CreatedAt), 0), nil
}

// Writes only the snapshot fields under CAS, preserving tags changed while the
// EC2 snapshot was being cut. It returns the record it wrote, nil when the
// record already said as much.
func (s *Service) completeFinalSnapshot(ctx context.Context, kv *kvstore.Bucket,
	source *DBInstanceRecord, snapshotID, state string) (*DBSnapshotRecord, error) {
	key := DBSnapshotKey(source.FinalSnapshotIdentifier)
	for range tagWriteAttempts {
		var record DBSnapshotRecord
		rev, found, err := getJSONRevision(ctx, kv, key, &record)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("final snapshot reservation %s is missing", source.FinalSnapshotIdentifier)
		}
		if !finalSnapshotIsOurs(&record, source) {
			return nil, awserrors.Errorf(awserrors.ErrorDBSnapshotAlreadyExists,
				"DB snapshot %s already exists", source.FinalSnapshotIdentifier)
		}
		if record.SnapshotID != "" && record.SnapshotID != snapshotID {
			return nil, fmt.Errorf("final snapshot %s already points to %s, not %s",
				source.FinalSnapshotIdentifier, record.SnapshotID, snapshotID)
		}
		want, known := rdsSnapshotStatus(state)
		if !known {
			return nil, fmt.Errorf("final snapshot %s: EC2 snapshot %s reports state %q",
				source.FinalSnapshotIdentifier, snapshotID, state)
		}
		if record.Status == want && record.SnapshotID == snapshotID {
			return nil, nil
		}
		if record.Status != SnapshotStatusCreating {
			return nil, awserrors.Errorf(awserrors.ErrorDBSnapshotInvalidState,
				"DB snapshot %s is %s; expected %s", source.FinalSnapshotIdentifier,
				record.Status, SnapshotStatusCreating)
		}

		record.SnapshotID = snapshotID
		record.Status = want
		if want != SnapshotStatusCreating {
			now := time.Now().UTC()
			record.SettledAt = &now
		}
		if err := updateJSON(ctx, kv, key, rev, &record); err == nil {
			return &record, nil
		} else if !errors.Is(err, kvstore.ErrConflict) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("rds: completing final snapshot %s contended after %d attempts",
		source.FinalSnapshotIdentifier, tagWriteAttempts)
}

// A viperblock snapshot references its source volume's chunk files rather than
// copying them, so the volume cannot be deleted while any snapshot survives —
// including the final one just taken. It is retained instead, recorded with the
// snapshots holding it so the last DeleteDBSnapshot can release it.
func (s *Service) releaseDataVolume(ctx context.Context, kv *kvstore.Bucket, accountID string, rec *DBInstanceRecord) error {
	if rec.DataVolumeID == "" {
		return nil
	}
	holders, err := s.snapshotsHolding(ctx, rec.DataVolumeID)
	if err != nil {
		return err
	}
	if len(holders) > 0 {
		return s.retainDataVolume(ctx, kv, accountID, rec, holders, false)
	}

	if s.deps.Launch.Volume == nil {
		return errors.New("rds: no volume service configured")
	}
	_, err = s.deps.Launch.Volume.DeleteVolume(ctx, &ec2.DeleteVolumeInput{
		VolumeId: aws.String(rec.DataVolumeID),
	}, awsidentifiers.GlobalAccountID)
	switch {
	case err == nil || awserrors.IsNotFound(err):
		return nil
	case awserrors.IsErrorCode(err, awserrors.ErrorVolumeInUse):
		// The volume store's own snapshot index sees a reference the enumeration
		// above did not. Retaining is the safe reading of that disagreement;
		// returning the error would wedge the delete on every retry instead.
		return s.retainDataVolume(ctx, kv, accountID, rec, holders, true)
	default:
		return fmt.Errorf("rds: delete the data volume of %s: %w", rec.DBInstanceIdentifier, err)
	}
}

// Records a volume the teardown left behind, with the snapshots holding it so
// the last DeleteDBSnapshot can release it. holdersUnresolved marks the
// case where the volume store refused the delete but named nobody, so a release
// has to re-check rather than trust an empty list.
func (s *Service) retainDataVolume(ctx context.Context, kv *kvstore.Bucket, accountID string,
	rec *DBInstanceRecord, holders []string, holdersUnresolved bool) error {
	retained := RetainedVolumeRecord{
		VolumeID:             rec.DataVolumeID,
		AccountID:            accountID,
		DBInstanceIdentifier: rec.DBInstanceIdentifier,
		Snapshots:            holders,
		HoldersUnresolved:    holdersUnresolved,
		RetainedAt:           time.Now().UTC(),
	}
	if err := putJSON(ctx, kv, RetainedVolumeKey(rec.DataVolumeID), &retained); err != nil {
		return err
	}
	slog.InfoContext(ctx, "rds: data volume retained; snapshots still reference its chunks",
		"dbInstance", rec.DBInstanceIdentifier, "volumeId", rec.DataVolumeID,
		"snapshots", holders, "holdersUnresolved", holdersUnresolved)
	return nil
}

// The RDS snapshot identifiers whose EC2 snapshot references volumeID. Read
// from EC2 rather than from the RDS key space, because that is what
// DeleteVolume itself enforces against.
func (s *Service) snapshotsHolding(ctx context.Context, volumeID string) ([]string, error) {
	if s.deps.Snapshots == nil {
		return nil, errors.New("rds: no snapshot service configured")
	}
	out, err := s.deps.Snapshots.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{
		Filters: []*ec2.Filter{{
			Name:   aws.String("volume-id"),
			Values: aws.StringSlice([]string{volumeID}),
		}},
	}, awsidentifiers.GlobalAccountID)
	if err != nil {
		if awserrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("rds: list the snapshots of %s: %w", volumeID, err)
	}
	if out == nil {
		return nil, nil
	}
	holders := make([]string, 0, len(out.Snapshots))
	for _, snapshot := range out.Snapshots {
		if id := aws.StringValue(snapshot.SnapshotId); id != "" {
			holders = append(holders, id)
		}
	}
	return holders, nil
}

// The customer ENI is deleted rather than retained: it is the endpoint of an
// instance that no longer exists. Both NICs are removed explicitly because the
// launch created them explicitly, and a leaked ENI holds its subnet address.
func (s *Service) deleteInstanceENIs(ctx context.Context, accountID string, rec *DBInstanceRecord) {
	vpcSvc := s.deps.Launch.VPC
	if vpcSvc == nil {
		return
	}
	if rec.ENIID != "" {
		deleteLaunchENI(ctx, vpcSvc, accountID, rec.ENIID)
	}
	if rec.SystemENIID != "" {
		deleteLaunchENI(ctx, vpcSvc, awsidentifiers.GlobalAccountID, rec.SystemENIID)
	}
}
