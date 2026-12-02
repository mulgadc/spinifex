package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// claimForRestore writes a stopped instance, claims it, and returns the
// claimed VM with the revision the claim left on the record.
func claimForRestore(t *testing.T, m *JetStreamManager, id string) (*vm.VM, uint64) {
	t.Helper()
	require.NoError(t, m.WriteStoppedInstance(id, &vm.VM{ID: id, InstanceType: "t3.nano"}))
	claimed, err := m.ClaimStoppedInstance(id)
	require.NoError(t, err)
	_, rev, err := m.records.Get(context.Background(), instanceRecordKey(id))
	require.NoError(t, err)
	return claimed, rev
}

func TestRestoreClaimedStoppedInstance_MakesTheInstanceClaimableAgain(t *testing.T) {
	t.Parallel()
	m := newRecordManagerInPackage(t)
	claimed, _ := claimForRestore(t, m, "i-restore")

	require.NoError(t, m.RestoreClaimedStoppedInstance(claimed.ID, claimed))

	_, err := m.ClaimStoppedInstance(claimed.ID)
	assert.NoError(t, err, "a restored instance must be claimable by the next start")
}

// The launch can write the record after the claim. A first write-back must
// still land, because no write of its own can have landed yet.
func TestRestoreClaimedStoppedInstance_LandsAfterTheLaunchMovedTheRevision(t *testing.T) {
	t.Parallel()
	m := newRecordManagerInPackage(t)
	claimed, _ := claimForRestore(t, m, "i-restore-moved")
	require.NoError(t, m.records.Mutate(context.Background(), instanceRecordKey(claimed.ID),
		func(r *vm.InstanceRecord) (bool, error) {
			r.Status.Status = vm.StatePending
			return true, nil
		}))

	require.NoError(t, m.RestoreClaimedStoppedInstance(claimed.ID, claimed))

	got, err := m.LoadStoppedInstance(claimed.ID)
	require.NoError(t, err)
	assert.NotNil(t, got, "the write-back must land on a record the launch rewrote")
}

// Verifies: ADR-0003:S7
// A write that reported failure but landed made the instance claimable, and a
// second start claimed it. The retry must leave that claim alone.
func TestRestoreClaimStep_DoesNotOverwriteANewerClaim(t *testing.T) {
	t.Parallel()
	m := newRecordManagerInPackage(t)
	claimed, rev := claimForRestore(t, m, "i-restore-newer")
	key := instanceRecordKey(claimed.ID)
	_, err := m.records.CompareAndSet(context.Background(), key, stoppedRecord(claimed), rev)
	require.NoError(t, err)
	_, err = m.ClaimStoppedInstance(claimed.ID)
	require.NoError(t, err)

	_, err = m.restoreClaimStep(key, stoppedRecord(claimed), rev)
	require.ErrorIs(t, err, vm.ErrStoppedInstanceClaimed)

	record, err := m.LoadInstanceRecord(claimed.ID)
	require.NoError(t, err)
	require.NotNil(t, record)
	assert.Equal(t, vm.DesiredRunning, record.Spec.DesiredState, "the newer claim must survive the retry")
}

// A write that reported failure and did not land leaves the record at the
// revision it was made against, so the retry writes.
func TestRestoreClaimStep_RetriesAWriteThatDidNotLand(t *testing.T) {
	t.Parallel()
	m := newRecordManagerInPackage(t)
	claimed, rev := claimForRestore(t, m, "i-restore-unlanded")

	_, err := m.restoreClaimStep(instanceRecordKey(claimed.ID), stoppedRecord(claimed), rev)
	require.NoError(t, err)

	got, err := m.LoadStoppedInstance(claimed.ID)
	require.NoError(t, err)
	assert.NotNil(t, got)
}

func TestRetryClaimRestore_RetriesATransientFailure(t *testing.T) {
	t.Parallel()
	var seen []uint64
	err := retryClaimRestore("i-retry", 3, 0, func(landedAt uint64) (uint64, error) {
		seen = append(seen, landedAt)
		if len(seen) < 3 {
			return 7, errors.New("kv timeout")
		}
		return landedAt, nil
	})
	require.NoError(t, err)
	assert.Equal(t, []uint64{0, 7, 7}, seen, "each attempt gets the revision a failed write may have landed at")
}

func TestRetryClaimRestore_StopsAtANewerClaim(t *testing.T) {
	t.Parallel()
	calls := 0
	err := retryClaimRestore("i-retry", 3, 0, func(landedAt uint64) (uint64, error) {
		calls++
		return landedAt, vm.ErrStoppedInstanceClaimed
	})
	require.ErrorIs(t, err, vm.ErrStoppedInstanceClaimed)
	assert.Equal(t, 1, calls)
}

func TestRetryClaimRestore_ReportsTheLastFailure(t *testing.T) {
	t.Parallel()
	calls := 0
	err := retryClaimRestore("i-retry", 3, 0, func(landedAt uint64) (uint64, error) {
		calls++
		return landedAt, errors.New("kv down")
	})
	require.EqualError(t, err, "kv down")
	assert.Equal(t, 3, calls)
}
