package participant

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	accountlifecyclev1 "github.com/mulgadc/spinifex/contracts/accountlifecycle/v1"
	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/connect"
	"github.com/mulgadc/spinifex/spinifex/domains/migration/run"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/operator/accountlifecycle"
	"github.com/mulgadc/spinifex/spinifex/providers/objectstore"
)

const account = "000000000001"

// fakeOwner records the calls and answers with the configured results.
type fakeOwner struct {
	sealErr   error
	inv       run.AccountInventory
	invErr    error
	rep       run.RetireReport
	retireErr error
	mu        sync.Mutex
	calls     []string
}

func (f *fakeOwner) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeOwner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

var _ Owner = (*fakeOwner)(nil)

func (f *fakeOwner) Seal(_ context.Context, acct, op string, fence uint64) error {
	f.record(fmt.Sprintf("seal %s %s %d", acct, op, fence))
	return f.sealErr
}

func (f *fakeOwner) Inventory(_ context.Context, acct string) (run.AccountInventory, error) {
	f.record("inventory " + acct)
	return f.inv, f.invErr
}

func (f *fakeOwner) Preview(_ context.Context, acct string) (run.AccountInventory, error) {
	f.record("preview " + acct)
	return f.inv, f.invErr
}

func (f *fakeOwner) Retire(_ context.Context, acct, op string, fence uint64) (run.RetireReport, error) {
	f.record(fmt.Sprintf("retire %s %s %d", acct, op, fence))
	return f.rep, f.retireErr
}

func serverFor(o Owner, openErr error) *Server {
	return &Server{Open: func(context.Context) (Owner, error) { return o, openErr }}
}

func statuses(cs []accountlifecyclev1.ClassReport) map[string]string {
	out := map[string]string{}
	for _, c := range cs {
		out[c.Class] = c.Status
	}
	return out
}

func every(status string) map[string]string {
	out := map[string]string{}
	for _, c := range migrationv1.Declaration().Classes {
		out[c] = status
	}
	return out
}

func report(statusByClass map[string]string) []accountlifecyclev1.ClassReport {
	var out []accountlifecyclev1.ClassReport
	for _, c := range migrationv1.Declaration().Classes {
		r := accountlifecyclev1.ClassReport{Class: c, Status: statusByClass[c]}
		if r.Status == "" {
			r.Status = accountlifecyclev1.StatusClean
		}
		if r.Status == accountlifecyclev1.StatusPresent {
			r.Remaining = 1
		}
		out = append(out, r)
	}
	return out
}

// A missing bucket is not proof of no data: the cleanup creates the bucket at
// start, so its absence leaves every class incomplete and creates nothing.
func TestAMissingStoreAnswersIncomplete(t *testing.T) {
	_, _, js := testutil.StartTestJetStream(t)
	s := &Server{Open: func(ctx context.Context) (Owner, error) {
		if _, err := js.KeyValue(ctx, "spinifex-migration-absent"); err != nil {
			return nil, fmt.Errorf("open the migration bucket: %w", err)
		}
		return nil, errors.New("the bucket must not exist in this test")
	}}
	inv := s.Inventory(t.Context(), accountlifecyclev1.InventoryRequest{AccountID: account})
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(inv.Classes))
	term := s.Terminate(t.Context(), accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2})
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(term.Classes))
	assert.Empty(t, term.Blocked)

	_, err := js.KeyValue(t.Context(), "spinifex-migration-absent")
	require.ErrorIs(t, err, jetstream.ErrBucketNotFound)
}

func TestAnUnreadableStoreAnswersIncomplete(t *testing.T) {
	s := serverFor(nil, errors.New("nats: timeout"))
	inv := s.Inventory(t.Context(), accountlifecyclev1.InventoryRequest{AccountID: account})
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(inv.Classes))
	term := s.Terminate(t.Context(), accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2})
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(term.Classes))
	for _, c := range term.Classes {
		assert.Equal(t, []string{accountlifecyclev1.ReasonStoreError}, c.Reasons)
	}

	// An owner whose inventory fails also answers incomplete.
	o := &fakeOwner{invErr: errors.New("list keys: truncated")}
	inv = serverFor(o, nil).Inventory(t.Context(), accountlifecyclev1.InventoryRequest{AccountID: account})
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(inv.Classes))
}

func TestInventoryReportsTheOwnersClassesAndWritesNothing(t *testing.T) {
	o := &fakeOwner{inv: run.AccountInventory{Classes: report(map[string]string{migrationv1.ClassConnection: accountlifecyclev1.StatusPresent})}}
	reply := serverFor(o, nil).Inventory(t.Context(), accountlifecyclev1.InventoryRequest{AccountID: account})
	assert.Equal(t, []string{"inventory " + account}, o.calls)
	assert.Equal(t, accountlifecyclev1.StatusPresent, statuses(reply.Classes)[migrationv1.ClassConnection])
	assert.Equal(t, account, reply.AccountID)
	assert.Equal(t, migrationv1.ParticipantName, reply.Participant)
	assert.Equal(t, migrationv1.DeclarationVersion, reply.DeclarationVersion)
	assert.Equal(t, accountlifecyclev1.ContractVersion, reply.ContractVersion)
}

func TestTerminateSealsBeforeItRetires(t *testing.T) {
	o := &fakeOwner{rep: run.RetireReport{Clean: true, Inventory: run.AccountInventory{Classes: report(nil)}}}
	reply := serverFor(o, nil).Terminate(t.Context(), accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2})
	assert.Equal(t, []string{"seal " + account + " op-1 2", "retire " + account + " op-1 2"}, o.calls)
	assert.Equal(t, every(accountlifecyclev1.StatusClean), statuses(reply.Classes))
	assert.Empty(t, reply.Blocked)
}

func TestARefusedSealRetiresNothing(t *testing.T) {
	cases := map[string]struct {
		err    error
		reason string
	}{
		"not terminating": {accounttermination.ErrNotTerminating, accountlifecyclev1.ReasonNotTerminating},
		"another owner":   {accounttermination.ErrOperationMismatch, accountlifecyclev1.ReasonSealFailed},
		"no capability":   {accounttermination.ErrNotReady, accountlifecyclev1.ReasonSealFailed},
		"store":           {errors.New("record seal: nats: timeout"), accountlifecyclev1.ReasonSealFailed},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			o := &fakeOwner{sealErr: tc.err}
			reply := serverFor(o, nil).Terminate(t.Context(), accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2})
			assert.Equal(t, []string{"seal " + account + " op-1 2"}, o.calls)
			assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(reply.Classes))
			for _, c := range reply.Classes {
				assert.Equal(t, []string{tc.reason}, c.Reasons)
			}
		})
	}
}

func TestARetireErrorAnswersIncomplete(t *testing.T) {
	o := &fakeOwner{retireErr: fmt.Errorf("authority lost: %w", accounttermination.ErrOperationMismatch)}
	reply := serverFor(o, nil).Terminate(t.Context(), accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2})
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(reply.Classes))
	assert.Equal(t, []string{accountlifecyclev1.ReasonSealFailed}, reply.Classes[0].Reasons)
}

// An open export whose unpublish is unconfirmed holds the drain. The reply
// blocks the pass; the classes come from a fresh read.
func TestAHeldDrainIsBlocked(t *testing.T) {
	o := &fakeOwner{
		inv: run.AccountInventory{Classes: report(map[string]string{migrationv1.ClassMigration: accountlifecyclev1.StatusPresent})},
		rep: run.RetireReport{Blocked: []run.DrainBlocker{
			{Reason: run.BlockExportUnclosed, Key: "mig." + account + ".mig-1"},
			{Reason: run.BlockCopyRunning, Key: "mig." + account + ".mig-2"},
			{Reason: run.BlockOwnerUnknown, Key: "admit.x"},
		}},
	}
	reply := serverFor(o, nil).Terminate(t.Context(), accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2})
	assert.Equal(t, accountlifecyclev1.StatusPresent, statuses(reply.Classes)[migrationv1.ClassMigration])
	assert.Equal(t, []accountlifecyclev1.BlockedItem{
		{Class: migrationv1.ClassMigration, Reason: accountlifecyclev1.ReasonDraining, Count: 2},
		{Class: migrationv1.ClassMigration, Reason: accountlifecyclev1.ReasonOwnerNotStopped, Count: 1},
	}, reply.Blocked)
}

func TestARetireBlockerTakesItsItemsClass(t *testing.T) {
	key := "conn." + account + ".conn-1"
	o := &fakeOwner{rep: run.RetireReport{
		Inventory: run.AccountInventory{
			Items:   []run.InventoryItem{{Class: migrationv1.ClassConnection, Key: key, Reason: run.BlockUnreadable}},
			Classes: report(map[string]string{migrationv1.ClassConnection: accountlifecyclev1.StatusIncomplete}),
		},
		Blocked: []run.DrainBlocker{{Reason: run.BlockUnreadable, Key: key}, {Reason: run.RetireIncomplete, Key: account}},
	}}
	reply := serverFor(o, nil).Terminate(t.Context(), accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2})
	assert.Equal(t, accountlifecyclev1.StatusIncomplete, statuses(reply.Classes)[migrationv1.ClassConnection])
	assert.Equal(t, []accountlifecyclev1.BlockedItem{
		{Class: migrationv1.ClassConnection, Reason: accountlifecyclev1.ReasonUnreadableRecord, Count: 1},
		{Class: migrationv1.ClassMigration, Reason: accountlifecyclev1.ReasonStoreError, Count: 1},
	}, reply.Blocked)
}

// A pass that is not clean always blocks, even when it names no blocker.
func TestAnUncleanPassWithoutABlockerStillBlocks(t *testing.T) {
	o := &fakeOwner{rep: run.RetireReport{Inventory: run.AccountInventory{Classes: report(nil)}}}
	reply := serverFor(o, nil).Terminate(t.Context(), accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2})
	require.Len(t, reply.Blocked, 1)
	assert.Equal(t, accountlifecyclev1.ReasonStoreError, reply.Blocked[0].Reason)
}

func TestServeAnswersBothRoutesInTheQueueGroup(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	first := &fakeOwner{inv: run.AccountInventory{Classes: report(nil)}, rep: run.RetireReport{Clean: true, Inventory: run.AccountInventory{Classes: report(nil)}}}
	second := &fakeOwner{inv: first.inv, rep: first.rep}
	for _, o := range []*fakeOwner{first, second} {
		stop, err := serverFor(o, nil).Serve(nc)
		require.NoError(t, err)
		t.Cleanup(stop)
	}

	const requests = 6
	for range requests {
		inv, err := natsmsg.NATSRequest[accountlifecyclev1.InventoryReply](t.Context(), nc,
			accountlifecyclev1.InventorySubject(migrationv1.ParticipantName), &accountlifecyclev1.InventoryRequest{AccountID: account}, 5*time.Second, account)
		require.NoError(t, err)
		assert.Equal(t, every(accountlifecyclev1.StatusClean), statuses(inv.Classes))
	}
	term, err := natsmsg.NATSRequest[accountlifecyclev1.TerminateReply](t.Context(), nc,
		accountlifecyclev1.TerminateSubject(migrationv1.ParticipantName),
		&accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2}, 5*time.Second, account)
	require.NoError(t, err)
	assert.Equal(t, account, term.AccountID)
	assert.Empty(t, term.Blocked)
	// The queue group gives each request to one process only.
	assert.Equal(t, requests+2, first.count()+second.count())
}

// terminating is IAM holding the account TERMINATING for one operation.
type terminating struct {
	op    string
	fence uint64
}

func (a terminating) AccountTermination(context.Context, string) (string, string, uint64, error) {
	return "TERMINATING", a.op, a.fence, nil
}

// realServer serves the routes over a real migration bucket for an account
// that IAM holds TERMINATING for op-1 at fence 2.
func realServer(t *testing.T) (*nats.Conn, jetstream.KeyValue, string) {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	sealer := &accounttermination.Sealer{KV: kv, JS: js, Bucket: connect.Bucket,
		Ready: func(context.Context) bool { return true }, Accounts: terminating{op: "op-1", fence: 2}}
	store := &run.Store{KV: kv, Objects: objectstore.NewMemoryObjectStore(), Bucket: "platform"}
	workDir := t.TempDir()
	owner := Retire{&run.AccountRetire{
		Drain: &run.AccountDrain{Store: store, Sealer: sealer,
			Census: &accounttermination.Census{JS: js, KV: kv, Bucket: connect.Bucket, Window: 30 * time.Second}},
		WorkDirs: &run.Service{Store: store, Seals: sealer, Config: run.Config{WorkDir: workDir}},
	}}
	stop, err := (&Server{Open: func(context.Context) (Owner, error) { return owner, nil }}).Serve(nc)
	require.NoError(t, err)
	t.Cleanup(stop)
	return nc, kv, workDir
}

// The engine's migration binding reaches the owner: it seals the account,
// retires its work directory and records, and refuses another operation.
func TestTheEngineBindingReachesTheOwner(t *testing.T) {
	nc, kv, workDir := realServer(t)
	ps, err := accountlifecycle.ComposeParticipants(nc, []accountlifecyclev1.Declaration{migrationv1.Declaration()})
	require.NoError(t, err)
	client := ps[0].Client
	req := accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2}

	require.NoError(t, os.MkdirAll(filepath.Join(workDir, account, "mig-1"), 0o700))
	reply, err := client.Terminate(t.Context(), req)
	require.NoError(t, err)
	assert.Empty(t, reply.Blocked)
	assert.Equal(t, every(accountlifecyclev1.StatusClean), statuses(reply.Classes))
	_, err = kv.Get(t.Context(), accounttermination.SealKey(account))
	require.NoError(t, err, "the command seals the account")
	_, err = os.Stat(filepath.Join(workDir, account))
	require.ErrorIs(t, err, os.ErrNotExist)

	conns := &connect.KVStore{KV: kv}
	require.NoError(t, conns.Create(t.Context(), connect.Record{ConnectionID: "conn-1", AccountID: account, Name: "c", Status: connect.StatusActive}))
	present := func() string {
		inv, err := client.Inventory(t.Context(), accountlifecyclev1.InventoryRequest{AccountID: account})
		require.NoError(t, err)
		return statuses(inv.Classes)[migrationv1.ClassConnection]
	}
	require.Equal(t, accountlifecyclev1.StatusPresent, present())

	other, err := client.Terminate(t.Context(), accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-2", Fence: 3})
	require.NoError(t, err)
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(other.Classes))
	assert.Equal(t, accountlifecyclev1.StatusPresent, present(), "another operation removes nothing")

	reply, err = client.Terminate(t.Context(), req)
	require.NoError(t, err)
	assert.Empty(t, reply.Blocked)
	assert.Equal(t, accountlifecyclev1.StatusClean, present())
}

// A bounded request gets the owner's preview and echoes the bound; any other
// request gets the full inventory. The bound also holds when the owner fails.
func TestABoundedRequestGetsThePreview(t *testing.T) {
	o := &fakeOwner{inv: run.AccountInventory{Classes: report(nil)}}
	s := serverFor(o, nil)
	bounded := s.Inventory(t.Context(), accountlifecyclev1.InventoryRequest{AccountID: account, Bounded: true})
	assert.True(t, bounded.Bounded)
	full := s.Inventory(t.Context(), accountlifecyclev1.InventoryRequest{AccountID: account})
	assert.False(t, full.Bounded)
	assert.Equal(t, []string{"preview " + account, "inventory " + account}, o.calls)

	o.invErr = errors.New("store gone")
	failed := s.Inventory(t.Context(), accountlifecyclev1.InventoryRequest{AccountID: account, Bounded: true})
	assert.True(t, failed.Bounded)
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(failed.Classes))
}
