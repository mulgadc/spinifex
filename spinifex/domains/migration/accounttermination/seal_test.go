package accounttermination

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	testutil "github.com/mulgadc/spinifex/internal/testkit"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testBucket  = "spinifex-migration-connect"
	testAccount = "000000000001"
	otherAcct   = "000000000002"
)

type bus struct {
	nc *nats.Conn
	js jetstream.JetStream
	kv jetstream.KeyValue
}

func newBus(t *testing.T) bus {
	t.Helper()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: testBucket, History: 5})
	require.NoError(t, err)
	return bus{nc: nc, js: js, kv: kv}
}

func (b bus) gate(node string) *Gate {
	return &Gate{NC: b.nc, JS: b.js, KV: b.kv, Bucket: testBucket, Node: node, Instance: "inst-" + node, Role: migrationv1.RoleGateway}
}

func (b bus) keys(t *testing.T, filter string) []string {
	t.Helper()
	lister, err := b.kv.ListKeysFiltered(t.Context(), filter)
	require.NoError(t, err)
	var out []string
	for k := range lister.Keys() {
		out = append(out, k)
	}
	return out
}

// terminating writes the IAM account record the seal reads.
func (b bus) account(t *testing.T, id, status, op string, fence uint64) {
	t.Helper()
	kv, err := b.js.CreateOrUpdateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: iamdomain.KVBucketAccounts})
	require.NoError(t, err)
	rec := iamdomain.Account{AccountID: id, Status: status}
	if op != "" {
		rec.TerminationOp = &iamdomain.TerminationOp{OperationID: op, Fence: fence}
	}
	raw, err := json.Marshal(rec)
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), id, raw)
	require.NoError(t, err)
}

func (b bus) sealer(ready bool) *Sealer {
	return &Sealer{KV: b.kv, JS: b.js, Bucket: testBucket, Ready: func(context.Context) bool { return ready },
		Accounts: iamAccounts{Reader: iamdomain.NewAccountStatusReader(b.js)}}
}

func TestAdmissionIsEnumerableUntilReleased(t *testing.T) {
	b := newBus(t)
	release, err := b.gate("node-1").Admit(t.Context(), testAccount, "create-connection")
	require.NoError(t, err)
	got := b.keys(t, AdmissionFilter(testAccount))
	require.Len(t, got, 1)
	assert.Regexp(t, `^sadm\.000000000001\.node-1\.inst-node-1\.create-connection-[0-9a-f]{16}$`, got[0])

	release()
	release()
	assert.Empty(t, b.keys(t, AdmissionFilter(testAccount)))
}

// A writer that took its admission and then stalled stays enumerable after
// the seal, and no admission is stored once the seal exists.
func TestSealOrdersEveryAdmissionBeforeIt(t *testing.T) {
	b := newBus(t)
	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	stalled, err := b.gate("node-1").Admit(t.Context(), testAccount, "start-migration")
	require.NoError(t, err)
	t.Cleanup(stalled)

	res, err := b.sealer(true).Seal(t.Context(), testAccount, "op-1", 3)
	require.NoError(t, err)
	assert.NotZero(t, res.ObligationRevision)
	assert.NotZero(t, res.SealRevision)

	_, err = b.gate("node-2").Admit(t.Context(), testAccount, "start-assessment")
	require.ErrorIs(t, err, ErrSealed)
	assert.Len(t, b.keys(t, AdmissionFilter(testAccount)), 1, "only the stalled writer's admission")

	release, err := b.gate("node-2").Admit(t.Context(), otherAcct, "start-assessment")
	require.NoError(t, err, "another account is not sealed")
	release()
}

// Removing the seal key leaves a delete marker, which still refuses.
func TestADeletedSealStillRefuses(t *testing.T) {
	b := newBus(t)
	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "", 0)
	_, err := b.sealer(true).Seal(t.Context(), testAccount, "", 0)
	require.NoError(t, err)
	require.NoError(t, b.kv.Delete(t.Context(), SealKey(testAccount)))
	_, err = b.gate("node-1").Admit(t.Context(), testAccount, "verify-connection")
	require.ErrorIs(t, err, ErrSealed)
}

// When the seal state cannot be proven nothing is admitted and nothing is
// left behind.
func TestAnUnprovenSealAdmitsNothing(t *testing.T) {
	b := newBus(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := b.gate("node-1").Admit(ctx, testAccount, "create-connection")
	require.ErrorIs(t, err, ErrUnknown)

	_, err = (&Gate{NC: b.nc, JS: b.js, KV: b.kv, Bucket: "no-such-bucket", Node: "node-1", Instance: "i", Role: migrationv1.RoleGateway}).Admit(t.Context(), testAccount, "create-connection")
	require.ErrorIs(t, err, ErrUnknown)

	for _, g := range []*Gate{nil, {}, {NC: b.nc, KV: b.kv, Bucket: testBucket, Node: "node-1", Instance: "i"},
		{NC: b.nc, JS: b.js, KV: b.kv, Bucket: testBucket, Node: "node-1"}} {
		_, err = g.Admit(t.Context(), testAccount, "create-connection")
		require.ErrorIs(t, err, ErrUnknown)
	}
	_, err = b.gate("node-1").Admit(t.Context(), "acct.*", "create-connection")
	require.ErrorIs(t, err, ErrUnknown)
	assert.Empty(t, b.keys(t, "sadm.>"))
}

func TestSealNeedsAProvenClusterAndATerminatingOwner(t *testing.T) {
	b := newBus(t)
	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	b.account(t, otherAcct, iamdomain.AccountStatusActive, "", 0)
	for name, tc := range map[string]struct {
		s       *Sealer
		account string
		op      string
		fence   uint64
		want    error
	}{
		"cluster not proven": {b.sealer(false), testAccount, "op-1", 3, ErrNotReady},
		"not wired":          {&Sealer{KV: b.kv}, testAccount, "op-1", 3, ErrNotReady},
		"account active":     {b.sealer(true), otherAcct, "", 0, ErrNotTerminating},
		"account missing":    {b.sealer(true), "000000000009", "", 0, ErrNotTerminating},
		"another operation":  {b.sealer(true), testAccount, "op-2", 3, ErrOperationMismatch},
		"another fence":      {b.sealer(true), testAccount, "op-1", 2, ErrOperationMismatch},
	} {
		_, err := tc.s.Seal(t.Context(), tc.account, tc.op, tc.fence)
		require.ErrorIs(t, err, tc.want, name)
	}
	assert.Empty(t, b.keys(t, "seal.>"))
	assert.Empty(t, b.keys(t, "cleanup.>"))
}

func TestSealIsIdempotentAndTakenOverOnlyByALaterFence(t *testing.T) {
	b := newBus(t)
	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	first, err := b.sealer(true).Seal(t.Context(), testAccount, "op-1", 3)
	require.NoError(t, err)
	again, err := b.sealer(true).Seal(t.Context(), testAccount, "op-1", 3)
	require.NoError(t, err)
	assert.Equal(t, first, again)

	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 4)
	taken, err := b.sealer(true).Seal(t.Context(), testAccount, "op-1", 4)
	require.NoError(t, err)
	assert.Greater(t, taken.SealRevision, first.SealRevision)
	assert.Equal(t, Mark{AccountID: testAccount, OperationID: "op-1", Fence: 4}, b.mark(t, SealKey(testAccount)))

	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	_, err = b.sealer(true).Seal(t.Context(), testAccount, "op-1", 3)
	require.ErrorIs(t, err, ErrSuperseded)
}

// mark reads a stored mark without its timestamp.
func (b bus) mark(t *testing.T, key string) Mark {
	t.Helper()
	entry, err := b.kv.Get(t.Context(), key)
	require.NoError(t, err)
	var m Mark
	require.NoError(t, json.Unmarshal(entry.Value(), &m))
	m.CreatedAt = 0
	return m
}

// A stored mark of another operation, or a bound mark when IAM reports no
// owner, is refused and kept, even for a higher fence.
func TestAMarkOfAnotherOwnerIsNeverTakenOver(t *testing.T) {
	sealed := Mark{AccountID: testAccount, OperationID: "op-1", Fence: 3}
	for name, tc := range map[string]struct {
		op    string
		fence uint64
	}{
		"another operation at a higher fence": {"op-2", 4},
		"no operation":                        {"", 0},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBus(t)
			b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
			_, err := b.sealer(true).Seal(t.Context(), testAccount, "op-1", 3)
			require.NoError(t, err)

			b.account(t, testAccount, iamdomain.AccountStatusTerminating, tc.op, tc.fence)
			_, err = b.sealer(true).Seal(t.Context(), testAccount, tc.op, tc.fence)
			require.ErrorIs(t, err, ErrInconsistentMark)
			assert.Equal(t, sealed, b.mark(t, ObligationKey(testAccount)))
			assert.Equal(t, sealed, b.mark(t, SealKey(testAccount)))
		})
	}
}

// A mark written while the account had no owner is adopted by the operation
// that later owns it.
func TestALegacyUnboundMarkIsAdoptedByItsOwner(t *testing.T) {
	b := newBus(t)
	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "", 0)
	_, err := b.sealer(true).Seal(t.Context(), testAccount, "", 0)
	require.NoError(t, err)

	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	_, err = b.sealer(true).Seal(t.Context(), testAccount, "op-1", 3)
	require.NoError(t, err)
	want := Mark{AccountID: testAccount, OperationID: "op-1", Fence: 3}
	assert.Equal(t, want, b.mark(t, ObligationKey(testAccount)))
	assert.Equal(t, want, b.mark(t, SealKey(testAccount)))
}

// fenceBumpKV moves the IAM owner to a higher fence of the same operation
// once the write of key lands, as a takeover between the seal steps would.
type fenceBumpKV struct {
	jetstream.KeyValue

	key  string
	bump func()
	once sync.Once
}

func (f *fenceBumpKV) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	rev, err := f.KeyValue.Create(ctx, key, value, opts...)
	if err == nil && key == f.key {
		f.once.Do(f.bump)
	}
	return rev, err
}

// A holder superseded during the seal writes never returns a seal receipt;
// what it wrote stays, and the new owner completes the seal over it.
func TestASealSupersededDuringItsWritesIsNotAuthoritative(t *testing.T) {
	for name, tc := range map[string]struct {
		key      string
		wantSeal bool
	}{
		"after the obligation": {ObligationKey(testAccount), false},
		"after the seal":       {SealKey(testAccount), true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBus(t)
			b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
			s := b.sealer(true)
			s.KV = &fenceBumpKV{KeyValue: b.kv, key: tc.key, bump: func() {
				b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 4)
			}}
			res, err := s.Seal(t.Context(), testAccount, "op-1", 3)
			require.ErrorIs(t, err, ErrOperationMismatch)
			assert.Zero(t, res)
			assert.Equal(t, tc.wantSeal, len(b.keys(t, "seal.>")) == 1, "a written seal stays")
			assert.Len(t, b.keys(t, ObligationFilter()), 1, "the obligation stays pending")

			_, err = b.sealer(true).Seal(t.Context(), testAccount, "op-1", 4)
			require.NoError(t, err)
			want := Mark{AccountID: testAccount, OperationID: "op-1", Fence: 4}
			assert.Equal(t, want, b.mark(t, ObligationKey(testAccount)))
			assert.Equal(t, want, b.mark(t, SealKey(testAccount)))
		})
	}
}

// failSealKV fails the seal write after the obligation write.
type failSealKV struct {
	jetstream.KeyValue
}

func (f failSealKV) Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error) {
	if key == SealKey(testAccount) {
		return 0, errors.New("interrupted")
	}
	return f.KeyValue.Create(ctx, key, value, opts...)
}

// An interrupted seal write leaves a discoverable obligation and no seal; a
// retry completes the seal.
func TestAnInterruptedSealLeavesADiscoverableObligation(t *testing.T) {
	b := newBus(t)
	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	s := b.sealer(true)
	s.KV = failSealKV{b.kv}
	_, err := s.Seal(t.Context(), testAccount, "op-1", 3)
	require.Error(t, err)
	assert.Equal(t, []string{ObligationKey(testAccount)}, b.keys(t, ObligationFilter()))
	assert.Empty(t, b.keys(t, "seal.>"))

	_, err = b.sealer(true).Seal(t.Context(), testAccount, "op-1", 3)
	require.NoError(t, err)
	_, err = b.gate("node-1").Admit(t.Context(), testAccount, "create-connection")
	require.ErrorIs(t, err, ErrSealed)
}

func TestAnUnreadableMarkIsNeverOverwritten(t *testing.T) {
	b := newBus(t)
	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	_, err := b.kv.Put(t.Context(), ObligationKey(testAccount), []byte("{"))
	require.NoError(t, err)
	_, err = b.sealer(true).Seal(t.Context(), testAccount, "op-1", 3)
	require.ErrorContains(t, err, "unreadable mark")
	entry, err := b.kv.Get(t.Context(), ObligationKey(testAccount))
	require.NoError(t, err)
	assert.Equal(t, "{", string(entry.Value()))
	assert.Empty(t, b.keys(t, "seal.>"))
}

// An ack that names no stored sequence is not proof: the writer reads its
// admission back at the leader and refuses when it cannot.
func TestAnAckWithoutASequenceAdmitsNothing(t *testing.T) {
	b := newBus(t)
	sub, err := b.nc.Subscribe("$KV.lying-bucket.>", func(msg *nats.Msg) { _ = msg.Respond([]byte(`{}`)) })
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	g := &Gate{NC: b.nc, JS: b.js, KV: b.kv, Bucket: "lying-bucket", Node: "node-1", Instance: "i", Role: migrationv1.RoleGateway}
	_, err = g.Admit(t.Context(), testAccount, "create-connection")
	require.ErrorIs(t, err, ErrUnknown)
}

func TestAnUnboundAccountRefusesANamedOperation(t *testing.T) {
	b := newBus(t)
	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "", 0)
	_, err := b.sealer(true).Seal(t.Context(), testAccount, "op-1", 3)
	require.ErrorIs(t, err, ErrOperationMismatch)
}

// A gate that is not ready for new work refuses each request that starts it
// and stores nothing, while claims and actions that end or converge work pass.
func TestANotReadyGateRefusesOnlyNewWork(t *testing.T) {
	b := newBus(t)
	g := b.gate("node-1")
	notReady := errors.New("record incomplete")
	g.CreateReady = func(context.Context) error { return notReady }

	for _, action := range []string{"create-connection", "start-assessment", "start-migration", "retry-migration"} {
		_, err := g.Admit(t.Context(), testAccount, action)
		require.ErrorIs(t, err, ErrUnknown, action)
		require.ErrorIs(t, err, notReady, action)
	}
	assert.Empty(t, b.keys(t, AdmissionFilter(testAccount)), "a refused action stores no admission")

	for _, action := range []string{"copy", "apply", "delete-connection", "verify-connection", "sync-status", "end-lost-apply", "write-results"} {
		release, err := g.Admit(t.Context(), testAccount, action)
		require.NoError(t, err, action)
		release()
	}

	g.CreateReady = func(context.Context) error { return nil }
	release, err := g.Admit(t.Context(), testAccount, "start-migration")
	require.NoError(t, err)
	release()
}
