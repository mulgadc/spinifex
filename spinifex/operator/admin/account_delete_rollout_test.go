package admin

import (
	"strings"
	"sync"
	"testing"
	"time"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	operatorv1 "github.com/mulgadc/spinifex/contracts/operator/v1"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/capability"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	accountteardown "github.com/mulgadc/spinifex/spinifex/operator/accountlifecycle"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// heldFinalisation holds each account record deletion at its fence until the
// test releases that fence, and keeps what IAM answered.
type heldFinalisation struct {
	accountteardown.IAMBackend

	mu      sync.Mutex
	reached map[uint64]chan struct{}
	release map[uint64]chan struct{}
	result  map[uint64]error
}

func newHeldFinalisation(iam accountteardown.IAMBackend, fences ...uint64) *heldFinalisation {
	h := &heldFinalisation{IAMBackend: iam, reached: map[uint64]chan struct{}{}, release: map[uint64]chan struct{}{}, result: map[uint64]error{}}
	for _, f := range fences {
		h.reached[f], h.release[f] = make(chan struct{}), make(chan struct{})
	}
	return h
}

func (h *heldFinalisation) DeleteAccount(accountID, operationID string, fence uint64) error {
	close(h.reached[fence])
	<-h.release[fence]
	err := h.IAMBackend.DeleteAccount(accountID, operationID, fence)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.result[fence] = err
	return err
}

func (h *heldFinalisation) answered(fence uint64) (error, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	err, ok := h.result[fence]
	return err, ok
}

func (h *heldFinalisation) await(t *testing.T, fence uint64) {
	t.Helper()
	select {
	case <-h.reached[fence]:
	case <-time.After(60 * time.Second):
		t.Fatalf("the holder at fence %d did not reach finalisation", fence)
	}
}

// A deletion paused at an old gateway just before finalisation keeps its hold
// when the roster drops that gateway. The new holder takes over only after the
// old one lost its fence, IAM refuses the old fence, and the new holder ends
// the deletion. Every process uses the new roster by construction: the probe
// asks only the roster it is given, so this fixture cannot prove agreement.
func TestARosterEditAloneDoesNotReleaseAPausedDeletion(t *testing.T) {
	m := newMigrationCluster([]string{"node-1", "node-2"}, false)
	gw := newDeleteAccountCluster(t, m.serve)
	account := newTenantAccount(t, gw, "tenant@example.com").AccountID
	held := newHeldFinalisation(gw.Termination, 1, 2)
	oldGateway, newGateway := gw, gw
	oldGateway.NodeID, oldGateway.Termination = "node-2", held
	newGateway.NodeID, newGateway.Termination = "node-1", held

	_, err := oldGateway.deleteAccount(t.Context(), deleteAccountBody(t, account, "tenant@example.com", deleteClientToken))
	require.NoError(t, err)
	held.await(t, 1)

	// The roster edit: node-2 stops its migration processes and every other
	// process starts again with a roster of node-1 only.
	m.roster.Gateways = []string{"node-1"}
	m.procs[migrationv1.RoleGateway+"/node-2"].exit(t)
	m.restart(t, migrationv1.RoleGateway, "node-1", false)
	m.restart(t, migrationv1.RoleDaemon, "node-1", false)
	require.True(t, capability.NewProbe(m.procs[migrationv1.RoleGateway+"/node-1"].nc, m.roster).Check(t.Context(), "").Ready)

	_, err = newGateway.deleteAccount(t.Context(), deleteAccountBody(t, account, "tenant@example.com", strings.Repeat("b", 32)))
	require.Error(t, err)
	assert.Equal(t, awserrors.ErrorOperationInProgress, err.Error(), "the roster edit alone does not release the hold")
	job := describeDeletion(t, gw, account)
	assert.Equal(t, uint64(1), job.Fence)
	assert.Equal(t, "node-2", job.Holder)
	stored, err := gw.IAM.GetAccount(account)
	require.NoError(t, err)
	assert.Equal(t, "TERMINATING", stored.Status)

	// The old holder is fenced: its lease is gone, the new holder takes the
	// operation to fence 2 and moves the IAM owner there.
	jobs, err := gw.accountDeletionStore(t.Context())
	require.NoError(t, err)
	expireLease(t, jobs, account)
	_, err = newGateway.deleteAccount(t.Context(), deleteAccountBody(t, account, "tenant@example.com", strings.Repeat("b", 32)))
	require.NoError(t, err)
	held.await(t, 2)

	close(held.release[1])
	require.Eventually(t, func() bool { _, ok := held.answered(1); return ok }, 30*time.Second, 10*time.Millisecond)
	oldErr, _ := held.answered(1)
	require.Error(t, oldErr, "IAM refuses the old fence")
	assert.Contains(t, oldErr.Error(), "at fence 1")
	_, err = gw.IAM.GetAccount(account)
	require.NoError(t, err, "the old holder did not finalise")
	assert.Equal(t, uint64(2), describeDeletion(t, gw, account).Fence, "the old holder leaves the new record")

	close(held.release[2])
	job = awaitState(t, gw, account, operatorv1.DeletionStateCompleted)
	assert.Equal(t, "node-1", job.Holder)
	assert.Equal(t, uint64(2), job.Fence)
	newErr, _ := held.answered(2)
	require.NoError(t, newErr)
	_, err = gw.IAM.GetAccount(account)
	assert.Error(t, err, "the compatible holder removed the account")
}

// serveOnly starts the cleanup of the named processes only; the other roster
// processes run an old release that serves no migration route.
func (m *migrationCluster) serveOnly(gateways, daemons []string) func(*testing.T, *nats.Conn, jetstream.JetStream) {
	return func(t *testing.T, nc *nats.Conn, js jetstream.JetStream) {
		t.Helper()
		m.url, m.js = nc.ConnectedUrl(), js
		for _, node := range gateways {
			m.workDir[node] = t.TempDir()
			m.start(t, migrationv1.RoleGateway, node)
		}
		for _, node := range daemons {
			m.start(t, migrationv1.RoleDaemon, node)
		}
	}
}

// A gateway or daemon on the old release does not answer: the participant is
// not clean, the account stays TERMINATING and no legacy stage runs.
func TestAnOldReleaseProcessKeepsTheAccountTerminating(t *testing.T) {
	for name, roster := range map[string]capability.Roster{
		"old daemon":  {Gateways: []string{"node-1"}, Daemons: []string{"node-1", "node-2"}},
		"old gateway": {Gateways: []string{"node-1", "node-2"}, Daemons: []string{"node-1"}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMigrationCluster(nil, false)
			m.roster = roster
			gw := newDeleteAccountCluster(t, m.serveOnly([]string{"node-1"}, []string{"node-1"}))
			gw.teardownOptions = append(gw.teardownOptions, drainBudget(2*time.Second))
			account := newTenantAccount(t, gw, "tenant@example.com").AccountID

			job := deleteOn(t, gw, account)
			assert.Equal(t, operatorv1.DeletionStateFailed, job.State)
			assert.Empty(t, job.Stages, "no legacy stage runs")
			assert.Contains(t, job.Error, "participant migration")
			stored, err := gw.IAM.GetAccount(account)
			require.NoError(t, err)
			assert.Equal(t, "TERMINATING", stored.Status)
		})
	}
}

// After a rollback to the base release, whose engine binds no migration
// participant, an account deletion gives the base result although an earlier
// deletion sealed the account in the migration bucket. The base never reads
// that bucket, so the migration record stays behind as residue.
func TestARolledBackClusterDeletesAsTheBase(t *testing.T) {
	base := baseDeletion(t)
	m := newMigrationCluster([]string{"node-1"}, false)
	gw := newDeleteAccountCluster(t, m.serve)
	account := newTenantAccount(t, gw, "tenant@example.com").AccountID
	kv, err := m.js.KeyValue(t.Context(), connect.Bucket)
	require.NoError(t, err)
	store := &run.Store{KV: kv, Objects: m.objects, Bucket: "platform"}
	require.NoError(t, store.CreateMigration(t.Context(), &run.Migration{MigrationID: "mig-1", AccountID: account,
		AssessmentID: "asmt-1", ConnectionID: "conn-1", Status: run.StatusRunning, Phase: run.PhaseCopy,
		Principal: &run.Principal{AccountID: account, PrincipalType: "user", UserName: "u"}, Applied: []run.AppliedResource{}}))
	for _, key := range []string{accounttermination.ObligationKey(account), accounttermination.SealKey(account)} {
		_, err = kv.Put(t.Context(), key, []byte(`{"account_id":"`+account+`","operation_id":"op-earlier","fence":1}`))
		require.NoError(t, err)
	}

	// The base engine has no participant: the rollback removes the binding.
	gw.teardownOptions = append(gw.teardownOptions, func(e *accountteardown.Engine) { e.Participants = nil })
	job := deleteOn(t, gw, account)
	assertBaseResult(t, gw, base, job, account)
	_, err = store.GetMigration(t.Context(), account, "mig-1")
	assert.NoError(t, err, "the base leaves the migration record")
}
