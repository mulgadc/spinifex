package activation_test

import (
	"testing"

	"github.com/mulgadc/spinifex/spinifex/operator/activation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testClusterID = "0b9c1f7e-3d2a-4c5b-8e6f-1a2b3c4d5e6f"

func TestNewRecord_Modes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		seed     activation.Seed
		wantMode activation.Mode
		keepID   bool
	}{
		{"new cluster, call home on", activation.Seed{ClusterID: testClusterID, Email: "ops@example.com", Activation: "required"}, activation.ModeRequired, true},
		{"new cluster, call home off", activation.Seed{ClusterID: testClusterID, Activation: "off"}, activation.ModeOff, true},
		{"upgraded cluster, no cluster id", activation.Seed{Email: "ops@example.com"}, activation.ModeRequired, false},
		{"upgraded cluster ignores a stray off", activation.Seed{Activation: "off"}, activation.ModeRequired, false},
		{"unknown mode is gated", activation.Seed{ClusterID: testClusterID, Activation: "notice"}, activation.ModeRequired, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rec, err := activation.NewRecord(c.seed)
			require.NoError(t, err)
			assert.Equal(t, activation.RecordVersion, rec.Version)
			assert.Equal(t, c.wantMode, rec.Mode)
			assert.Equal(t, activation.StatePending, rec.State)
			if c.keepID {
				assert.Equal(t, testClusterID, rec.ClusterID)
			} else {
				assert.True(t, activation.ValidClusterID(rec.ClusterID), "new id %q is not a UUIDv4", rec.ClusterID)
			}
		})
	}
}

func TestNewRecord_DropsInvalidEmail(t *testing.T) {
	t.Parallel()
	rec, err := activation.NewRecord(activation.Seed{ClusterID: testClusterID, Email: "not-an-email"})
	require.NoError(t, err)
	assert.Empty(t, rec.Email)
	assert.Equal(t, activation.StateNoEmail, rec.PublicState())
}

func TestRecord_PublicStateAndGate(t *testing.T) {
	t.Parallel()
	rec := activation.Record{Mode: activation.ModeRequired, State: activation.StatePending}
	assert.Equal(t, activation.StateNoEmail, rec.PublicState())
	assert.True(t, rec.Gated())
	rec.Email = "ops@example.com"
	assert.Equal(t, activation.StatePending, rec.PublicState())
	rec.State = activation.StateActivated
	assert.Equal(t, activation.StateActivated, rec.PublicState())
	assert.False(t, rec.Gated())
	off := activation.Record{Mode: activation.ModeOff, State: activation.StatePending}
	assert.False(t, off.Gated())
}

func TestNewClusterID_IsUniqueUUIDv4(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for range 64 {
		id, err := activation.NewClusterID()
		require.NoError(t, err)
		require.True(t, activation.ValidClusterID(id), id)
		require.False(t, seen[id])
		seen[id] = true
	}
	assert.False(t, activation.ValidClusterID("0B9C1F7E-3D2A-4C5B-8E6F-1A2B3C4D5E6F"))
	assert.False(t, activation.ValidClusterID("0b9c1f7e-3d2a-1c5b-8e6f-1a2b3c4d5e6f"))
	assert.Equal(t, "0b9c1f7e", activation.ShortID(testClusterID))
	assert.Equal(t, "abc", activation.ShortID("abc"))
}

func TestMaskEmail(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "a***@example.com", activation.MaskEmail("alice@example.com"))
	assert.Equal(t, "b***@b.co", activation.MaskEmail("b@b.co"))
	assert.Empty(t, activation.MaskEmail(""))
	assert.Empty(t, activation.MaskEmail("@example.com"))
	assert.Empty(t, activation.MaskEmail("no-at-sign"))
}

func TestValidateEmail(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"a@b.co", "ops+spx@example.com", "  padded@example.com  "} {
		assert.NoError(t, activation.ValidateEmail(ok), ok)
	}
	for _, bad := range []string{"", "a@b", "a b@c.d", "a@@b.c", "@b.c"} {
		assert.ErrorIs(t, activation.ValidateEmail(bad), activation.ErrInvalidEmail, bad)
	}
}
