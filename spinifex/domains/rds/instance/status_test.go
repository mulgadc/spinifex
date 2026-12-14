package instance

import (
	"context"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/rds"
	"github.com/stretchr/testify/assert"
)

func TestStatus_Valid(t *testing.T) {
	t.Parallel()
	for _, s := range []Status{
		StatusCreating, StatusAvailable, StatusModifying, StatusBackingUp,
		StatusRebooting, StatusStopping, StatusStarting, StatusStopped,
		StatusDeleting, StatusDeleted, StatusFailed,
	} {
		assert.True(t, s.Valid(), "status %q should be valid", s)
	}

	// The underlying EC2 states must never leak through as DB instance states,
	// and AWS has no recovering DB instance status.
	for _, s := range []Status{"", "running", "pending", "terminated", "Available", "recovering"} {
		assert.False(t, s.Valid(), "status %q should not be valid", s)
	}
}

func TestCanTransition_Lifecycle(t *testing.T) {
	t.Parallel()
	tests := []struct {
		from, to Status
		want     bool
	}{
		// The happy path through create, use, stop, start and delete.
		{StatusCreating, StatusAvailable, true},
		{StatusAvailable, StatusBackingUp, true},
		{StatusBackingUp, StatusAvailable, true},
		{StatusAvailable, StatusStopping, true},
		{StatusStopping, StatusStopped, true},
		{StatusStopped, StatusStarting, true},
		{StatusStarting, StatusAvailable, true},
		{StatusAvailable, StatusDeleting, true},
		{StatusDeleting, StatusDeleted, true},

		// Failure and self-heal.
		{StatusAvailable, StatusFailed, true},
		{StatusFailed, StatusAvailable, true},
		// A failed instance is exactly the one a customer retries a change on.
		{StatusFailed, StatusModifying, true},
		{StatusAvailable, StatusModifying, true},
		{StatusModifying, StatusAvailable, true},

		// A re-observation of the same state is not an illegal move.
		{StatusAvailable, StatusAvailable, true},
		{StatusDeleted, StatusDeleted, true},

		// A stopped instance has no VM to reboot, but its datadir was sealed by the
		// stop, which is exactly what a snapshot wants to read.
		{StatusStopped, StatusBackingUp, true},
		{StatusStopped, StatusRebooting, false},
		{StatusStopped, StatusAvailable, false},

		// Deletion is one-way: a deleted instance is never resurrected, and a
		// delete in flight is never walked back into service.
		{StatusDeleted, StatusAvailable, false},
		{StatusDeleted, StatusCreating, false},
		{StatusDeleting, StatusAvailable, false},

		// Creation never lands straight in a steady non-available state.
		{StatusCreating, StatusStopped, false},

		// Unknown states resolve to no legal transition at all.
		{StatusAvailable, "running", false},
		{"running", StatusAvailable, false},
		{"running", "running", false},
	}

	for _, tc := range tests {
		assert.Equal(t, tc.want, CanTransition(tc.from, tc.to),
			"CanTransition(%q, %q)", tc.from, tc.to)
	}
}

// Every state the machine can reach must itself be a state the machine knows,
// or the reconciler could write a status it then refuses to read back.
func TestTransitions_TargetsAreValidStates(t *testing.T) {
	t.Parallel()
	for from, targets := range transitions {
		assert.True(t, from.Valid(), "source status %q should be valid", from)
		for _, to := range targets {
			assert.True(t, to.Valid(), "target status %q of %q should be valid", to, from)
		}
	}
}

// observingCommander calls seen once, on the first VM command, which is after
// the operation wrote its transitional status and before it writes a result.
type observingCommander struct {
	*fakeInstanceCommander

	seen func()
}

var _ instanceCommander = (*observingCommander)(nil)

func (c *observingCommander) observe() {
	if seen := c.seen; seen != nil {
		c.seen = nil
		seen()
	}
}

func (c *observingCommander) StopInstance(ctx context.Context, id string) error {
	c.observe()
	return c.fakeInstanceCommander.StopInstance(ctx, id)
}

func (c *observingCommander) RebootInstance(ctx context.Context, id string) error {
	c.observe()
	return c.fakeInstanceCommander.RebootInstance(ctx, id)
}

func (c *observingCommander) StartInstance(ctx context.Context, id string) error {
	c.observe()
	return c.fakeInstanceCommander.StartInstance(ctx, id)
}

// Every status a lifecycle call accepts must have a legal edge to the status
// the call writes, so the table allows what the handlers do.
func TestLifecycleOps_AcceptOnlyLegalEdges(t *testing.T) {
	t.Parallel()
	ops := []struct {
		name string
		// The statuses the API accepts the call from, and the status it writes.
		from []Status
		to   Status
		call func(context.Context, *Service) error
	}{
		{"Stop", []Status{StatusAvailable, StatusFailed}, StatusStopping, func(ctx context.Context, s *Service) error {
			_, err := s.StopDBInstance(ctx, &rds.StopDBInstanceInput{DBInstanceIdentifier: aws.String(testDBID)}, testAccountID)
			return err
		}},
		{"Reboot", []Status{StatusAvailable, StatusFailed}, StatusRebooting, func(ctx context.Context, s *Service) error {
			_, err := s.RebootDBInstance(ctx, &rds.RebootDBInstanceInput{DBInstanceIdentifier: aws.String(testDBID)}, testAccountID)
			return err
		}},
		{"Start", []Status{StatusStopped, StatusFailed}, StatusStarting, func(ctx context.Context, s *Service) error {
			_, err := s.StartDBInstance(ctx, &rds.StartDBInstanceInput{DBInstanceIdentifier: aws.String(testDBID)}, testAccountID)
			return err
		}},
	}
	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			t.Parallel()
			for from := range transitions {
				h := newLifecycleHarness(t, false)
				rec := availableRecord()
				rec.Status = from
				seedInstance(t, h.svc, rec)
				var written Status
				h.svc.deps.Instances = &observingCommander{fakeInstanceCommander: h.cmdr, seen: func() { written = h.record(t).Status }}

				_ = op.call(t.Context(), h.svc)
				if !slices.Contains(op.from, from) {
					assert.Emptyf(t, written, "%s is not accepted from %s", op.name, from)
					continue
				}
				assert.Equalf(t, op.to, written, "%s accepted from %s", op.name, from)
				assert.Truef(t, CanTransition(from, written), "%s accepts %s and writes %s", op.name, from, written)
			}
		})
	}

	t.Run("Modify", func(t *testing.T) {
		t.Parallel()
		for from := range transitions {
			h := newModifyHarness(t)
			rec := modifiableRecord()
			rec.Status = from
			seedInstance(t, h.svc, rec)
			var written Status
			h.storage.onModify = func(context.Context) {
				if written == "" {
					written = h.record(t).Status
				}
			}

			in := modifyInput()
			in.AllocatedStorage = aws.Int64(50)
			in.ApplyImmediately = aws.Bool(true)
			_, _ = h.svc.ModifyDBInstance(t.Context(), in, testAccountID)
			if from != StatusAvailable && from != StatusFailed {
				assert.Emptyf(t, written, "Modify is not accepted from %s", from)
				continue
			}
			assert.Equalf(t, StatusModifying, written, "Modify accepted from %s", from)
			assert.Truef(t, CanTransition(from, written), "Modify accepts %s and writes %s", from, written)
		}
	})
}
