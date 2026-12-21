package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/service/s3"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	accountlifecyclev1 "github.com/mulgadc/spinifex/contracts/accountlifecycle/v1"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// A pending cleanup obligation alone keeps every class from clean, also
// after the account's data is gone, and both reads list nothing while it
// exists. This is the state a rollback waits on.
func TestAPendingObligationKeepsTheAccountFromClean(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	require.True(t, f.run().Clean)
	require.True(t, f.pending())
	store := &blockedObjects{ObjectStore: f.objects, release: make(chan struct{})}
	t.Cleanup(func() { close(store.release) })
	f.retire.Drain.Store = &Store{KV: f.kv, Objects: store, Bucket: platformBucket}

	for name, read := range map[string]func(context.Context, string) (AccountInventory, error){
		"inventory": f.retire.Inventory, "preview": f.retire.Preview,
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		inv, err := read(ctx, testAccount)
		cancel()
		require.NoError(t, err, name)
		assert.False(t, inv.Clean(), name)
		for _, c := range inv.Classes {
			assert.Equal(t, accountlifecyclev1.StatusIncomplete, c.Status, "%s %s", name, c.Class)
			assert.Equal(t, []string{accountlifecyclev1.ReasonDraining}, c.Reasons, "%s %s", name, c.Class)
		}
	}
	assert.Zero(t, store.lists.Load(), "no read lists the objects")

	f.retire.Drain.Store = &Store{KV: f.kv, Objects: f.objects, Bucket: platformBucket}
	f.resolve()
	inv, err := f.retire.Inventory(t.Context(), testAccount)
	require.NoError(t, err)
	assert.True(t, inv.Clean(), "%+v", inv.Classes)
}

// followerKV is a replica that has not seen the cleanup obligations yet.
type followerKV struct{ jetstream.KeyValue }

func (f followerKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	if strings.HasPrefix(key, accounttermination.ObligationKey("")) {
		return nil, jetstream.ErrKeyNotFound
	}
	return f.KeyValue.Get(ctx, key)
}

// A replica that misses the obligation does not make the full inventory list
// the account: the obligation is read where it was written.
func TestAFollowerMissOfTheObligationStillAnswersDraining(t *testing.T) {
	t.Parallel()
	f := newRetireFixture(t)
	require.True(t, f.run().Clean)
	require.True(t, f.pending())
	store := &blockedObjects{ObjectStore: f.objects, release: make(chan struct{})}
	t.Cleanup(func() { close(store.release) })
	f.retire.Drain.Store = &Store{KV: followerKV{f.kv}, Objects: store, Bucket: platformBucket}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	inv, err := f.retire.Inventory(ctx, testAccount)
	require.NoError(t, err)
	for _, c := range inv.Classes {
		assert.Equal(t, accountlifecyclev1.StatusIncomplete, c.Status, c.Class)
		assert.Equal(t, []string{accountlifecyclev1.ReasonDraining}, c.Reasons, c.Class)
	}
	assert.Zero(t, store.lists.Load(), "the inventory lists no object")
}

// A work directory that the retirement would refuse holds the whole sweep
// before any delete: the account's objects and records stay, and so does the
// obligation.
func TestAnInvalidWorkDirectoryHoldsTheSweepBeforeAnyDelete(t *testing.T) {
	t.Parallel()
	for name, add := range map[string]func(t *testing.T, dir string){
		"a file": func(t *testing.T, dir string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "notes"), []byte("x"), 0o600))
		},
		"an unknown directory": func(t *testing.T, dir string) { require.NoError(t, os.Mkdir(filepath.Join(dir, "keep"), 0o700)) },
		"a link to a directory": func(t *testing.T, dir string) {
			require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(dir, "mig-9")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRetireFixture(t)
			keys, objects := keysOf(f.kvState()), f.objectKeys("")
			add(t, filepath.Join(f.nodes[1].Config.WorkDir, testAccount))

			resolved, err := f.sweeper().Pass(t.Context())
			require.NoError(t, err)
			assert.Zero(t, resolved)
			assert.Equal(t, objects, f.objectKeys(""), "no object is deleted")
			assert.Subset(t, keysOf(f.kvState()), keys, "no key is deleted")
			assert.True(t, f.pending(), "the obligation stays")
		})
	}
}
