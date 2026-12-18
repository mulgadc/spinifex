package accounttermination

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	migrationv1 "github.com/mulgadc/spinifex/contracts/migration/v1"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stuckDelete is a bucket whose deletes fail, like a release that lost the bus.
type stuckDelete struct{ jetstream.KeyValue }

func (stuckDelete) Delete(context.Context, string, ...jetstream.KVDeleteOpt) error {
	return errors.New("bus unreachable")
}

// cutWatch closes each watch after it passed n entries, like a watch that a
// cancel or a lost subscription ends early.
type cutWatch struct {
	jetstream.KeyValue

	n int
}

type cutWatcher struct {
	jetstream.KeyWatcher

	out chan jetstream.KeyValueEntry
}

func (w *cutWatcher) Updates() <-chan jetstream.KeyValueEntry { return w.out }

func (k cutWatch) Watch(ctx context.Context, keys string, opts ...jetstream.WatchOpt) (jetstream.KeyWatcher, error) {
	w, err := k.KeyValue.Watch(ctx, keys, opts...)
	if err != nil {
		return nil, err
	}
	out := make(chan jetstream.KeyValueEntry)
	go func() {
		defer close(out)
		n := 0
		for e := range w.Updates() {
			if e != nil && n == k.n {
				return
			}
			if e != nil {
				n++
			}
			select {
			case out <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	return &cutWatcher{KeyWatcher: w, out: out}, nil
}

// clock is the census clock. Tests age a presence record by moving it on.
type clock struct{ offset atomic.Int64 }

func (c *clock) now() time.Time          { return time.Now().Add(time.Duration(c.offset.Load())) }
func (c *clock) advance(d time.Duration) { c.offset.Add(int64(d)) }

func (b bus) census(c *clock) *Census {
	return &Census{JS: b.js, KV: b.kv, Bucket: testBucket, Window: 30 * time.Second, Now: c.now}
}

func (b bus) process(c *clock, node, instance, role string) *Gate {
	return &Gate{NC: b.nc, JS: b.js, KV: b.kv, Bucket: testBucket, Node: node, Instance: instance, Role: role, Now: c.now}
}

func (b bus) timedGate(c *clock, node string) *Gate {
	g := b.gate(node)
	g.Now = c.now
	return g
}

// seal seals the account for op at fence and returns the seal revision.
func (b bus) seal(t *testing.T, account, op string, fence uint64) uint64 {
	t.Helper()
	b.account(t, account, iamdomain.AccountStatusTerminating, op, fence)
	res, err := b.sealer(true).Seal(t.Context(), account, op, fence)
	require.NoError(t, err)
	return res.SealRevision
}

func (b bus) presenceOf(t *testing.T, g *Gate) Presence {
	t.Helper()
	e, err := b.kv.Get(t.Context(), PresenceKey(g.Node, g.Instance))
	require.NoError(t, err)
	var p Presence
	require.NoError(t, json.Unmarshal(e.Value(), &p))
	return p
}

func states(t *testing.T, c *Census) map[string]string {
	t.Helper()
	snap, err := c.Take(t.Context(), testAccount)
	require.NoError(t, err)
	out := map[string]string{}
	for _, a := range snap.Admissions {
		out[a.Key] = a.State
	}
	return out
}

func only(t *testing.T, c *Census) Admission {
	t.Helper()
	snap, err := c.Take(t.Context(), testAccount)
	require.NoError(t, err)
	require.Len(t, snap.Admissions, 1)
	return snap.Admissions[0]
}

func holders(t *testing.T, c *Census) []SessionHolder {
	t.Helper()
	snap, err := c.Take(t.Context(), testAccount)
	require.NoError(t, err)
	return snap.SessionHolders
}

func TestAnAdmissionNeedsARole(t *testing.T) {
	b := newBus(t)
	_, err := b.process(&clock{}, "node-1", "i", "").Admit(t.Context(), testAccount, "copy")
	require.ErrorIs(t, err, ErrUnknown)
	assert.Empty(t, b.keys(t, AdmissionFilter(testAccount)))
}

// A process is present before its first admission, so a drain sees every
// process that may hold work.
func TestAnAdmissionWritesThePresenceFirst(t *testing.T) {
	b := newBus(t)
	g := b.gate("node-1")
	release, err := g.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	t.Cleanup(release)
	p := b.presenceOf(t, g)
	assert.Equal(t, migrationv1.RoleGateway, p.Role)
	assert.Empty(t, p.Held, "the record is stored before the admission")
}

// A held admission is live while its process is present. A release whose
// delete failed shows as released once a later presence record omits it.
func TestAReleaseIsProvenByTheNextPresenceRecord(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	g := b.timedGate(c, "node-1")
	g.KV = stuckDelete{b.kv}
	release, err := g.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	b.seal(t, testAccount, "op-1", 3)
	require.NoError(t, g.Beat(t.Context()))
	assert.Equal(t, AdmissionLive, only(t, b.census(c)).State)

	release()
	assert.Equal(t, AdmissionLive, only(t, b.census(c)).State, "no record shows the release yet")
	require.NoError(t, g.Beat(t.Context()))
	a := only(t, b.census(c))
	assert.Equal(t, AdmissionReleased, a.State)

	require.NoError(t, b.census(c).Clear(t.Context(), a))
	assert.Empty(t, b.keys(t, AdmissionFilter(testAccount)))
}

// A record written before the admission does not list it, but it does not
// prove a release either.
func TestAnAdmissionAfterTheLastRecordIsNotReleased(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	g := b.timedGate(c, "node-1")
	release, err := g.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	b.seal(t, testAccount, "op-1", 3)
	t.Cleanup(release)
	assert.Equal(t, AdmissionLive, only(t, b.census(c)).State)

	c.advance(time.Minute)
	assert.Equal(t, AdmissionUnknown, only(t, b.census(c)).State, "a lost process may still write")
	err = b.census(c).Clear(t.Context(), only(t, b.census(c)))
	require.Error(t, err)
	assert.Len(t, b.keys(t, AdmissionFilter(testAccount)), 1, "an unknown admission is kept")
}

// No other process retires an admission: not a later run of the same role
// on the same node, while the old run may be partitioned. Only the old
// run's own record shows the release.
func TestOnlyTheOwnProcessShowsARelease(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	old := b.process(c, "node-1", "inst-old", migrationv1.RoleGateway)
	old.KV = stuckDelete{b.kv}
	release, err := old.Admit(t.Context(), testAccount, "start-migration")
	require.NoError(t, err)
	b.seal(t, testAccount, "op-1", 3)
	require.NoError(t, old.Beat(t.Context()))
	c.advance(time.Minute)

	next := b.process(c, "node-1", "inst-next", migrationv1.RoleGateway)
	require.NoError(t, next.Beat(t.Context()))
	a := only(t, b.census(c))
	assert.Equal(t, AdmissionUnknown, a.State, "a later run on the node does not prove the old one ended")
	require.Error(t, b.census(c).Clear(t.Context(), a))

	require.NoError(t, old.Beat(t.Context()))
	assert.Equal(t, AdmissionLive, only(t, b.census(c)).State, "the partitioned run is back and still holds it")

	release()
	require.NoError(t, old.Beat(t.Context()))
	a = only(t, b.census(c))
	require.Equal(t, AdmissionReleased, a.State)
	require.NoError(t, b.census(c).Clear(t.Context(), a))
	assert.Empty(t, b.keys(t, AdmissionFilter(testAccount)))
}

// A process that stops without Exit writes no record of its end, so its
// held admission stays unknown.
func TestACancelledRunWritesNoExit(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	g := b.timedGate(c, "node-1")
	g.Every = 10 * time.Millisecond
	_, err := g.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	b.seal(t, testAccount, "op-1", 3)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		g.Run(ctx)
		close(done)
	}()
	require.Eventually(t, func() bool { return len(b.presenceOf(t, g).Held) == 1 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	<-done

	assert.False(t, b.presenceOf(t, g).Exited)
	c.advance(time.Minute)
	assert.Equal(t, AdmissionUnknown, only(t, b.census(c)).State)
}

// Exit is written only when no admission is held, after the sessions are
// dropped. A gate that tried to exit admits nothing more.
func TestExitNeedsEveryAdmissionReleased(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	g := b.timedGate(c, "node-1")
	g.KV = stuckDelete{b.kv}
	release, err := g.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	b.seal(t, testAccount, "op-1", 3)
	dropped := 0
	drop := func() { dropped++ }

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, g.Exit(ended, drop), "the exit waits only until its context ends")
	assert.Zero(t, dropped)
	assert.False(t, b.presenceOf(t, g).Exited)
	_, err = g.Admit(t.Context(), testAccount, "apply")
	require.ErrorIs(t, err, ErrUnknown, "no admission after an exit began")

	release()
	require.NoError(t, g.Exit(t.Context(), drop))
	assert.Equal(t, 1, dropped)
	assert.True(t, b.presenceOf(t, g).Exited)
	require.ErrorIs(t, g.Beat(t.Context()), ErrExited)
	assert.True(t, b.presenceOf(t, g).Exited, "a late beat does not undo the exit")

	c.advance(time.Hour)
	assert.Equal(t, AdmissionReleased, only(t, b.census(c)).State)
	assert.Empty(t, holders(t, b.census(c)), "an exited process holds no session")
}

// An exit that starts while an admission is held waits for its release, then
// records the exit.
func TestExitWaitsForAHeldAdmission(t *testing.T) {
	b := newBus(t)
	g := b.timedGate(&clock{}, "node-1")
	release, err := g.Admit(t.Context(), testAccount, "verify-connection")
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- g.Exit(t.Context(), func() {}) }()
	require.Eventually(t, func() bool {
		r, err := g.Admit(t.Context(), testAccount, "verify-connection")
		if err == nil {
			r()
		}
		return errors.Is(err, ErrUnknown)
	}, 5*time.Second, 5*time.Millisecond, "the exit closes the gate to new admissions")
	select {
	case err := <-done:
		t.Fatalf("the exit returned while an admission was held: %v", err)
	default:
	}
	assert.False(t, b.presenceOf(t, g).Exited)

	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the exit did not end after the release")
	}
	assert.True(t, b.presenceOf(t, g).Exited)
}

// A refused admission holds nothing: the same process can still exit, and a
// census of another sealed account finds no session holder in it.
func TestARefusedAdmissionDoesNotHoldTheExit(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	g := b.timedGate(c, "node-1")
	b.seal(t, testAccount, "op-1", 3)
	_, err := g.Admit(t.Context(), testAccount, "start-migration")
	require.ErrorIs(t, err, ErrSealed)
	assert.Empty(t, b.keys(t, AdmissionFilter(testAccount)))

	require.NoError(t, g.Exit(t.Context(), func() {}))
	assert.True(t, b.presenceOf(t, g).Exited)
	b.seal(t, otherAcct, "op-2", 4)
	snap, err := b.census(c).Take(t.Context(), otherAcct)
	require.NoError(t, err)
	assert.Empty(t, snap.SessionHolders)
}

// Each process must show that it dropped the account's sessions at the
// current seal. Absence from a list is not enough, and a later seal needs a
// new acknowledgement.
func TestSessionEvictionIsAcknowledgedAgainstTheCurrentSeal(t *testing.T) {
	b := newBus(t)
	rev := b.seal(t, testAccount, "op-1", 3)
	c := &clock{}
	g := b.timedGate(c, "node-1")
	require.NoError(t, g.Beat(t.Context()))
	key := PresenceKey("node-1", "inst-node-1")
	assert.Equal(t, []SessionHolder{{Process: key, State: AdmissionLive}}, holders(t, b.census(c)))
	c.advance(time.Minute)
	assert.Equal(t, []SessionHolder{{Process: key, State: AdmissionUnknown}}, holders(t, b.census(c)))

	require.NoError(t, g.Evicted(t.Context(), otherAcct, rev+100))
	assert.Len(t, holders(t, b.census(c)), 1, "another account's eviction does not count")
	require.NoError(t, g.Evicted(t.Context(), testAccount, rev))
	assert.Empty(t, holders(t, b.census(c)))

	b.seal(t, testAccount, "op-1", 4)
	assert.Equal(t, []SessionHolder{{Process: key, State: AdmissionLive}}, holders(t, b.census(c)), "a later seal needs a new eviction")
}

// Follow records the eviction only after evict returns, so a refresh that
// holds the cache delays the acknowledgement.
func TestFollowAcknowledgesAfterTheEvictionReturns(t *testing.T) {
	b := newBus(t)
	b.seal(t, testAccount, "op-1", 3)
	c := &clock{}
	g := b.timedGate(c, "node-1")
	g.Every = 10 * time.Millisecond
	entered, release := make(chan string, 1), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g.Follow(ctx, func(acct string) {
		entered <- acct
		<-release
	})
	assert.Equal(t, testAccount, <-entered)
	require.Eventually(t, func() bool { return len(holders(t, b.census(c))) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, AdmissionLive, holders(t, b.census(c))[0].State, "the stalled eviction is not acknowledged")

	close(release)
	require.Eventually(t, func() bool { return len(holders(t, b.census(c))) == 0 }, 5*time.Second, 10*time.Millisecond)
}

func TestACensusNeedsTheSeal(t *testing.T) {
	b := newBus(t)
	_, err := b.census(&clock{}).Take(t.Context(), testAccount)
	require.ErrorIs(t, err, ErrUnknown)
}

// A clear at the census revision never removes a newer write to the key.
func TestAClearKeepsANewerWrite(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	g := b.timedGate(c, "node-1")
	g.KV = stuckDelete{b.kv}
	release, err := g.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	b.seal(t, testAccount, "op-1", 3)
	release()
	require.NoError(t, g.Beat(t.Context()))
	a := only(t, b.census(c))
	require.Equal(t, AdmissionReleased, a.State)
	_, err = b.kv.Put(t.Context(), a.Key, []byte("{}"))
	require.NoError(t, err)
	require.Error(t, b.census(c).Clear(t.Context(), a))
	assert.Len(t, b.keys(t, AdmissionFilter(testAccount)), 1)
}

func TestAnUnreadablePresenceFailsTheCensus(t *testing.T) {
	b := newBus(t)
	b.seal(t, testAccount, "op-1", 3)
	_, err := b.kv.Put(t.Context(), PresenceKey("node-1", "i"), []byte("not json"))
	require.NoError(t, err)
	_, err = b.census(&clock{}).Take(t.Context(), testAccount)
	require.Error(t, err)
}

// A key list that closes before the end marker fails; it is never read as
// the whole inventory.
func TestATruncatedKeyListFailsTheCensus(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	g := b.timedGate(c, "node-1")
	for range 2 {
		r, err := g.Admit(t.Context(), testAccount, "apply")
		require.NoError(t, err)
		t.Cleanup(r)
	}
	b.seal(t, testAccount, "op-1", 3)
	assert.Len(t, states(t, b.census(c)), 2)

	cut := b.census(c)
	cut.KV = cutWatch{KeyValue: b.kv, n: 1}
	_, err := cut.Take(t.Context(), testAccount)
	require.ErrorIs(t, err, ErrTruncated)
}

func TestListKeys(t *testing.T) {
	b := newBus(t)
	got, err := ListKeys(t.Context(), b.kv, "sadm.>")
	require.NoError(t, err)
	assert.Empty(t, got, "an empty filter ends at once")

	for _, k := range []string{"sadm.a.1", "sadm.a.2", "sadm.a.3"} {
		_, err := b.kv.Put(t.Context(), k, []byte("x"))
		require.NoError(t, err)
	}
	require.NoError(t, b.kv.Delete(t.Context(), "sadm.a.2"))
	got, err = ListKeys(t.Context(), b.kv, "sadm.>")
	require.NoError(t, err)
	assert.Equal(t, []string{"sadm.a.1", "sadm.a.3"}, got)

	_, err = ListKeys(t.Context(), cutWatch{KeyValue: b.kv, n: 1}, "sadm.>")
	require.ErrorIs(t, err, ErrTruncated)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = ListKeys(ctx, b.kv, "sadm.>")
	require.Error(t, err)
}

func TestSealedReadsTheSealAtTheLeader(t *testing.T) {
	b := newBus(t)
	g := b.gate("node-1")
	sealed, err := g.Sealed(t.Context(), testAccount)
	require.NoError(t, err)
	assert.False(t, sealed)

	b.seal(t, testAccount, "op-1", 3)
	sealed, err = g.Sealed(t.Context(), testAccount)
	require.NoError(t, err)
	assert.True(t, sealed)
	sealed, err = g.Sealed(t.Context(), otherAcct)
	require.NoError(t, err)
	assert.False(t, sealed)

	require.NoError(t, b.kv.Delete(t.Context(), SealKey(testAccount)))
	sealed, err = g.Sealed(t.Context(), testAccount)
	require.NoError(t, err)
	assert.True(t, sealed, "a delete marker is still a seal")

	g.Bucket = "no-such-bucket"
	_, err = g.Sealed(t.Context(), testAccount)
	require.ErrorIs(t, err, ErrUnknown)
}

func TestWatchSealsReportsPresentAndLaterSeals(t *testing.T) {
	b := newBus(t)
	rev := b.seal(t, testAccount, "op-1", 3)
	type seal struct {
		acct string
		rev  uint64
	}
	got := make(chan seal, 4)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go WatchSeals(ctx, b.kv, func(acct string, rev uint64) { got <- seal{acct, rev} })
	assert.Equal(t, seal{testAccount, rev}, <-got)

	other := b.seal(t, otherAcct, "op-2", 1)
	assert.Equal(t, seal{otherAcct, other}, <-got)
}

func TestProvenNeedsBothMarksAndCurrentAuthority(t *testing.T) {
	b := newBus(t)
	s := b.sealer(true)
	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	require.ErrorIs(t, s.Proven(t.Context(), testAccount, "op-1", 3), ErrUnknown, "no seal")

	_, err := s.Seal(t.Context(), testAccount, "op-1", 3)
	require.NoError(t, err)
	require.NoError(t, s.Proven(t.Context(), testAccount, "op-1", 3))
	require.ErrorIs(t, s.Proven(t.Context(), testAccount, "op-1", 2), ErrOperationMismatch)
	require.ErrorIs(t, s.Proven(t.Context(), testAccount, "op-2", 3), ErrOperationMismatch)

	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 4)
	require.ErrorIs(t, s.Proven(t.Context(), testAccount, "op-1", 3), ErrOperationMismatch, "IAM moved to a later fence")
	require.ErrorIs(t, s.Proven(t.Context(), testAccount, "op-1", 4), ErrOperationMismatch, "the marks still name fence 3")

	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	require.NoError(t, b.kv.Delete(t.Context(), SealKey(testAccount)))
	require.ErrorIs(t, s.Proven(t.Context(), testAccount, "op-1", 3), ErrUnknown, "a deleted seal proves nothing")
	require.NoError(t, b.kv.Delete(t.Context(), ObligationKey(testAccount)))
	require.ErrorIs(t, s.Proven(t.Context(), testAccount, "op-1", 3), ErrUnknown, "the obligation is gone")

	s.JS = nil
	require.ErrorIs(t, s.Proven(t.Context(), testAccount, "op-1", 3), ErrNotReady)
}
