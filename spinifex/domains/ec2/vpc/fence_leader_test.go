//test:in-package — the fixture wraps the unexported vpcKV and subnetKV handles that
//OpenParents opens, and shares ipamTestJS with the package tests.

package vpc

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// staleParentKV serves pinned keys from an older entry, as a lagging replica
// would, and counts ordinary reads and writes.
type staleParentKV struct {
	jetstream.KeyValue

	mu     sync.Mutex
	stale  map[string]jetstream.KeyValueEntry
	gets   int
	writes int
}

func (k *staleParentKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.mu.Lock()
	k.gets++
	entry, ok := k.stale[key]
	k.mu.Unlock()
	if ok {
		return entry, nil
	}
	return k.KeyValue.Get(ctx, key)
}

func (k *staleParentKV) Put(ctx context.Context, key string, value []byte) (uint64, error) {
	k.mu.Lock()
	k.writes++
	k.mu.Unlock()
	return k.KeyValue.Put(ctx, key, value)
}

func (k *staleParentKV) Update(ctx context.Context, key string, value []byte, last uint64) (uint64, error) {
	k.mu.Lock()
	k.writes++
	k.mu.Unlock()
	return k.KeyValue.Update(ctx, key, value, last)
}

func (k *staleParentKV) counts() (gets, writes int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.gets, k.writes
}

// parentLeaderJS counts leader reads; down points them at a prefix nothing serves.
type parentLeaderJS struct {
	jetstream.JetStream

	mu    *sync.Mutex
	reads *int
	down  bool
}

func (j parentLeaderJS) Options() jetstream.JetStreamOptions {
	j.mu.Lock()
	*j.reads++
	j.mu.Unlock()
	opts := j.JetStream.Options()
	if j.down {
		opts.APIPrefix = "$JS.UNSERVED.API"
	}
	return opts
}

type leaderParentsFixture struct {
	t                *testing.T
	js               jetstream.JetStream
	vpcKV, subnetKV  *staleParentKV
	parents          *Parents
	leader           *LeaderParents
	mu               sync.Mutex
	leaderReads      int
	realVPC, realSub jetstream.KeyValue
}

func newLeaderParentsFixture(t *testing.T, down bool) *leaderParentsFixture {
	t.Helper()
	js := ipamTestJS(t)
	opened, err := OpenParents(t.Context(), js)
	require.NoError(t, err)
	f := &leaderParentsFixture{t: t, js: js, realVPC: opened.vpcKV, realSub: opened.subnetKV}
	f.vpcKV = &staleParentKV{KeyValue: opened.vpcKV, stale: map[string]jetstream.KeyValueEntry{}}
	f.subnetKV = &staleParentKV{KeyValue: opened.subnetKV, stale: map[string]jetstream.KeyValueEntry{}}
	f.parents = NewParents(f.vpcKV, f.subnetKV)
	f.leader = f.parents.Leader(parentLeaderJS{JetStream: js, mu: &f.mu, reads: &f.leaderReads, down: down})
	return f
}

func (f *leaderParentsFixture) put(kv jetstream.KeyValue, key string, v any) jetstream.KeyValueEntry {
	f.t.Helper()
	data, err := json.Marshal(v)
	require.NoError(f.t, err)
	_, err = kv.Put(f.t.Context(), key, data)
	require.NoError(f.t, err)
	entry, err := kv.Get(f.t.Context(), key)
	require.NoError(f.t, err)
	return entry
}

func (f *leaderParentsFixture) reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leaderReads
}

const (
	leaderTestAccount = "000000000001"
	leaderTestVPC     = "vpc-0a1b2c3d4e5f60718"
	leaderTestSubnet  = "subnet-0a1b2c3d4e5f60718"
)

func TestLeaderParents_LeaderDecidesOverReplica(t *testing.T) {
	ctx := t.Context()
	vpcKey := kvstore.AccountKey(leaderTestAccount, leaderTestVPC)
	subnetKey := kvstore.AccountKey(leaderTestAccount, leaderTestSubnet)

	t.Run("marked at the leader", func(t *testing.T) {
		f := newLeaderParentsFixture(t, false)
		stale := f.put(f.realVPC, vpcKey, VPCRecord{VpcId: leaderTestVPC, CidrBlock: "10.0.0.0/16"})
		marked := f.put(f.realVPC, vpcKey, VPCRecord{VpcId: leaderTestVPC, CidrBlock: "10.0.0.0/16", Deleting: true})
		f.vpcKV.stale[vpcKey] = stale

		replica, _, err := f.parents.VPC(ctx, leaderTestAccount, leaderTestVPC)
		require.NoError(t, err)
		require.False(t, replica.Deleting, "the replica view still shows a live VPC")

		got, rev, err := f.leader.VPC(ctx, leaderTestAccount, leaderTestVPC)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.True(t, got.Deleting)
		assert.Equal(t, marked.Revision(), rev)
		gets, writes := f.vpcKV.counts()
		assert.Equal(t, 1, gets, "only the replica check made an ordinary read")
		assert.Zero(t, writes)
	})

	t.Run("deleted at the leader", func(t *testing.T) {
		f := newLeaderParentsFixture(t, false)
		stale := f.put(f.realSub, subnetKey, SubnetRecord{SubnetId: leaderTestSubnet, VpcId: leaderTestVPC, CidrBlock: "10.0.1.0/24"})
		require.NoError(t, f.realSub.Delete(ctx, subnetKey))
		f.subnetKV.stale[subnetKey] = stale

		replica, _, err := f.parents.Subnet(ctx, leaderTestAccount, leaderTestSubnet)
		require.NoError(t, err)
		require.NotNil(t, replica, "the replica view still shows the subnet")

		got, rev, err := f.leader.Subnet(ctx, leaderTestAccount, leaderTestSubnet)
		require.NoError(t, err)
		assert.Nil(t, got)
		assert.Zero(t, rev)
	})

	t.Run("never written", func(t *testing.T) {
		f := newLeaderParentsFixture(t, false)
		got, _, err := f.leader.VPC(ctx, leaderTestAccount, "vpc-0000000000000000f")
		require.NoError(t, err)
		assert.Nil(t, got)
	})
}

func TestLeaderParents_RefusesInvalidKeyBeforeRead(t *testing.T) {
	f := newLeaderParentsFixture(t, false)
	for name, id := range map[string]string{
		"wildcard": "vpc-*",
		"tail":     "vpc->",
		"empty":    "",
		"space":    "vpc a",
	} {
		_, _, err := f.leader.VPC(t.Context(), leaderTestAccount, id)
		assert.ErrorIs(t, err, ErrInvalidParentKey, name)
		_, _, err = f.leader.Subnet(t.Context(), leaderTestAccount, id)
		assert.ErrorIs(t, err, ErrInvalidParentKey, name)
	}
	assert.Zero(t, f.reads(), "no leader read")
}

func TestLeaderParents_UnreadableIsAnError(t *testing.T) {
	t.Run("leader unavailable", func(t *testing.T) {
		f := newLeaderParentsFixture(t, true)
		f.put(f.realVPC, kvstore.AccountKey(leaderTestAccount, leaderTestVPC), VPCRecord{VpcId: leaderTestVPC})
		got, _, err := f.leader.VPC(t.Context(), leaderTestAccount, leaderTestVPC)
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrInvalidParentKey)
		assert.Nil(t, got, "an unread parent is never taken as absent")
	})

	t.Run("bucket removed is not recreated", func(t *testing.T) {
		f := newLeaderParentsFixture(t, false)
		js := f.js
		require.NoError(t, js.DeleteKeyValue(t.Context(), KVBucketSubnets))
		got, _, err := f.leader.Subnet(t.Context(), leaderTestAccount, leaderTestSubnet)
		require.Error(t, err)
		assert.Nil(t, got)
		_, err = js.KeyValue(t.Context(), KVBucketSubnets)
		assert.ErrorIs(t, err, jetstream.ErrBucketNotFound, "the reader never creates a bucket")
	})
}
