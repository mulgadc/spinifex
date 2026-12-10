package vpc

import (
	"os"
	"path/filepath"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
)

// The server renames a deleted stream's directory to ".<name>" before it removes
// it. While an earlier delete still holds that name, the rename fails and the old
// messages stay on disk, so reset must leave nothing for the next stream to recover.
func TestPoolReset_DeleteLeftoverRecoversNoMessages(t *testing.T) {
	t.Parallel()
	ns, _, js := testutil.StartTestJetStream(t)
	p := &pooledJetStream{ns: ns}
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "leak"})
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), "k", []byte("v"))
	require.NoError(t, err)

	pending := filepath.Join(p.ns.JetStreamConfig().StoreDir, "$G", "streams", ".KV_leak", "msgs")
	require.NoError(t, os.MkdirAll(pending, 0o700))
	require.NoError(t, p.reset())

	kv, err = js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "leak"})
	require.NoError(t, err)
	_, err = kv.Get(t.Context(), "k")
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound)
}
