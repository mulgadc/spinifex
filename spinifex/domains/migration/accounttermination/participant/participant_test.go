package participant

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/s3"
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
	sealErr     error
	inv         run.AccountInventory
	invErr      error
	resolved    bool
	resolvedErr error
	mu          sync.Mutex
	calls       []string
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

func (f *fakeOwner) Resolved(_ context.Context, acct, op string, fence uint64) (bool, error) {
	f.record(fmt.Sprintf("resolved %s %s %d", acct, op, fence))
	return f.resolved, f.resolvedErr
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

// The command seals the account and returns. Until the sweeper resolves the
// obligation every class is incomplete and the pass is blocked; after it,
// every class is clean.
func TestTerminateSealsAndReturnsWithoutARetire(t *testing.T) {
	req := accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2}
	o := &fakeOwner{}
	reply := serverFor(o, nil).Terminate(t.Context(), req)
	assert.Equal(t, []string{"seal " + account + " op-1 2", "resolved " + account + " op-1 2"}, o.calls)
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(reply.Classes))
	for _, c := range reply.Classes {
		assert.Equal(t, []string{accountlifecyclev1.ReasonDraining}, c.Reasons)
	}
	assert.Equal(t, []accountlifecyclev1.BlockedItem{{Class: migrationv1.ClassMigration, Reason: accountlifecyclev1.ReasonDraining, Count: 1}}, reply.Blocked)

	o.resolved = true
	reply = serverFor(o, nil).Terminate(t.Context(), req)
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

// A cleanup state that cannot be read is not clean.
func TestAnUnreadableCleanupStateAnswersIncomplete(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		reason string
	}{
		"leader read": {fmt.Errorf("%w: read seal: timeout", accounttermination.ErrUnknown), accountlifecyclev1.ReasonSealFailed},
		"store":       {errors.New("nats: timeout"), accountlifecyclev1.ReasonStoreError},
	} {
		t.Run(name, func(t *testing.T) {
			o := &fakeOwner{resolved: true, resolvedErr: tc.err}
			reply := serverFor(o, nil).Terminate(t.Context(), accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2})
			assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(reply.Classes))
			assert.Equal(t, []string{tc.reason}, reply.Classes[0].Reasons)
		})
	}
}

func TestServeAnswersBothRoutesInTheQueueGroup(t *testing.T) {
	_, nc, _ := testutil.StartTestJetStream(t)
	first := &fakeOwner{inv: run.AccountInventory{Classes: report(nil)}, resolved: true}
	second := &fakeOwner{inv: first.inv, resolved: true}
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

// liveServer is the routes over a real migration bucket, and the sweeper
// that a daemon runs over the same owner.
type liveServer struct {
	nc      *nats.Conn
	kv      jetstream.KeyValue
	workDir string
	sweeper *run.Sweeper
	// refuse makes every capability proof fail, as a missing responder does.
	refuse atomic.Bool
}

// realServer serves the routes over a real migration bucket for an account
// that IAM holds TERMINATING for op-1 at fence 2.
func realServer(t *testing.T, objects run.Objects) *liveServer {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := connect.OpenBucket(t.Context(), js)
	require.NoError(t, err)
	l := &liveServer{nc: nc, kv: kv}
	sealer := &accounttermination.Sealer{KV: kv, JS: js, Bucket: connect.Bucket,
		Ready: func(context.Context) bool { return !l.refuse.Load() }, Accounts: terminating{op: "op-1", fence: 2}}
	store := &run.Store{KV: kv, Objects: objects, Bucket: "platform"}
	workDir := t.TempDir()
	retire := &run.AccountRetire{
		Drain: &run.AccountDrain{Store: store, Sealer: sealer,
			Census: &accounttermination.Census{JS: js, KV: kv, Bucket: connect.Bucket, Window: 30 * time.Second}},
		WorkDirs: &run.Service{Store: store, Seals: sealer, Config: run.Config{WorkDir: workDir}},
	}
	owner := Retire{retire}
	stop, err := (&Server{Open: func(context.Context) (Owner, error) { return owner, nil }}).Serve(nc)
	require.NoError(t, err)
	t.Cleanup(stop)
	l.workDir, l.sweeper = workDir, &run.Sweeper{Retire: retire}
	return l
}

func (l *liveServer) has(t *testing.T, key string) bool {
	t.Helper()
	_, err := l.kv.Get(t.Context(), key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return false
	}
	require.NoError(t, err)
	return true
}

// The engine's migration binding reaches the owner: the command seals the
// account and returns, the sweeper retires its work directory and resolves
// the obligation, and a repeated command then reports clean without a new
// obligation. Another operation is refused.
func TestTheEngineBindingReachesTheOwner(t *testing.T) {
	l := realServer(t, objectstore.NewMemoryObjectStore())
	ps, err := accountlifecycle.ComposeParticipants(l.nc, []accountlifecyclev1.Declaration{migrationv1.Declaration()})
	require.NoError(t, err)
	client := ps[0].Client
	req := accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2}
	inventory := func() map[string]string {
		inv, err := client.Inventory(t.Context(), accountlifecyclev1.InventoryRequest{AccountID: account})
		require.NoError(t, err)
		return statuses(inv.Classes)
	}

	require.NoError(t, os.MkdirAll(filepath.Join(l.workDir, account, "mig-1"), 0o700))
	reply, err := client.Terminate(t.Context(), req)
	require.NoError(t, err)
	assert.NotEmpty(t, reply.Blocked)
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(reply.Classes))
	assert.True(t, l.has(t, accounttermination.SealKey(account)), "the command seals the account")
	assert.True(t, l.has(t, accounttermination.ObligationKey(account)))
	assert.DirExists(t, filepath.Join(l.workDir, account), "the command retires nothing")
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), inventory())

	resolved, err := l.sweeper.Pass(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, resolved)
	assert.NoDirExists(t, filepath.Join(l.workDir, account))
	assert.False(t, l.has(t, accounttermination.ObligationKey(account)))
	assert.True(t, l.has(t, accounttermination.SealKey(account)), "the seal stays")

	reply, err = client.Terminate(t.Context(), req)
	require.NoError(t, err)
	assert.Empty(t, reply.Blocked)
	assert.Equal(t, every(accountlifecyclev1.StatusClean), statuses(reply.Classes))
	assert.False(t, l.has(t, accounttermination.ObligationKey(account)), "a repeated command records no new obligation")
	assert.Equal(t, every(accountlifecyclev1.StatusClean), inventory())

	other, err := client.Terminate(t.Context(), accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-2", Fence: 3})
	require.NoError(t, err)
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(other.Classes))
	assert.False(t, l.has(t, accounttermination.ObligationKey(account)))
}

// blockingObjects is a store whose listing never returns while ctx lives.
type blockingObjects struct {
	*objectstore.MemoryObjectStore

	listed atomic.Bool
}

func (b *blockingObjects) ListObjectsV2(ctx context.Context, _ *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	b.listed.Store(true)
	<-ctx.Done()
	return nil, ctx.Err()
}

// The command records the obligation and returns while the account's data
// cannot be listed, and the engine's following inventory answers from the
// obligation without a listing.
func TestS8_MigrationTerminateReturnsBeforeTheRetire(t *testing.T) {
	objects := &blockingObjects{MemoryObjectStore: objectstore.NewMemoryObjectStore()}
	l := realServer(t, objects)
	ps, err := accountlifecycle.ComposeParticipants(l.nc, []accountlifecyclev1.Declaration{migrationv1.Declaration()})
	require.NoError(t, err)
	client := ps[0].Client

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reply, err := client.Terminate(ctx, accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2})
	require.NoError(t, err)
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(reply.Classes))
	assert.NotEmpty(t, reply.Blocked)
	assert.True(t, l.has(t, accounttermination.ObligationKey(account)), "the reply follows the recorded obligation")

	for _, bounded := range []bool{false, true} {
		inv, err := client.Inventory(ctx, accountlifecyclev1.InventoryRequest{AccountID: account, Bounded: bounded})
		require.NoError(t, err)
		assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(inv.Classes))
		for _, c := range inv.Classes {
			assert.Equal(t, []string{accountlifecyclev1.ReasonDraining}, c.Reasons)
		}
	}
	assert.False(t, objects.listed.Load(), "no request lists the account's data")
}

// A seal refused for a missing capability answer records nothing, and the
// engine's following inventory answers in bound without a listing.
func TestS8_ARefusedSealAnswersWithoutAListing(t *testing.T) {
	objects := &blockingObjects{MemoryObjectStore: objectstore.NewMemoryObjectStore()}
	l := realServer(t, objects)
	l.refuse.Store(true)
	ps, err := accountlifecycle.ComposeParticipants(l.nc, []accountlifecyclev1.Declaration{migrationv1.Declaration()})
	require.NoError(t, err)
	client := ps[0].Client

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reply, err := client.Terminate(ctx, accountlifecyclev1.TerminateRequest{AccountID: account, OperationID: "op-1", Fence: 2})
	require.NoError(t, err)
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(reply.Classes))
	assert.False(t, l.has(t, accounttermination.SealKey(account)), "a refused seal writes no seal")
	assert.False(t, l.has(t, accounttermination.ObligationKey(account)), "a refused seal writes no obligation")

	inv, err := client.Inventory(ctx, accountlifecyclev1.InventoryRequest{AccountID: account})
	require.NoError(t, err)
	assert.Equal(t, every(accountlifecyclev1.StatusIncomplete), statuses(inv.Classes))
	_, err = client.Inventory(ctx, accountlifecyclev1.InventoryRequest{AccountID: account, Bounded: true})
	require.NoError(t, err)
	assert.False(t, objects.listed.Load(), "no request lists the account's data")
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
