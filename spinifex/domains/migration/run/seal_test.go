package run

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	ec2v1 "github.com/aws/aws-sdk-go/service/ec2"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
)

// keys lists the harness bucket keys that match filter.
func (h *harness) keys(filter string) []string {
	h.t.Helper()
	lister, err := h.kv.ListKeysFiltered(h.t.Context(), filter)
	require.NoError(h.t, err)
	var out []string
	for k := range lister.Keys() {
		out = append(out, k)
	}
	return out
}

// seal asks the real sealer to seal testAccount for op at fence. IAM reports
// the account TERMINATING under op-1 at fence 3; the cluster proof passes.
func (h *harness) seal(op string, fence uint64) error {
	h.t.Helper()
	accounts, err := h.js.CreateOrUpdateKeyValue(h.t.Context(), jetstream.KeyValueConfig{Bucket: iamdomain.KVBucketAccounts})
	require.NoError(h.t, err)
	raw, err := json.Marshal(iamdomain.Account{AccountID: testAccount, Status: iamdomain.AccountStatusTerminating,
		TerminationOp: &iamdomain.TerminationOp{OperationID: "op-1", Fence: 3}})
	require.NoError(h.t, err)
	_, err = accounts.Put(h.t.Context(), testAccount, raw)
	require.NoError(h.t, err)
	s := &accounttermination.Sealer{KV: h.kv, JS: h.js, Bucket: connect.Bucket, Ready: func(context.Context) bool { return true },
		Accounts: iamAccounts{Reader: iamdomain.NewAccountStatusReader(h.js)}}
	_, err = s.Seal(h.t.Context(), testAccount, op, fence)
	return err
}

func (h *harness) revision() uint64 {
	h.t.Helper()
	e, err := h.kv.Get(h.t.Context(), migrationKey(testAccount, testMigID))
	require.NoError(h.t, err)
	return e.Revision()
}

// A seal that names a stale operation or fence is refused and leaves the
// producers open; the owner's seal closes them.
func TestOnlyTheOwnersSealClosesTheProducers(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	completeAssessment(t, h)
	svc, _ := newService(t, h, "gw-1")

	require.ErrorIs(t, h.seal("op-0", 3), accounttermination.ErrOperationMismatch)
	require.ErrorIs(t, h.seal("op-1", 2), accounttermination.ErrOperationMismatch)
	require.ErrorIs(t, h.seal("", 0), accounttermination.ErrOperationMismatch)
	_, err := svc.StartMigration(t.Context(), principal, "asmt-1", "tok-open")
	require.NoError(t, err, "a refused seal closes nothing")

	require.NoError(t, h.seal("op-1", 3))
	_, err = svc.StartMigration(t.Context(), principal, "asmt-1", "tok-sealed")
	require.ErrorIs(t, err, accounttermination.ErrSealed)
	assert.Len(t, h.keys("jobtoken.>"), 1, "the sealed start binds no client token")
}

// After the seal no request or background producer writes for the account.
func TestASealedAccountGetsNoMigrationWrite(t *testing.T) {
	t.Parallel()
	t.Run("StartAssessment", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		svc, _ := newService(t, h, "gw-1")
		require.NoError(t, h.seal("op-1", 3))
		_, err := svc.StartAssessment(t.Context(), principal, "conn-1", "", "tok")
		require.ErrorIs(t, err, accounttermination.ErrSealed)
		assert.Len(t, h.keys("assess.>"), 1, "only the harness assessment")
		assert.Empty(t, h.keys("jobtoken.>"))
	})
	t.Run("StartMigration", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		completeAssessment(t, h)
		svc, _ := newService(t, h, "gw-1")
		require.NoError(t, h.seal("op-1", 3))
		_, err := svc.StartMigration(t.Context(), principal, "asmt-1", "tok")
		require.ErrorIs(t, err, accounttermination.ErrSealed)
		assert.Empty(t, h.keys("jobtoken.>"), "the client token is not bound")
		assert.Empty(t, h.keys("mig.>"))
	})
	t.Run("RetryMigration", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		completeAssessment(t, h)
		svc, tofu := newService(t, h, "gw-1")
		copiedRecord(h, func(m *Migration) { m.Status, m.Phase = StatusFailed, PhaseApply })
		rev := h.revision()
		require.NoError(t, h.seal("op-1", 3))
		err := svc.RetryMigration(t.Context(), principal, testMigID)
		require.ErrorIs(t, err, accounttermination.ErrSealed)
		assert.Equal(t, rev, h.revision())
		assert.Equal(t, 0, tofu.count())
	})
	t.Run("executor claim", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		h.request()
		rev := h.revision()
		require.NoError(t, h.seal("op-1", 3))
		h.executor("node-a").Scan(t.Context())
		assert.Equal(t, rev, h.revision())
		assert.Equal(t, CopyRequested, h.record().CopyState)
		assert.Equal(t, 0, h.vols.createdCount())
	})
	t.Run("apply claim", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		completeAssessment(t, h)
		svc, tofu := newService(t, h, "gw-1")
		svc.hold(testAccount, testMigID, "", localCredentials{})
		copiedRecord(h)
		rev := h.revision()
		require.NoError(t, h.seal("op-1", 3))
		svc.scanApplies(t.Context(), true)
		assert.Equal(t, rev, h.revision())
		assert.False(t, h.record().ApplyStarted)
		assert.Equal(t, 0, tofu.count())
	})
	t.Run("lost apply end", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		svc, _ := newService(t, h, "gw-1")
		copiedRecord(h, func(m *Migration) { m.Phase = PhaseApply })
		rev := h.revision()
		require.NoError(t, h.seal("op-1", 3))
		svc.scanApplies(t.Context(), true)
		assert.Equal(t, rev, h.revision())
		assert.Equal(t, StatusRunning, h.record().Status)
	})
	t.Run("status and results", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		svc, _ := newService(t, h, "gw-1")
		svc.results = &resultsWriter{store: h.store, now: h.clock.Now, interval: time.Hour, ctx: t.Context(),
			jobs: map[string]*resultsJob{}, admit: svc.admit}
		h.request(func(m *Migration) { m.Status = StatusSucceeded })
		require.NoError(t, h.kv.Delete(t.Context(), migrationStatusKey(testAccount, testMigID)))
		require.NoError(t, h.seal("op-1", 3))
		svc.followRecord(t.Context(), h.record(), h.revision())
		assert.Never(t, func() bool {
			_, err := h.store.GetMigrationStatus(t.Context(), testAccount, testMigID)
			return err == nil
		}, 300*time.Millisecond, 20*time.Millisecond, "no status or results write")
		assert.Empty(t, h.keys(accounttermination.AdmissionFilter(testAccount)))
	})
}

// stallVolumes holds the first volume create until released.
type stallVolumes struct {
	*fakeVolumes

	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (s *stallVolumes) CreateVolumeForPreparation(ctx context.Context, in *ec2v1.CreateVolumeInput, acct string) (*ec2v1.Volume, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.fakeVolumes.CreateVolumeForPreparation(ctx, in, acct)
}

// A copy admitted before the seal stays enumerable while it stalls across
// the seal, finishes the work it was admitted for, and then releases.
func TestACopyStalledAcrossTheSealStaysAccounted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.request()
	ex := h.executor("node-a")
	stall := &stallVolumes{fakeVolumes: h.vols, entered: make(chan struct{}), release: make(chan struct{})}
	ex.Volumes = stall
	done := make(chan struct{})
	go func() { defer close(done); ex.Scan(t.Context()) }()
	<-stall.entered

	require.NoError(t, h.seal("op-1", 3))
	held := h.keys(accounttermination.AdmissionFilter(testAccount))
	require.Len(t, held, 1, "the stalled copy is accounted after the seal")
	assert.Regexp(t, `^sadm\.000000000001\.node-a\.inst-node-a\.copy-[0-9a-f]{16}$`, held[0])

	release, err := h.daemonGate("node-b").Admit(t.Context(), testAccount, "copy")
	require.ErrorIs(t, err, accounttermination.ErrSealed)
	assert.Nil(t, release)

	close(stall.release)
	<-done
	assert.Equal(t, CopyCopied, h.record().CopyState)
	assert.Empty(t, h.keys(accounttermination.AdmissionFilter(testAccount)))
}

// A cancelled request takes no admission and writes nothing.
func TestACancelledStartWritesNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	completeAssessment(t, h)
	svc, _ := newService(t, h, "gw-1")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := svc.StartMigration(ctx, principal, "asmt-1", "tok")
	require.ErrorIs(t, err, accounttermination.ErrUnknown)
	assert.Empty(t, h.keys("jobtoken.>"))
	assert.Empty(t, h.keys("mig.>"))
	assert.Empty(t, h.keys("sadm.>"))
}
