package instance

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// duringStopCommander runs a hook once, after the stop command lands and before
// StopDBInstance writes its result, so another request acts mid-stop.
type duringStopCommander struct {
	*fakeInstanceCommander
	hook func()
}

var _ instanceCommander = (*duringStopCommander)(nil)

func (c *duringStopCommander) StopInstance(ctx context.Context, instanceID string) error {
	err := c.fakeInstanceCommander.StopInstance(ctx, instanceID)
	if hook := c.hook; hook != nil {
		c.hook = nil
		hook()
	}
	return err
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
	if stopErr == nil {
		assert.NotEqualf(t, string(StatusStopped), aws.StringValue(stopped.DBInstance.DBInstanceStatus),
			"Q-151: the stop answered stopped for an instance the customer was told is deleting (lifecycle.go StopDBInstance)")
	}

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
