package instance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// duringStopCommander runs a hook once, after the stop command lands and before
// StopDBInstance writes its result, so another request acts mid-stop. A set
// fail is what that one stop command then returns.
type duringStopCommander struct {
	*fakeInstanceCommander

	hook func()
	fail error
}

var _ instanceCommander = (*duringStopCommander)(nil)

func (c *duringStopCommander) StopInstance(ctx context.Context, instanceID string) error {
	err := c.fakeInstanceCommander.StopInstance(ctx, instanceID)
	if hook := c.hook; hook != nil {
		c.hook = nil
		hook()
		if c.fail != nil {
			return c.fail
		}
	}
	return err
}

// stopDuring runs StopDBInstance with hook acting while the stop holds the VM.
func (h *lifecycleHarness) stopDuring(t *testing.T, hook func(), fail error) (*rds.StopDBInstanceOutput, error) {
	t.Helper()
	h.svc.deps.Instances = &duringStopCommander{fakeInstanceCommander: h.cmdr, hook: hook, fail: fail}
	return h.svc.StopDBInstance(t.Context(),
		&rds.StopDBInstanceInput{DBInstanceIdentifier: aws.String(testDBID)}, testAccountID)
}

// laterStop models stop A settled by the reconciler, a start back to available,
// and stop B begun, all before A returns. It returns B as begun.
func (h *lifecycleHarness) laterStop(t *testing.T) *DBInstanceRecord {
	t.Helper()
	require.NoError(t, onePass(t, testReconciler(t, h.svc, "node-a")))
	require.Equal(t, StatusStopped, h.record(t).Status, "the reconciler settled stop A")
	kv, err := h.svc.bucket(t.Context(), testAccountID)
	require.NoError(t, err)
	require.NoError(t, h.svc.updateInstance(t.Context(), kv, testDBID, func(rec *DBInstanceRecord) {
		rec.Status = StatusAvailable
		rec.TransitionStartedAt = nil
	}))
	stopB, _, err := h.svc.beginTransition(t.Context(), testAccountID, testDBID, nil,
		StatusStopping, StatusAvailable, StatusFailed)
	require.NoError(t, err)
	return stopB
}

func (h *lifecycleHarness) countEvents(t *testing.T, message string) int {
	t.Helper()
	n := 0
	for _, event := range h.events(t) {
		if event.Message == message {
			n++
		}
	}
	return n
}

const stoppedEvent = "DB instance stopped."

// The reconciler resumed this same stop and landed it first, so the stop's own
// result stands: the caller is told stopped, and the customer gets the event.
func TestStopDBInstance_AnswersStoppedWhenTheReconcilerFinishedTheSameStop(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	seedInstance(t, h.svc, availableRecord())

	out, err := h.stopDuring(t, func() {
		require.NoError(t, onePass(t, testReconciler(t, h.svc, "node-a")))
		require.Equal(t, StatusStopped, h.record(t).Status)
	}, nil)
	require.NoError(t, err)

	assert.Equal(t, string(StatusStopped), aws.StringValue(out.DBInstance.DBInstanceStatus))
	assert.Equal(t, StatusStopped, h.record(t).Status)
	assert.Equal(t, 1, h.countEvents(t, stoppedEvent))
}

// The reconciler wakes on the stopping write while the stop is still waiting on
// the VM. The customer must read stopping until the VM is down, and the stop
// then lands its own result once.
func TestStopDBInstance_ReadsStoppingWhileTheReconcilerSeesTheVMStillUp(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	// One reading for the reconciler's pass and one for the stop's first poll.
	h.vmState.detachReads = 2
	seedInstance(t, h.svc, availableRecord())

	out, err := h.stopDuring(t, func() {
		require.NoError(t, onePass(t, testReconciler(t, h.svc, "node-a")))
		described, err := h.svc.DescribeDBInstances(t.Context(),
			&rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(testDBID)}, testAccountID)
		require.NoError(t, err)
		require.Len(t, described.DBInstances, 1)
		assert.Equal(t, string(StatusStopping), aws.StringValue(described.DBInstances[0].DBInstanceStatus))
	}, nil)
	require.NoError(t, err)

	assert.Equal(t, string(StatusStopped), aws.StringValue(out.DBInstance.DBInstanceStatus))
	assert.Equal(t, 1, h.countEvents(t, stoppedEvent))
}

// A stop that returns after a later stop of the same DB began must leave that
// stop its stopping state, and the later stop still lands its own result.
func TestStopDBInstance_LeavesALaterStopItsStoppingState(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	seedInstance(t, h.svc, availableRecord())

	var stopB *DBInstanceRecord
	out, err := h.stopDuring(t, func() { stopB = h.laterStop(t) }, nil)
	require.NoError(t, err)

	assert.Equal(t, string(StatusStopping), aws.StringValue(out.DBInstance.DBInstanceStatus))
	stored := h.record(t)
	assert.Equal(t, StatusStopping, stored.Status, "stop A must not land on stop B")
	require.NotNil(t, stored.TransitionStartedAt)
	assert.True(t, stored.TransitionStartedAt.Equal(*stopB.TransitionStartedAt))
	assert.Zero(t, h.countEvents(t, stoppedEvent), "stop A did not stop this operation")

	kv, err := h.svc.bucket(t.Context(), testAccountID)
	require.NoError(t, err)
	landed, ok, err := h.svc.completeTransition(t.Context(), kv, stopB, StatusStopped)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, StatusStopped, landed.Status)
	assert.Nil(t, landed.TransitionStartedAt)
}

// The DB the stop acted on is gone, either removed or replaced by a new DB under
// the same identifier. The stop answers not found and leaves a new DB alone.
func TestStopDBInstance_AnswersNotFoundWhenItsDBIsGone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		replace bool
	}{
		{"Removed", false},
		{"IdentifierReused", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newLifecycleHarness(t, false)
			seedInstance(t, h.svc, availableRecord())
			kv, err := h.svc.bucket(t.Context(), testAccountID)
			require.NoError(t, err)

			reused := availableRecord()
			reused.DbiResourceID = "db-BBBBBBBBBBBBBBBBB"
			_, err = h.stopDuring(t, func() {
				require.NoError(t, kv.Delete(t.Context(), DBInstanceKey(testDBID)))
				if tc.replace {
					seedInstance(t, h.svc, reused)
				}
			}, nil)
			require.Error(t, err)
			assert.True(t, awserrors.IsErrorCode(err, awserrors.ErrorDBInstanceNotFound), "got %v", err)
			assert.Zero(t, h.countEvents(t, stoppedEvent))

			if !tc.replace {
				assert.False(t, h.recordExists(t, testDBID))
				return
			}
			stored := h.record(t)
			assert.Equal(t, reused.DbiResourceID, stored.DbiResourceID)
			assert.Equal(t, StatusAvailable, stored.Status, "the new DB is not the stop's to change")
		})
	}
}

// A failed stop marks only its own operation failed. Whatever replaced it while
// the VM call ran keeps the record, and the caller still gets the failure.
func TestStopDBInstance_LateFailureLeavesTheStateThatReplacedIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		act  func(*testing.T, *lifecycleHarness) *time.Time
		want Status
	}{
		{"ReconcilerFinishedTheStop", func(t *testing.T, h *lifecycleHarness) *time.Time {
			require.NoError(t, onePass(t, testReconciler(t, h.svc, "node-a")))
			return h.record(t).TransitionStartedAt
		}, StatusStopped},
		{"DeleteAccepted", func(t *testing.T, h *lifecycleHarness) *time.Time {
			_, err := h.svc.DeleteDBInstance(t.Context(), skipFinalSnapshot(), testAccountID)
			require.NoError(t, err)
			return h.record(t).TransitionStartedAt
		}, StatusDeleting},
		{"LaterStopBegan", func(t *testing.T, h *lifecycleHarness) *time.Time {
			return h.laterStop(t).TransitionStartedAt
		}, StatusStopping},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newLifecycleHarness(t, false)
			seedInstance(t, h.svc, availableRecord())

			var owner *time.Time
			_, err := h.stopDuring(t, func() { owner = tc.act(t, h) },
				errors.New("the node lost the VM"))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "could not be stopped")

			stored := h.record(t)
			assert.Equal(t, tc.want, stored.Status)
			assert.Empty(t, stored.FailureReason)
			assert.Equal(t, owner, stored.TransitionStartedAt, "the owner's stamp is untouched")
		})
	}
}

// Verifies: Q-151 ("the DB parent retains every child obligation"). A
// delete accepted while a stop is running must survive the stop's completion.
func TestQ151_DeleteAcceptedDuringStopSurvivesTheStop(t *testing.T) {
	t.Parallel()
	h := newLifecycleHarness(t, false)
	seedInstance(t, h.svc, availableRecord())

	var deleted *rds.DeleteDBInstanceOutput
	var deleteErr error
	h.svc.deps.Instances = &duringStopCommander{fakeInstanceCommander: h.cmdr, hook: func() {
		deleted, deleteErr = h.svc.DeleteDBInstance(t.Context(), skipFinalSnapshot(), testAccountID)
	}}

	stopped, stopErr := h.svc.StopDBInstance(t.Context(),
		&rds.StopDBInstanceInput{DBInstanceIdentifier: aws.String(testDBID)}, testAccountID)
	require.NoError(t, deleteErr, "the delete was accepted while the stop ran")
	assert.Equal(t, string(StatusDeleting), aws.StringValue(deleted.DBInstance.DBInstanceStatus))
	require.NoError(t, stopErr, "a stop overtaken by a delete still succeeds")
	assert.Equalf(t, string(StatusDeleting), aws.StringValue(stopped.DBInstance.DBInstanceStatus),
		"Q-151: the stop must answer the accepted delete (lifecycle.go StopDBInstance)")
	assert.Zero(t, h.countEvents(t, stoppedEvent), "the stop did not stop this instance")

	described, err := h.svc.DescribeDBInstances(t.Context(),
		&rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(testDBID)}, testAccountID)
	require.NoError(t, err, "the accepted delete is still describable before the reconciler finishes it")
	require.Len(t, described.DBInstances, 1)
	assert.Equalf(t, string(StatusDeleting), aws.StringValue(described.DBInstances[0].DBInstanceStatus),
		"Q-151: the stop overwrote an accepted delete (lifecycle.go completeTransition: writes %s without checking the stored status)", StatusStopped)

	h.convergeDelete(t)
	assert.Falsef(t, h.recordExists(t, testDBID),
		"Q-151: the accepted delete was never finished (lifecycle.go completeTransition: the delete obligation was lost)")
}

// A modify that fails after its record was taken over must leave the new owner
// in place: an accepted delete, which then finishes, or a later modify.
func TestModifyDBInstance_LateFailureLeavesTheStateThatReplacedIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		act  func(context.Context, *testing.T, *modifyHarness)
		want Status
	}{
		{"DeleteAccepted", func(ctx context.Context, t *testing.T, h *modifyHarness) {
			out, err := h.svc.DeleteDBInstance(ctx, skipFinalSnapshot(), testAccountID)
			require.NoError(t, err)
			require.Equal(t, string(StatusDeleting), aws.StringValue(out.DBInstance.DBInstanceStatus))
		}, StatusDeleting},
		{"LaterModifyBegan", func(ctx context.Context, t *testing.T, h *modifyHarness) {
			later := time.Now().UTC().Add(time.Second)
			require.NoError(t, h.svc.updateInstance(ctx, h.kv(t), testDBID, func(rec *DBInstanceRecord) {
				rec.TransitionStartedAt = &later
			}))
		}, StatusModifying},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newModifyHarness(t)
			seedInstance(t, h.svc, modifiableRecord())
			h.storage.modifyErr = errors.New("the volume store rejected the resize")
			var owner *time.Time
			h.storage.onModify = func(ctx context.Context) {
				tc.act(ctx, t, h)
				owner = h.record(t).TransitionStartedAt
			}

			in := modifyInput()
			in.AllocatedStorage = aws.Int64(50)
			in.ApplyImmediately = aws.Bool(true)
			_, err := h.svc.ModifyDBInstance(t.Context(), in, testAccountID)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "could not be modified")

			stored := h.record(t)
			assert.Equal(t, tc.want, stored.Status)
			assert.Empty(t, stored.FailureReason)
			assert.Equal(t, owner, stored.TransitionStartedAt, "the owner's stamp is untouched")

			if tc.want == StatusDeleting {
				// The delete left the teardown to the modify; age its claim so the
				// reconciler takes the delete over.
				claimed := time.Now().UTC().Add(-deleteTimeout - time.Minute)
				require.NoError(t, h.svc.updateInstance(t.Context(), h.kv(t), testDBID, func(rec *DBInstanceRecord) {
					rec.TransitionStartedAt = &claimed
				}))
				h.svc.deps.Snapshots = &fakeSnapshots{}
				require.NoError(t, onePass(t, h.rec))
				_, err := h.svc.DescribeDBInstances(t.Context(),
					&rds.DescribeDBInstancesInput{DBInstanceIdentifier: aws.String(testDBID)}, testAccountID)
				assert.Truef(t, awserrors.IsErrorCode(err, awserrors.ErrorDBInstanceNotFound),
					"the accepted delete finished; got %v", err)
			}
		})
	}
}
