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
	for _, s := range []string{"dev", "", "abc1234", "72f2ee9-dirty.fedfd15dd", "1.27.0", "v1.27", "v1.27.0-rc1"} {
		_, ok := Parse(s)
		assert.False(t, ok, "%q", s)
	}
}

func TestSame_IgnoresOnlyTheBuildTag(t *testing.T) {
	for _, tag := range []string{"", "-dev", "-dirty", "-dirty.6ace6eac8"} {
		for _, build := range []string{"v1.29.0", "v1.28.0-44-g72f2ee9b4", "72f2ee9"} {
			assert.True(t, Same(build, build+tag), "%s and %s", build, build+tag)
			assert.True(t, Same(build+tag, build+"-dirty.0fedfd15d"), "%s and a changed tree", build+tag)
		}
	}
	for _, p := range [][2]string{
		{"v1.29.0", "v1.29.1"},
		{"v1.29.0-dirty.ab", "v1.29.1-dirty.ab"},
		{"v1.28.0-44-g72f2ee9b4", "v1.28.0-44-gb3b55b03c"},
		{"v1.28.0", "v1.28.0-1-g72f2ee9b4"},
		{"72f2ee9", "b3b55b0"},
		{"72f2ee9", "v1.28.0"},
		{"dev", "v1.28.0"},
		{"", "v1.28.0"},
	} {
		assert.False(t, Same(p[0], p[1]), "%q and %q", p[0], p[1])
	}
}

func TestAdmit(t *testing.T) {
	cases := []struct {
		name, own, recorded string
		raise, refuse       bool
	}{
		{name: "first start records the build", own: "v1.27.0", raise: true},
		{name: "a newer build raises the record", own: "v1.27.0-3-gabc1234", recorded: "v1.27.0", raise: true},
		{name: "the recorded build starts", own: "v1.27.0", recorded: "v1.27.0"},
		{name: "a dirty tree at the recorded commit starts", own: "v1.27.0-3-gabc1234-dirty.ff00", recorded: "v1.27.0-3-gabc1234"},
		{name: "a clean build at a recorded dirty one starts", own: "v1.27.0", recorded: "v1.27.0-dirty.6ace6eac8"},
		{name: "an older build refuses", own: "v1.26.9", recorded: "v1.27.0", refuse: true},
		{name: "an older build refuses by its commit count", own: "v1.27.0", recorded: "v1.27.0-1-gabc1234", refuse: true},
		{name: "a build tag does not lift an older build", own: "v1.26.9-dirty.ff00", recorded: "v1.27.0-dirty.aa00", refuse: true},
		{name: "a bare dirty tag does not lift an older build", own: "v1.27.0-dirty", recorded: "v1.28.0", refuse: true},
		{name: "dev starts with no record", own: "dev"},
		{name: "dev starts beside a record and leaves it", own: "dev", recorded: "v1.27.0"},
		{name: "an untagged checkout starts and is not recorded", own: "72f2ee9-dirty.fedfd15dd"},
		{name: "an unreadable record refuses", own: "v1.27.0", recorded: "garbage", refuse: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raise, err := Admit(c.own, c.recorded)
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
