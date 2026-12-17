package run

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/accounttermination"
)

func (f *retireFixture) sweeper() *Sweeper { return &Sweeper{Retire: f.retire} }

func (f *retireFixture) pending() bool {
	f.h.t.Helper()
	_, err := f.h.kv.Get(f.h.t.Context(), accounttermination.ObligationKey(testAccount))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return false
	}
	require.NoError(f.h.t, err)
	return true
}

// The sweeper retires the account under the operation and fence that its
// obligation names, then deletes the obligation and keeps the seal. Another
// account and a repeated seal of the same operation are left as they are.
func TestTheSweeperRetiresTheAccountAndResolvesItsObligation(t *testing.T) {
	f := newRetireFixture(t)
	acct := testAccount
	otherKV := without(f.kvState(), acct)
	otherObjects := f.objectKeys("migration/" + otherAccount + "/")

	resolved, err := f.sweeper().Pass(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, resolved)
	assert.Empty(t, f.objectKeys("migration/"+acct+"/"))
	assert.Equal(t, []string{accounttermination.SealKey(acct)}, keysOf(mentions(f.kvState(), acct)), "only the seal stays")
	assert.Equal(t, otherKV, without(f.kvState(), acct))
	assert.Equal(t, otherObjects, f.objectKeys("migration/"+otherAccount+"/"))
	inv, err := f.retire.Inventory(t.Context(), acct)
	require.NoError(t, err)
	assert.True(t, inv.Clean(), "%+v", inv.Classes)

	require.NoError(t, f.h.seal("op-1", 3))
	assert.False(t, f.pending(), "a repeated seal of the resolved operation records no obligation")
	resolved, err = f.sweeper().Pass(t.Context())
	require.NoError(t, err)
	assert.Zero(t, resolved)
}

// stopObjects ends the sweep's context after a number of deletes, as a
// daemon stop does, and then refuses every delete.
type stopObjects struct {
	*pagedObjects

	mu      sync.Mutex
	left    int
	stop    context.CancelFunc
	removed int
}

func (s *stopObjects) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput) (*s3.DeleteObjectOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := s.pagedObjects.DeleteObject(ctx, in)
	if err == nil {
		s.removed++
	}
	if s.left--; s.left == 0 {
		s.stop()
	}
	return out, err
}

// A sweep that stops in the middle of a page keeps what it deleted and the
// obligation. The next sweep goes on from there and resolves it.
func TestASweepStoppedInAPageResumesAndResolves(t *testing.T) {
	f := newRetireFixture(t)
	acct := testAccount
	f.retire.Page = 3
	before := len(f.objectKeys("migration/" + acct + "/"))
	require.Greater(t, before, 4)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	objects := &stopObjects{pagedObjects: f.objects, left: 2, stop: stop}
	f.retire.Drain.Store = &Store{KV: f.kv, Objects: objects, Bucket: platformBucket}

	resolved, _ := f.sweeper().Pass(ctx)
	assert.Zero(t, resolved)
	assert.Equal(t, 2, objects.removed, "the stop came in the first page")
	assert.Len(t, f.objectKeys("migration/"+acct+"/"), before-2, "the deleted objects stay deleted")
	assert.True(t, f.pending(), "the obligation stays")
	assert.Contains(t, f.kvState(), migrationKey(acct, "mig-2"), "the records wait for the objects")

	resolved, err := f.sweeper().Pass(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, resolved)
	assert.Empty(t, f.objectKeys("migration/"+acct+"/"))
	assert.False(t, f.pending())
	assert.Equal(t, []string{accounttermination.SealKey(acct)}, keysOf(mentions(f.kvState(), acct)))
}

// An obligation whose operation no longer holds the account is not retired
// and stays.
func TestTheSweeperLeavesAnObligationWithoutAuthority(t *testing.T) {
	f := newRetireFixture(t)
	acct := testAccount
	kv, objects := f.kvState(), f.objectKeys("")
	_, err := f.h.kv.Put(t.Context(), accounttermination.ObligationKey(acct),
		[]byte(`{"account_id":"`+acct+`","operation_id":"op-0","fence":1,"created_at":1}`))
	require.NoError(t, err)

	resolved, err := f.sweeper().Pass(t.Context())
	require.NoError(t, err)
	assert.Zero(t, resolved)
	assert.True(t, f.pending())
	after := f.kvState()
	delete(kv, accounttermination.ObligationKey(acct))
	delete(after, accounttermination.ObligationKey(acct))
	assert.Equal(t, kv, after, "nothing is removed")
	assert.Equal(t, objects, f.objectKeys(""))
}
