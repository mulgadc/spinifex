package connect

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
)

const indexAccount = "000000000001"

// readsKV records the keys that reads reach and counts key listings.
type readsKV struct {
	jetstream.KeyValue

	mu    sync.Mutex
	keys  []string
	lists int
}

func (k *readsKV) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.mu.Lock()
	k.keys = append(k.keys, key)
	k.mu.Unlock()
	return k.KeyValue.Get(ctx, key)
}

func (k *readsKV) ListKeysFiltered(ctx context.Context, filters ...string) (jetstream.KeyLister, error) {
	k.mu.Lock()
	k.lists++
	k.mu.Unlock()
	return k.KeyValue.ListKeysFiltered(ctx, filters...)
}

func (k *readsKV) reset() {
	k.mu.Lock()
	k.keys, k.lists = nil, 0
	k.mu.Unlock()
}

func (k *readsKV) read(prefix string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := 0
	for _, key := range k.keys {
		if strings.HasPrefix(key, prefix) {
			n++
		}
	}
	return n
}

func indexStore(t *testing.T) (*KVStore, *readsKV) {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := OpenBucket(t.Context(), js)
	require.NoError(t, err)
	reads := &readsKV{KeyValue: kv}
	return &KVStore{KV: reads}, reads
}

func connID(i int) string { return fmt.Sprintf("conn-%04d", i) }

func createConnections(t *testing.T, s *KVStore, account string, n int) []string {
	t.Helper()
	var newest []string
	for i := range n {
		require.NoError(t, s.Create(t.Context(), Record{ConnectionID: connID(i), AccountID: account, CreatedAt: int64(i + 1)}))
		newest = append([]string{connID(i)}, newest...)
	}
	return newest
}

func pageAll(t *testing.T, s *KVStore, account string, limit int) []string {
	t.Helper()
	var got []string
	token := ""
	for {
		page, next, err := s.Page(t.Context(), account, token, limit)
		require.NoError(t, err)
		for _, r := range page {
			got = append(got, r.ConnectionID)
		}
		if token = next; token == "" {
			return got
		}
	}
}

// The pages name each connection of the account once, newest first, and
// a page reads only its own records and chunks.
func TestPageListsEachConnectionOnceNewestFirst(t *testing.T) {
	t.Parallel()
	s, reads := indexStore(t)
	want := createConnections(t, s, indexAccount, 2*indexChunk+5)
	createConnections(t, s, "444455556666", 3)

	reads.reset()
	page, next, err := s.Page(t.Context(), indexAccount, "", 7)
	require.NoError(t, err)
	require.Len(t, page, 7)
	assert.Equal(t, want[0], page[0].ConnectionID)
	assert.NotEmpty(t, next)
	assert.Equal(t, 7, reads.read("conn."), "a page of 7 reads 7 records")
	assert.LessOrEqual(t, reads.read("connidx."), 3, "a page reads the head and at most two chunks")
	assert.Zero(t, reads.lists, "an indexed page lists no keys")

	assert.Equal(t, want, pageAll(t, s, indexAccount, 7))
	assert.Equal(t, want, pageAll(t, s, indexAccount, 100))
}

// A malformed token and a token past the last chunk are refused.
func TestPageRefusesBadTokens(t *testing.T) {
	t.Parallel()
	s, _ := indexStore(t)
	createConnections(t, s, indexAccount, 3)
	for _, token := range []string{"x", "1.0", "-1.0", "0.-2"} {
		_, _, err := s.Page(t.Context(), indexAccount, token, 10)
		require.ErrorIs(t, err, ErrBadToken, "token %q", token)
	}
}

// An account with no connections gets an empty page and no token.
func TestPageOfEmptyAccount(t *testing.T) {
	t.Parallel()
	s, _ := indexStore(t)
	page, next, err := s.Page(t.Context(), indexAccount, "", 10)
	require.NoError(t, err)
	assert.Empty(t, page)
	assert.NotNil(t, page)
	assert.Empty(t, next)
}

// Missing records count against the page size, so they cannot make one
// page read on.
func TestPageCountsMissingRecords(t *testing.T) {
	t.Parallel()
	s, reads := indexStore(t)
	createConnections(t, s, indexAccount, 2)
	for i := 2; i < 12; i++ {
		require.NoError(t, s.addToIndex(t.Context(), indexAccount, connID(i)))
	}

	reads.reset()
	page, next, err := s.Page(t.Context(), indexAccount, "", 1)
	require.NoError(t, err)
	assert.Empty(t, page)
	assert.NotEmpty(t, next, "IDs remain, so the empty page has a token")
	assert.Equal(t, 1, reads.read("conn."))

	assert.Equal(t, []string{connID(1), connID(0)}, pageAll(t, s, indexAccount, 1))
}

// A connection stored before the index is listed after the seed, and a
// second seed of the account does not replace the first.
func TestSeedListsConnectionsFromBeforeTheIndex(t *testing.T) {
	t.Parallel()
	s, reads := indexStore(t)
	ctx := t.Context()
	for i := range 3 {
		raw, err := json.Marshal(Record{ConnectionID: connID(i), AccountID: indexAccount, Status: StatusActive, CreatedAt: int64(i + 1)})
		require.NoError(t, err)
		_, err = s.KV.Put(ctx, recordKey(indexAccount, connID(i)), raw)
		require.NoError(t, err)
	}
	require.NoError(t, s.Create(ctx, Record{ConnectionID: connID(3), AccountID: indexAccount, CreatedAt: 4}))

	assert.Equal(t, []string{connID(3), connID(2), connID(1), connID(0)}, pageAll(t, s, indexAccount, 100))

	_, _, err := s.seedIndex(ctx, indexAccount)
	require.NoError(t, err)
	assert.Equal(t, []string{connID(3), connID(2), connID(1), connID(0)}, pageAll(t, s, indexAccount, 100), "a later seed uses the existing head")

	reads.reset()
	_, _, err = s.Page(ctx, indexAccount, "", 10)
	require.NoError(t, err)
	assert.Zero(t, reads.lists, "an account with a head lists no keys")
}
