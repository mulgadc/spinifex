//go:build e2e

package rds

import (
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/mulgadc/spinifex/tests/e2e/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// How long the stop request is watched for the stopping status before the
// delete is sent; a stop waits on the engine and then the VM, which takes seconds.
const stopWindowTimeout = 2 * time.Minute

// TestStopThenDeleteKeepsTheDelete sends DeleteDBInstance while a
// StopDBInstance request is still waiting on the VM. The delete the customer
// was told succeeded must finish, and the instance must never show stopped.
func TestStopThenDeleteKeepsTheDelete(t *testing.T) {
	f := requireRDSFixture(t)
	t.Parallel()
	reserveDBVMs(t, dbClass)

	id := fmt.Sprintf("%s-stopdelete-%d", dbInstancePfx, time.Now().Unix())
	harness.Phase(t, "Creating DB instance %q", id)
	createDBInstance(t, f, id)
	t.Cleanup(func() { deleteInstance(t, f, id) })
	waitForAvailable(t, f, id)

	type stopResult struct {
		out *rds.StopDBInstanceOutput
		err error
		at  time.Time
	}
	stopDone := make(chan stopResult, 1)
	go func() {
		out, err := f.AWS.RDS.StopDBInstance(&rds.StopDBInstanceInput{DBInstanceIdentifier: aws.String(id)})
		stopDone <- stopResult{out, err, time.Now()}
	}()

	harness.Phase(t, "Waiting for %q to report stopping", id)
	deadline := time.Now().Add(stopWindowTimeout)
	for {
		current, err := harness.DescribeDBInstance(f.AWS, id)
		require.NoError(t, err, "describe-db-instances")
		status := aws.StringValue(current.DBInstanceStatus)
		if status == "stopping" {
			break
		}
		require.NotEqualf(t, harness.DBInstanceStopped, status,
			"inconclusive: the stop finished before the delete could be sent")
		require.Truef(t, time.Now().Before(deadline), "the instance never reported stopping; last status %q", status)
		time.Sleep(500 * time.Millisecond)
	}

	deleteSent := time.Now()
	deleted, err := f.AWS.RDS.DeleteDBInstance(&rds.DeleteDBInstanceInput{
		DBInstanceIdentifier: aws.String(id),
		SkipFinalSnapshot:    aws.Bool(true),
	})
	require.NoError(t, err, "delete-db-instance while the stop runs")
	assert.Equal(t, "deleting", aws.StringValue(deleted.DBInstance.DBInstanceStatus))

	// Only a stop still running when the delete was sent tests the race. A stop
	// that failed says nothing about its result write, so it is also inconclusive.
	stop := <-stopDone
	require.Truef(t, stop.at.After(deleteSent), "inconclusive: the stop returned before the delete was sent")
	if stop.err != nil {
		require.Truef(t, harness.ErrorCodeIs(stop.err, "DBInstanceNotFound"),
			"inconclusive: the stop failed, so its result write was not exercised: %v", stop.err)
	} else {
		assert.Equal(t, "deleting", aws.StringValue(stop.out.DBInstance.DBInstanceStatus),
			"the stop must answer the accepted delete, not stopped")
	}
	// Every observation until the record goes must be deleting: on dev the stop
	// lands stopped and the instance stays, which fails here or in the wait.
	harness.Phase(t, "Watching %q until the delete removes it", id)
	goneBy := time.Now().Add(stopWindowTimeout)
	for {
		current, err := harness.DescribeDBInstance(f.AWS, id)
		if err != nil {
			require.True(t, harness.ErrorCodeIs(err, "DBInstanceNotFound"), "describe-db-instances: %v", err)
			break
		}
		require.Equal(t, "deleting", aws.StringValue(current.DBInstanceStatus),
			"the stop overwrote the accepted delete")
		require.True(t, time.Now().Before(goneBy), "the accepted delete never finished")
		time.Sleep(500 * time.Millisecond)
	}
}
