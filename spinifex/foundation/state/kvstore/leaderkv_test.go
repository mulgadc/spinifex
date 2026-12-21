package kvstore_test

import (
	"strings"
	"sync"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Reads go to the stream leader (a message get), never a direct get that a
// lagging follower may answer.
func TestLeaderKV_ReadsThroughTheLeaderNotADirectGet(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "cluster-config-leader", History: 1})
	require.NoError(t, err)
	leader := kvstore.LeaderKV(js, kv)

	var mu sync.Mutex
	var subjects []string
	sub, err := nc.Subscribe("$JS.API.>", func(m *nats.Msg) {
		mu.Lock()
		subjects = append(subjects, m.Subject)
		mu.Unlock()
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	_, err = leader.Get(t.Context(), "k")
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound)
	rev, err := kv.Put(t.Context(), "k", []byte("v1"))
	require.NoError(t, err)
	e, err := leader.Get(t.Context(), "k")
	require.NoError(t, err)
	assert.Equal(t, "v1", string(e.Value()))
	assert.Equal(t, rev, e.Revision())

	require.NoError(t, nc.Flush())
	mu.Lock()
	defer mu.Unlock()
	gets := 0
	for _, subj := range subjects {
		assert.False(t, strings.HasPrefix(subj, "$JS.API.DIRECT.GET."), "leader read used a direct get: %s", subj)
		if subj == "$JS.API.STREAM.MSG.GET.KV_cluster-config-leader" {
			gets++
		}
	}
	assert.Equal(t, 2, gets, "every Get is a leader message get")
}

func TestLeaderKV_ADeletedKeyReadsAsAbsent(t *testing.T) {
	t.Parallel()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "cluster-config-del", History: 1})
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), "k", []byte("v"))
	require.NoError(t, err)
	require.NoError(t, kv.Delete(t.Context(), "k"))
	_, err = kvstore.LeaderKV(js, kv).Get(t.Context(), "k")
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound)
}

func TestLeaderKV_AKeyThatIsNotOneSubjectIsRefusedWithoutARead(t *testing.T) {
	t.Parallel()
	_, nc, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "leader-invalid-key", History: 1})
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), "lbname.live", []byte("v"))
	require.NoError(t, err)
	leader := kvstore.LeaderKV(js, kv)

	sub, err := nc.SubscribeSync("$JS.API.>")
	require.NoError(t, err)
	for _, key := range []string{"", "*", ">", "lbname.*", "lbname.>", "a*b", ".live", "live.", "a..b", "a b", "a\tb", "a\nb"} {
		_, err := leader.Get(t.Context(), key)
		require.ErrorIs(t, err, jetstream.ErrInvalidKey, "%q", key)
	}
	require.NoError(t, nc.Flush())
	n, _, err := sub.Pending()
	require.NoError(t, err)
	assert.Zero(t, n, "an invalid key sends no stream read")
	require.NoError(t, sub.Unsubscribe())
	for _, key := range []string{"lbname.111122223333.ovn-nlb", "ovnslot.subnet.111122223333.subnet-0a", "a/b=c_d-e"} {
		assert.True(t, kvstore.ValidLiteralKVKey(key), key)
	}
}
