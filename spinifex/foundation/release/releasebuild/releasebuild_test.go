package releasebuild

import (
	"encoding/json"
	"testing"

	testutil "github.com/mulgadc/spinifex/internal/testkit"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The forms the release workflow, the dev-release workflow and make produce.
func TestParse_TheBuildFormsInUseOrder(t *testing.T) {
	ordered := []string{
		"v1.26.9",
		"v1.27.0",
		"v1.27.0-12-gabc1234-dev",
		"v1.27.0-13-gabc1234",
		"v1.27.0-14-gabc1234-dirty.4b825dc",
		"v1.28.0-dev",
		"v1.28.0-1-g0123456789ab",
	}
	for i := 1; i < len(ordered); i++ {
		lo, ok := Parse(ordered[i-1])
		require.True(t, ok, ordered[i-1])
		hi, ok := Parse(ordered[i])
		require.True(t, ok, ordered[i])
		assert.Equal(t, -1, lo.Compare(hi), "%s before %s", ordered[i-1], ordered[i])
		assert.Equal(t, 1, hi.Compare(lo), "%s after %s", ordered[i], ordered[i-1])
	}
	a, _ := Parse("v1.27.0-12-gabc1234")
	b, _ := Parse("v1.27.0-12-gabc1234-dirty.4b825dc")
	assert.Zero(t, a.Compare(b), "the dirty suffix does not order")
}

func TestParse_ABuildWithNoReleaseVersionHasNoOrder(t *testing.T) {
	for _, s := range []string{"dev", "", "abc1234", "v1.27.0-dirty", "v1.27.0-12-gabc1234-dirty", "1.27.0", "v1.27"} {
		_, ok := Parse(s)
		assert.False(t, ok, "%q", s)
	}
}

func TestAdmit(t *testing.T) {
	cases := []struct {
		name, own, recorded  string
		multi, raise, refuse bool
	}{
		{name: "first start records the build", own: "v1.27.0", raise: true},
		{name: "a newer build raises the record", own: "v1.27.0-3-gabc1234", recorded: "v1.27.0", multi: true, raise: true},
		{name: "the recorded build starts", own: "v1.27.0", recorded: "v1.27.0", multi: true},
		{name: "a dirty tree at the recorded commit starts", own: "v1.27.0-3-gabc1234-dirty.ff00", recorded: "v1.27.0-3-gabc1234", multi: true},
		{name: "an older build refuses", own: "v1.26.9", recorded: "v1.27.0", multi: true, refuse: true},
		{name: "an older build refuses alone too", own: "v1.27.0", recorded: "v1.27.0-1-gabc1234", refuse: true},
		{name: "dev refuses on two nodes", own: "dev", multi: true, refuse: true},
		{name: "dev refuses beside a record", own: "dev", recorded: "v1.27.0", refuse: true},
		{name: "dev starts alone with no record", own: "dev"},
		{name: "an unreadable record refuses", own: "v1.27.0", recorded: "garbage", refuse: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raise, err := Admit(c.own, c.recorded, c.multi)
			if c.refuse {
				require.ErrorIs(t, err, ErrRefused)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.raise, raise)
		})
	}
}

func newStore(t *testing.T) (*Store, jetstream.KeyValue) {
	t.Helper()
	_, _, js := testutil.StartTestJetStream(t)
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "spinifex-cluster-config", History: 1})
	require.NoError(t, err)
	return NewStore(kvstore.LeaderKV(js, kv)), kv
}

func TestStore_WriteIsACompareAndSwap(t *testing.T) {
	s, _ := newStore(t)
	b, rev, err := s.Read(t.Context())
	require.NoError(t, err)
	assert.Empty(t, b)
	assert.Zero(t, rev)

	require.NoError(t, s.Write(t.Context(), "v1.27.0", 0))
	err = s.Write(t.Context(), "v1.28.0", 0)
	assert.True(t, kvstore.IsRevisionConflict(err), "a second create loses: %v", err)

	b, rev, err = s.Read(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "v1.27.0", b)
	require.NoError(t, s.Write(t.Context(), "v1.28.0", rev))
	assert.True(t, kvstore.IsRevisionConflict(s.Write(t.Context(), "v1.29.0", rev)), "a stale revision loses")
	b, _, err = s.Read(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "v1.28.0", b)
}

func readLevel(t *testing.T, kv jetstream.KeyValue) map[string]any {
	t.Helper()
	e, err := kv.Get(t.Context(), LegacyLevelKey)
	require.NoError(t, err)
	var rec map[string]any
	require.NoError(t, json.Unmarshal(e.Value(), &rec))
	return rec
}

func TestFence_RaisesTheLegacyLevelAndKeepsItsHold(t *testing.T) {
	s, kv := newStore(t)
	_, err := kv.Put(t.Context(), LegacyLevelKey, []byte(`{"level":1,"hold":{"held":true,"level":1}}`))
	require.NoError(t, err)

	require.NoError(t, s.Fence(t.Context()))
	rec := readLevel(t, kv)
	assert.EqualValues(t, FenceLevel, rec["level"])
	assert.Equal(t, map[string]any{"held": true, "level": float64(1)}, rec["hold"])
}

func TestFence_CreatesAnAbsentRecordAndLeavesAHigherOne(t *testing.T) {
	s, kv := newStore(t)
	require.NoError(t, s.Fence(t.Context()))
	assert.EqualValues(t, FenceLevel, readLevel(t, kv)["level"])

	_, err := kv.Put(t.Context(), LegacyLevelKey, []byte(`{"level":9}`))
	require.NoError(t, err)
	require.NoError(t, s.Fence(t.Context()))
	assert.EqualValues(t, 9, readLevel(t, kv)["level"])
}
