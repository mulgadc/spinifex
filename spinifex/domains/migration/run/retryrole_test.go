package run

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failedRoleRecord is a failed job with a role and a complete copy.
func failedRoleRecord(h *harness) RoleBinding {
	role := testRole
	role.SessionName = roleSessionName(testMigID)
	copiedRecord(h, func(m *Migration) {
		m.Status, m.Phase, m.FinishedAt, m.Principal, m.Role = StatusFailed, PhasePlan, 1000, nil, &role
	})
	return role
}

// A retry whose role check is overtaken by a later failed attempt of the job
// is refused and writes nothing, so a stale check cannot requeue the job.
func TestARetryAuthorizedForAnEarlierAttemptWritesNothing(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, tofu := newService(t, h, "gw-1")
	role := failedRoleRecord(h)
	var after map[string]uint64
	delegate := func(ctx context.Context, roleARN string) (RoleBinding, error) {
		assert.Equal(t, role.RoleARN, roleARN)
		_, err := h.store.UpdateMigration(ctx, testAccount, testMigID, func(m *Migration) error {
			m.FinishedAt = 2000
			return nil
		})
		after = h.jobKeys()
		return RoleBinding{RoleARN: role.RoleARN, RoleID: role.RoleID}, err
	}

	err := svc.RetryMigration(t.Context(), principal, testMigID, delegate)

	require.ErrorIs(t, err, ErrRefused)
	assert.Equal(t, after, h.jobKeys(), "the refused retry writes nothing")
	assert.Equal(t, StatusFailed, h.record().Status)
	assert.Equal(t, 0, tofu.count())
}

// A retry checks the role through the delegate, and a role with another ID
// is refused before any write.
func TestARetryOfAReplacedRoleWritesNothing(t *testing.T) {
	h := newHarness(t)
	completeAssessment(t, h)
	svc, tofu := newService(t, h, "gw-1")
	role := failedRoleRecord(h)
	before := h.jobKeys()

	err := svc.RetryMigration(t.Context(), principal, testMigID, func(context.Context, string) (RoleBinding, error) {
		return RoleBinding{RoleARN: role.RoleARN, RoleID: "AROA0123456789ABCDEFH"}, nil
	})

	require.ErrorIs(t, err, ErrRoleReplaced)
	assert.Equal(t, before, h.jobKeys())
	assert.Equal(t, 0, tofu.count())

	require.NoError(t, svc.RetryMigration(t.Context(), principal, testMigID, func(context.Context, string) (RoleBinding, error) {
		return RoleBinding{RoleARN: role.RoleARN, RoleID: role.RoleID}, nil
	}))
	waitFor(t, h, "the retry ends", func(m *Migration) bool { return m.Status == StatusSucceeded })
}
