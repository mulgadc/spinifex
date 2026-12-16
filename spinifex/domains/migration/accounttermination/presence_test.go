package accounttermination

import (
	"context"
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

func TestAnAdmissionNeedsARole(t *testing.T) {
	b := newBus(t)
	_, err := b.process(&clock{}, "node-1", "i", "").Admit(t.Context(), testAccount, "copy")
	require.ErrorIs(t, err, ErrUnknown)
	assert.Empty(t, b.keys(t, AdmissionFilter(testAccount)))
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
	require.NoError(t, g.Beat(t.Context(), false))
	assert.Equal(t, AdmissionLive, only(t, b.census(c)).State)

	release()
	assert.Equal(t, AdmissionLive, only(t, b.census(c)).State, "no record shows the release yet")
	require.NoError(t, g.Beat(t.Context(), false))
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
	require.NoError(t, g.Beat(t.Context(), false))
	release, err := g.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	t.Cleanup(release)
	assert.Equal(t, AdmissionLive, only(t, b.census(c)).State)

	c.advance(time.Minute)
	assert.Equal(t, AdmissionUnknown, only(t, b.census(c)).State, "a lost process may still write")
	err = b.census(c).Clear(t.Context(), only(t, b.census(c)))
	require.Error(t, err)
	assert.Len(t, b.keys(t, AdmissionFilter(testAccount)), 1, "an unknown admission is kept")
}

// An admission of a lost process is cleared only when a later run of the
// same role on the same node shows that the process ended.
func TestALostProcessIsReplacedOnlyByALaterRunOfItsRole(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	early := b.process(c, "node-1", "inst-early", migrationv1.RoleGateway)
	require.NoError(t, early.Beat(t.Context(), false))

	old := b.process(c, "node-1", "inst-old", migrationv1.RoleGateway)
	old.KV = stuckDelete{b.kv}
	_, err := old.Admit(t.Context(), testAccount, "start-migration")
	require.NoError(t, err)
	require.NoError(t, old.Beat(t.Context(), false))
	c.advance(time.Minute)
	require.NoError(t, early.Beat(t.Context(), false))
	assert.Equal(t, AdmissionUnknown, only(t, b.census(c)).State, "a run that started before the admission is not its replacement")

	daemon := b.process(c, "node-1", "inst-daemon", migrationv1.RoleDaemon)
	require.NoError(t, daemon.Beat(t.Context(), false))
	other := b.process(c, "node-2", "inst-other", migrationv1.RoleGateway)
	require.NoError(t, other.Beat(t.Context(), false))
	assert.Equal(t, AdmissionUnknown, only(t, b.census(c)).State, "another role or node does not replace it")

	next := b.process(c, "node-1", "inst-next", migrationv1.RoleGateway)
	require.NoError(t, next.Beat(t.Context(), false))
	a := only(t, b.census(c))
	assert.Equal(t, AdmissionReplaced, a.State)
	require.NoError(t, b.census(c).Clear(t.Context(), a))
	assert.Empty(t, b.keys(t, AdmissionFilter(testAccount)))
}

// A process that never wrote a presence record is replaced by a later run.
func TestAnAdmissionWithoutPresenceIsUnknown(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	g := b.process(c, "node-1", "inst-a", migrationv1.RoleDaemon)
	g.KV = stuckDelete{b.kv}
	_, err := g.Admit(t.Context(), testAccount, "copy")
	require.NoError(t, err)
	assert.Equal(t, AdmissionUnknown, only(t, b.census(c)).State)

	require.NoError(t, b.process(c, "node-1", "inst-gw", migrationv1.RoleGateway).Beat(t.Context(), false))
	assert.Equal(t, AdmissionUnknown, only(t, b.census(c)).State, "a copy is held by a daemon")
	require.NoError(t, b.process(c, "node-1", "inst-b", migrationv1.RoleDaemon).Beat(t.Context(), false))
	assert.Equal(t, AdmissionReplaced, only(t, b.census(c)).State)
}

// A clear at the census revision never removes a newer write to the key.
func TestAClearKeepsANewerWrite(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	g := b.timedGate(c, "node-1")
	g.KV = stuckDelete{b.kv}
	release, err := g.Admit(t.Context(), testAccount, "apply")
	require.NoError(t, err)
	release()
	require.NoError(t, g.Beat(t.Context(), false))
	a := only(t, b.census(c))
	require.Equal(t, AdmissionReleased, a.State)
	_, err = b.kv.Put(t.Context(), a.Key, []byte("{}"))
	require.NoError(t, err)
	require.Error(t, b.census(c).Clear(t.Context(), a))
	assert.Len(t, b.keys(t, AdmissionFilter(testAccount)), 1)
}

func TestSessionHoldersAreReportedUntilTheProcessEnds(t *testing.T) {
	b := newBus(t)
	c := &clock{}
	g := b.timedGate(c, "node-1")
	g.Sessions = func() []string { return []string{otherAcct, testAccount} }
	require.NoError(t, g.Beat(t.Context(), false))
	holders := func() []SessionHolder {
		snap, err := b.census(c).Take(t.Context(), testAccount)
		require.NoError(t, err)
		return snap.SessionHolders
	}
	assert.Equal(t, []SessionHolder{{Process: PresenceKey("node-1", "inst-node-1"), State: AdmissionLive}}, holders())

	c.advance(time.Minute)
	assert.Equal(t, []SessionHolder{{Process: PresenceKey("node-1", "inst-node-1"), State: AdmissionUnknown}}, holders())

	require.NoError(t, b.process(c, "node-1", "inst-next", migrationv1.RoleGateway).Beat(t.Context(), false))
	assert.Empty(t, holders(), "a later run of the gateway replaced the process and its memory")

	g.Sessions = func() []string { return nil }
	require.NoError(t, g.Beat(t.Context(), false))
	g2 := b.process(c, "node-2", "inst-2", migrationv1.RoleGateway)
	g2.Sessions = func() []string { return []string{testAccount} }
	require.NoError(t, g2.Beat(t.Context(), true))
	assert.Empty(t, holders(), "a stopped process holds no session")
}

func TestAnUnreadablePresenceFailsTheCensus(t *testing.T) {
	b := newBus(t)
	_, err := b.kv.Put(t.Context(), PresenceKey("node-1", "i"), []byte("not json"))
	require.NoError(t, err)
	_, err = b.census(&clock{}).Take(t.Context(), testAccount)
	require.Error(t, err)
}

func TestSealedReadsTheSealAtTheLeader(t *testing.T) {
	b := newBus(t)
	g := b.gate("node-1")
	sealed, err := g.Sealed(t.Context(), testAccount)
	require.NoError(t, err)
	assert.False(t, sealed)

	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	_, err = b.sealer(true).Seal(t.Context(), testAccount, "op-1", 3)
	require.NoError(t, err)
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
	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	_, err := b.sealer(true).Seal(t.Context(), testAccount, "op-1", 3)
	require.NoError(t, err)
	got := make(chan string, 4)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go WatchSeals(ctx, b.kv, func(acct string) { got <- acct })
	assert.Equal(t, testAccount, <-got)

	b.account(t, otherAcct, iamdomain.AccountStatusTerminating, "op-2", 1)
	_, err = b.sealer(true).Seal(t.Context(), otherAcct, "op-2", 1)
	require.NoError(t, err)
	assert.Equal(t, otherAcct, <-got)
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

	require.NoError(t, b.kv.Delete(t.Context(), ObligationKey(testAccount)))
	b.account(t, testAccount, iamdomain.AccountStatusTerminating, "op-1", 3)
	require.ErrorIs(t, s.Proven(t.Context(), testAccount, "op-1", 3), ErrUnknown, "the obligation is gone")
}
