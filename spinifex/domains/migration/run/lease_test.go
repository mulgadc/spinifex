package run

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/generate"
)

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func planned(zone string) *copyPlan {
	return &copyPlan{
		Volumes: []VolumeCopy{{CopyItem: generate.CopyItem{Address: "aws_ebs_volume.data", AZ: zone}, Status: "pending"}},
		Buckets: []BucketCopy{{Address: "aws_s3_bucket.a", Status: "pending"}},
		Planned: 3,
	}
}

func TestClaimRefusedWhileLeaseLiveAndAllowedAfterGrace(t *testing.T) {
	t.Parallel()
	m := &Migration{CopyState: CopyRequested, Role: &applyRole}
	require.NoError(t, m.canClaim(t0, "az1"))
	m.claim("node-a", t0)
	assert.Equal(t, int64(1), m.ClaimEpoch)

	end := t0.Add(leaseDuration)
	require.ErrorIs(t, m.canClaim(t0.Add(time.Second), "az1"), errNotClaimable)
	require.ErrorIs(t, m.canClaim(end.Add(takeoverGrace), "az1"), errNotClaimable, "the grace has not passed")
	require.NoError(t, m.canClaim(end.Add(takeoverGrace+time.Millisecond), "az1"))

	m.claim("node-b", end.Add(time.Minute))
	assert.Equal(t, "node-b", m.ClaimNode)
	assert.Equal(t, int64(2), m.ClaimEpoch)
	assert.True(t, m.holds("node-b", 2))
	assert.False(t, m.holds("node-a", 1), "the old holder lost the claim")
}

func TestClaimRefusedForTerminalDeletedOrForeignRecords(t *testing.T) {
	t.Parallel()
	for name, m := range map[string]*Migration{
		"prototype record": {Role: &applyRole},
		"no role":          {CopyState: CopyRequested},
		"copied":           {CopyState: CopyCopied, Role: &applyRole},
		"failed":           {CopyState: CopyFailed, Role: &applyRole},
		"delete requested": {CopyState: CopyRequested, DeleteRequested: true, Role: &applyRole},
		"other zone": {CopyState: CopyRequested, PlanStored: true, Role: &applyRole,
			Volumes: []VolumeCopy{{CopyItem: generate.CopyItem{AZ: "az2"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.ErrorIs(t, m.canClaim(t0.Add(24*time.Hour), "az1"), errNotClaimable)
		})
	}
}

func TestTransitionsFollowTheTable(t *testing.T) {
	t.Parallel()
	m := &Migration{CopyState: CopyRequested}
	require.ErrorIs(t, m.startCopying(planned("az1")), errNotTransition, "requested cannot start copying")
	require.ErrorIs(t, m.finishCopied(), errNotTransition)

	m.claim("node-a", t0)
	require.ErrorIs(t, m.startCopying(nil), errNotTransition, "no plan is stored and none is given")
	require.ErrorIs(t, m.finishCopied(), errNotTransition, "claimed cannot become copied")
	require.NoError(t, m.startCopying(planned("az1")))
	assert.True(t, m.PlanStored)
	assert.Equal(t, CopyCopying, m.CopyState)
	require.ErrorIs(t, m.finishCopied(), errNotTransition, "the volume is not done")

	m.Volumes[0].Step, m.Volumes[0].Status, m.Volumes[0].TargetVolumeID = StepDone, StatusSucceeded, "vol-1"
	require.ErrorIs(t, m.finishCopied(), errNotTransition, "the bucket is not succeeded")
	m.Buckets[0].Status = StatusSucceeded
	require.NoError(t, m.finishCopied())
	assert.Equal(t, CopyCopied, m.CopyState)
	assert.Equal(t, map[string]string{"aws_ebs_volume.data": "vol-1"}, m.CopyResults.Volumes)
	assert.Equal(t, 60, m.Progress)
	require.ErrorIs(t, m.finishFailed("late", t0), errNotTransition, "copied is terminal")
}

func TestCopiedNeedsAStoredPlan(t *testing.T) {
	t.Parallel()
	m := &Migration{CopyState: CopyCopying}
	require.ErrorIs(t, m.finishCopied(), errNotTransition, "an empty record cannot be copied")
}

func TestTakeoverKeepsAStoredPlanAndFailsRunningBuckets(t *testing.T) {
	t.Parallel()
	m := &Migration{CopyState: CopyRequested, Role: &applyRole}
	m.claim("node-a", t0)
	require.NoError(t, m.startCopying(planned("az1")))
	m.Buckets[0].Status = StatusRunning
	stored := m.Volumes[0].Address

	later := t0.Add(10 * time.Minute)
	require.NoError(t, m.canClaim(later, "az1"))
	m.claim("node-b", later)
	assert.Equal(t, CopyClaimed, m.CopyState)
	assert.Equal(t, StatusFailed, m.Buckets[0].Status)
	assert.Contains(t, m.Buckets[0].Error, "copy interrupted")

	require.NoError(t, m.startCopying(&copyPlan{Volumes: []VolumeCopy{{}}}))
	assert.Equal(t, CopyCopying, m.CopyState)
	require.Len(t, m.Volumes, 1)
	assert.Equal(t, stored, m.Volumes[0].Address, "the stored plan stays")
}

func TestFailedShowsTheError(t *testing.T) {
	t.Parallel()
	m := &Migration{CopyState: CopyClaimed, Status: StatusRunning}
	require.NoError(t, m.finishFailed("boom", t0))
	assert.Equal(t, CopyFailed, m.CopyState)
	assert.Equal(t, StatusFailed, m.Status)
	assert.Equal(t, "boom", m.StatusMessage)
	assert.Equal(t, ms(t0), m.FinishedAt)
}

func TestUpdateMigrationRetriesALostRace(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	st := testStore(kv)
	ctx := t.Context()
	require.NoError(t, st.CreateMigration(ctx, &Migration{MigrationID: "mig-1", AccountID: "000000000001", CopyState: CopyRequested}))
	require.ErrorIs(t, st.CreateMigration(ctx, &Migration{MigrationID: "mig-1", AccountID: "000000000001"}), ErrExists)

	calls := 0
	got, err := st.UpdateMigration(ctx, "000000000001", "mig-1", func(m *Migration) error {
		calls++
		if calls == 1 {
			// Another writer changes the record between the read and the write.
			_, err := st.UpdateMigration(ctx, "000000000001", "mig-1", func(o *Migration) error { o.ApplyNode = "gw-1"; return nil })
			require.NoError(t, err)
		}
		m.ClaimNode = "node-a"
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.Equal(t, "node-a", got.ClaimNode)
	assert.Equal(t, "gw-1", got.ApplyNode, "the retry keeps the other writer's change")

	_, err = st.UpdateMigration(ctx, "000000000001", "mig-1", func(*Migration) error { return errLostClaim })
	require.ErrorIs(t, err, errLostClaim)
	_, err = st.UpdateMigration(ctx, "000000000001", "mig-9", func(*Migration) error { return nil })
	require.ErrorIs(t, err, ErrNotFound)
}

// The next apply starts only from no effect or from a checkpoint of an
// earlier generation that its settled intent and the ledger match.
func TestTheApplyBaseAcceptsOnlyACoveringCheckpoint(t *testing.T) {
	covered := func() *Migration {
		in, cp := testPointers(testAccount, testMigID)
		in.State = IntentSettled
		m := &Migration{AccountID: testAccount, MigrationID: testMigID, ClaimEpoch: 1, ApplyGen: 2, Phase: PhaseApply,
			Intent: in, Checkpoint: cp, Applied: []AppliedResource{{Address: "aws_vpc.a", Action: "create", ID: "vpc-1"}}}
		ledger, err := ledgerDigest(m)
		require.NoError(t, err)
		m.Checkpoint.LedgerDigest = ledger
		return m
	}
	assert.Empty(t, (&Migration{Phase: PhasePlan}).applyBase(), "no effect")
	assert.Empty(t, covered().applyBase())
	cases := map[string]func(m *Migration){
		"open intent":                   func(m *Migration) { m.Intent.State = IntentOpen },
		"no intent":                     func(m *Migration) { m.Intent = nil },
		"no checkpoint":                 func(m *Migration) { m.Checkpoint = nil },
		"checkpoint of this generation": func(m *Migration) { m.ApplyGen = 1 },
		"intent of another epoch":       func(m *Migration) { m.Intent.Epoch = 2; m.ClaimEpoch = 2 },
		"ledger moved": func(m *Migration) {
			m.Applied = append(m.Applied, AppliedResource{Address: "aws_subnet.b", Action: "create", ID: "subnet-1"})
		},
		"checkpoint with no applied resource and no intent": func(m *Migration) {
			m.Intent, m.Applied, m.Phase = nil, nil, PhasePlan
		},
	}
	for name, mutate := range cases {
		m := covered()
		mutate(m)
		assert.NotEmpty(t, m.applyBase(), name)
	}
	m := covered()
	m.Intent, m.Applied, m.Phase = nil, nil, PhasePlan
	assert.False(t, m.noEffect(), "a checkpoint is an effect")
}
